package logengine

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/blugelabs/bluge"
)

// Ingester handles the chunking and dual-write architecture.
type Ingester struct {
	store        ObjectStoreBackend
	chunkDur     time.Duration
	rowGroupRows int
	search       *searchIndex
}

// NewIngester creates a new Ingester.
func NewIngester(store ObjectStoreBackend, chunkDur time.Duration) *Ingester {
	return &Ingester{
		store:        store,
		chunkDur:     chunkDur,
		rowGroupRows: defaultParquetRowGroupRows,
	}
}

// SetSearchIndex attaches the optional encrypted candidate index.
func (i *Ingester) SetSearchIndex(search *searchIndex) {
	if i != nil {
		i.search = search
	}
}

// ChunkWriteOptions carries compaction provenance into the chunk manifest.
type ChunkWriteOptions struct {
	CompactionSources []string
	CompactionLevel   int
	CompactionGroup   string
}

func validChunkID(chunkID string) bool {
	return chunkID != "" && chunkID != "." && chunkID != ".." &&
		filepath.Base(chunkID) == chunkID &&
		!strings.ContainsAny(chunkID, `/\`)
}

// FlushChunk writes a buffer of telemetry records for the given signal type.
// Exactly one of logs/metrics/spans should be non-nil; the signal parameter selects
// the storage path and Parquet schema.
func (i *Ingester) FlushChunk(ctx context.Context, signal Signal, chunkID string, logs []LogRecord, metrics []MetricRecord, spans []SpanRecord) error {
	_, err := i.FlushChunkWithOptions(ctx, signal, chunkID, logs, metrics, spans, ChunkWriteOptions{})
	return err
}

// FlushChunkWithOptions writes a chunk and records compaction provenance in
// its manifest. It returns the chunk path relative to chunks/<signal>/.
func (i *Ingester) FlushChunkWithOptions(ctx context.Context, signal Signal, chunkID string, logs []LogRecord, metrics []MetricRecord, spans []SpanRecord, opts ChunkWriteOptions) (string, error) {
	if !validChunkID(chunkID) {
		return "", fmt.Errorf("invalid chunk id %q", chunkID)
	}
	switch signal {
	case SignalLogs:
		return i.flushLogs(ctx, chunkID, logs, opts)
	case SignalMetrics:
		return i.flushMetrics(ctx, chunkID, metrics, opts)
	case SignalTraces:
		return i.flushTraces(ctx, chunkID, spans, opts)
	default:
		return "", fmt.Errorf("unknown signal: %s", signal)
	}
}

func (i *Ingester) flushLogs(ctx context.Context, chunkID string, logs []LogRecord, opts ChunkWriteOptions) (string, error) {
	if len(logs) == 0 {
		return "", nil
	}
	logs = sortLogRecords(logs)

	minTime, maxTime := logs[0].Timestamp, logs[0].Timestamp
	for _, l := range logs {
		if l.Timestamp.Before(minTime) {
			minTime = l.Timestamp
		}
		if l.Timestamp.After(maxTime) {
			maxTime = l.Timestamp
		}
	}

	manifest := ChunkManifest{
		ChunkID:                chunkID,
		Signal:                 SignalLogs,
		MinTime:                minTime,
		MaxTime:                maxTime,
		DiscoverySchemaVersion: DiscoverySchemaVersion,
		Tenant:                 collectChunkTenant(logs, nil, nil),
		Services:               collectLogServices(logs),
		ServicePartitions:      collectLogServicePartitions(logs),
		ServiceAssetTypes:      collectLogAssetTypes(logs),
		ServiceStats:           collectLogServiceStats(logs),
		Levels:                 collectLogLevels(logs),
		Partitions:             collectLogPartitions(logs),
		LabelValues:            collectLogLabelValues(logs),
		TraceBloom:             buildLogTraceBloom(logs),
		RecordCount:            int64(len(logs)),
		SchemaVersion:          2,
		CompactionSources:      opts.CompactionSources,
		CompactionLevel:        opts.CompactionLevel,
		CompactionGroup:        opts.CompactionGroup,
	}
	chunkPath := relativeChunkPath(chunkID, minTime, chunkPartition(manifest.Partitions))
	chunkPrefix := filepath.Join("chunks", string(SignalLogs), chunkPath)

	parquetBytes, rowGroups, err := i.writeLogParquetBatched(ctx, filepath.Join(chunkPrefix, chunkDataFileName), logs)
	if err != nil {
		return "", err
	}
	manifest.ParquetBytes = parquetBytes
	manifest.RowGroups = rowGroups
	if err := i.writeBlugeIndex(ctx, filepath.Join(chunkPrefix, "text.index.tar.gz"), logs); err != nil {
		return "", err
	}
	if i.search != nil {
		op := "ingest"
		if opts.CompactionLevel > 0 {
			op = "compaction"
		}
		if err := i.search.IndexLogs(ctx, op, chunkPath, manifest, logs); err != nil {
			log.Printf("logengine search index failed chunk=%s: %v", chunkID, err)
		} else {
			manifest.SearchIndexVersion = searchIndexVersion
		}
	}
	// The manifest is the commit marker: write it only after data and indexes
	// are durable so readers never observe a half-written chunk.
	if err := i.writeMetadata(ctx, filepath.Join(chunkPrefix, "metadata.json"), manifest); err != nil {
		return "", err
	}
	return chunkPath, nil
}

func (i *Ingester) flushMetrics(ctx context.Context, chunkID string, metrics []MetricRecord, opts ChunkWriteOptions) (string, error) {
	if len(metrics) == 0 {
		return "", nil
	}
	metrics = sortMetricRecords(metrics)

	minTime, maxTime := metrics[0].Timestamp, metrics[0].Timestamp
	for _, m := range metrics {
		if m.Timestamp.Before(minTime) {
			minTime = m.Timestamp
		}
		if m.Timestamp.After(maxTime) {
			maxTime = m.Timestamp
		}
	}

	metricLabelValues, metricLabelValuesTruncated := collectMetricLabelValues(metrics)
	manifest := ChunkManifest{
		ChunkID:                    chunkID,
		Signal:                     SignalMetrics,
		MinTime:                    minTime,
		MaxTime:                    maxTime,
		DiscoverySchemaVersion:     DiscoverySchemaVersion,
		Tenant:                     collectChunkTenant(nil, metrics, nil),
		Services:                   collectMetricServices(metrics),
		ServicePartitions:          collectMetricServicePartitions(metrics),
		ServiceAssetTypes:          collectMetricAssetTypes(metrics),
		ServiceStats:               collectMetricServiceStats(metrics),
		MetricNames:                collectMetricNames(metrics),
		Partitions:                 collectMetricPartitions(metrics),
		MetricLabelValues:          metricLabelValues,
		MetricLabelValuesTruncated: metricLabelValuesTruncated,
		RecordCount:                int64(len(metrics)),
		SchemaVersion:              MetricSchemaVersion,
		CompactionSources:          opts.CompactionSources,
		CompactionLevel:            opts.CompactionLevel,
		CompactionGroup:            opts.CompactionGroup,
	}
	chunkPath := relativeChunkPath(chunkID, minTime, chunkPartition(manifest.Partitions))
	chunkPrefix := filepath.Join("chunks", string(SignalMetrics), chunkPath)

	parquetBytes, rowGroups, err := i.writeMetricParquetBatched(ctx, filepath.Join(chunkPrefix, chunkDataFileName), metrics)
	if err != nil {
		return "", err
	}
	manifest.ParquetBytes = parquetBytes
	manifest.RowGroups = rowGroups
	if err := i.writeMetricSeriesIndex(ctx, filepath.Join(chunkPrefix, "series.index.json"), collectMetricSeries(metrics)); err != nil {
		return "", err
	}
	if err := i.writeMetadata(ctx, filepath.Join(chunkPrefix, "metadata.json"), manifest); err != nil {
		return "", err
	}
	return chunkPath, nil
}

func (i *Ingester) flushTraces(ctx context.Context, chunkID string, spans []SpanRecord, opts ChunkWriteOptions) (string, error) {
	if len(spans) == 0 {
		return "", nil
	}
	spans = sortSpanRecords(spans)

	minTime, maxTime := spans[0].Timestamp, spans[0].Timestamp
	for _, s := range spans {
		if s.Timestamp.Before(minTime) {
			minTime = s.Timestamp
		}
		if s.EndTime.After(maxTime) {
			maxTime = s.EndTime
		}
	}

	traceDiscovery := collectTraceDiscovery(spans)
	manifest := ChunkManifest{
		ChunkID:                 chunkID,
		Signal:                  SignalTraces,
		MinTime:                 minTime,
		MaxTime:                 maxTime,
		DiscoverySchemaVersion:  DiscoverySchemaVersion,
		Tenant:                  collectChunkTenant(nil, nil, spans),
		Services:                collectTraceServices(spans),
		ServicePartitions:       collectSpanServicePartitions(spans),
		ServiceAssetTypes:       collectSpanAssetTypes(spans),
		ServiceStats:            collectSpanServiceStats(spans),
		Partitions:              collectSpanPartitions(spans),
		TraceBloom:              buildTraceBloom(spans),
		TraceTagKeys:            traceDiscovery.Keys,
		TraceTagValues:          traceDiscovery.Values,
		TraceTagKeysTruncated:   traceDiscovery.KeysTruncated,
		TraceTagValuesTruncated: traceDiscovery.ValuesTruncated,
		RecordCount:             int64(len(spans)),
		SchemaVersion:           2,
		CompactionSources:       opts.CompactionSources,
		CompactionLevel:         opts.CompactionLevel,
		CompactionGroup:         opts.CompactionGroup,
	}
	chunkPath := relativeChunkPath(chunkID, minTime, chunkPartition(manifest.Partitions))
	chunkPrefix := filepath.Join("chunks", string(SignalTraces), chunkPath)

	parquetBytes, rowGroups, err := i.writeTraceParquetBatched(ctx, filepath.Join(chunkPrefix, chunkDataFileName), spans)
	if err != nil {
		return "", err
	}
	manifest.ParquetBytes = parquetBytes
	manifest.RowGroups = rowGroups
	if err := i.writeMetadata(ctx, filepath.Join(chunkPrefix, "metadata.json"), manifest); err != nil {
		return "", err
	}
	return chunkPath, nil
}

// logRowIDField stores the source row ordinal in the Bluge index. Query
// planning uses it to map full-text matches back to Parquet row positions;
// DocumentMatch.Number is an internal Bluge document id, not a row ordinal.
const logRowIDField = "_row_id"

func (i *Ingester) writeBlugeIndex(ctx context.Context, path string, logs []LogRecord) error {
	// Create a temporary directory for the Bluge index
	tmpDir, err := os.MkdirTemp("", "bluge-index-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	config := bluge.DefaultConfig(tmpDir)
	writer, err := bluge.OpenWriter(config)
	if err != nil {
		return err
	}

	for idx, log := range logs {
		doc := bluge.NewDocument(fmt.Sprintf("%d", idx)) // Use row ID as document ID
		// Index the raw message text.
		doc.AddField(bluge.NewTextField("raw_message", log.RawMessage).StoreValue())
		// Persist the row ordinal so full-text matches can be mapped back to
		// the corresponding Parquet row. Bluge document numbers are not stable
		// row ordinals (documents may be reordered by the index writer).
		doc.AddField(bluge.NewKeywordField(logRowIDField, fmt.Sprintf("%d", idx)).StoreValue())

		if err := writer.Update(doc.ID(), doc); err != nil {
			writer.Close()
			return err
		}
	}

	if err := writer.Close(); err != nil {
		return err
	}

	// Tar and gzip the directory
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)

	err = filepath.Walk(tmpDir, func(file string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		header, err := tar.FileInfoHeader(fi, fi.Name())
		if err != nil {
			return err
		}

		relPath, _ := filepath.Rel(tmpDir, file)
		if relPath == "." {
			return nil
		}
		header.Name = relPath

		if err := tw.WriteHeader(header); err != nil {
			return err
		}

		if !fi.Mode().IsRegular() {
			return nil
		}

		f, err := os.Open(file)
		if err != nil {
			return err
		}
		defer f.Close()

		_, err = io.Copy(tw, f)
		return err
	})

	if err != nil {
		return err
	}

	if err := tw.Close(); err != nil {
		return err
	}
	if err := gw.Close(); err != nil {
		return err
	}

	return i.store.Write(ctx, path, &buf)
}

func (i *Ingester) writeMetadata(ctx context.Context, path string, manifest ChunkManifest) error {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(manifest); err != nil {
		return err
	}
	return i.store.Write(ctx, path, &buf)
}

// writeMetricSeriesIndex persists the chunk series index: one entry per
// distinct metric series with its first/last sample time.
func (i *Ingester) writeMetricSeriesIndex(ctx context.Context, path string, series []MetricSeriesMeta) error {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(series); err != nil {
		return err
	}
	return i.store.Write(ctx, path, &buf)
}

// collectMetricSeries builds the per-series index for a chunk. Series identity
// is the metric name plus the full label set; the first/last sample times
// bound where the series has data so presence aggregations stay cheap.
func collectMetricSeries(metrics []MetricRecord) []MetricSeriesMeta {
	type seriesEntry struct {
		meta MetricSeriesMeta
	}
	byKey := make(map[string]*seriesEntry)
	for _, metric := range metrics {
		if metric.MetricName == "" || metric.Timestamp.IsZero() {
			continue
		}
		key := metricSeriesKey(metric)
		entry := byKey[key]
		if entry == nil {
			labels := make(map[string]string, len(metric.Labels))
			for name, value := range metric.Labels {
				labels[name] = value
			}
			entry = &seriesEntry{meta: MetricSeriesMeta{
				MetricName:  metric.MetricName,
				Service:     metric.Service,
				MetricType:  metric.MetricType,
				Unit:        metric.Unit,
				Description: metric.Description,
				Labels:      labels,
				MinTime:     metric.Timestamp,
				MaxTime:     metric.Timestamp,
			}}
			byKey[key] = entry
			continue
		}
		if entry.meta.MetricType == "" {
			entry.meta.MetricType = metric.MetricType
		}
		if entry.meta.Unit == "" {
			entry.meta.Unit = metric.Unit
		}
		if entry.meta.Description == "" {
			entry.meta.Description = metric.Description
		}
		if metric.Timestamp.Before(entry.meta.MinTime) {
			entry.meta.MinTime = metric.Timestamp
		}
		if metric.Timestamp.After(entry.meta.MaxTime) {
			entry.meta.MaxTime = metric.Timestamp
		}
	}
	if len(byKey) == 0 {
		return nil
	}
	out := make([]MetricSeriesMeta, 0, len(byKey))
	for _, entry := range byKey {
		out = append(out, entry.meta)
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].MetricName != out[b].MetricName {
			return out[a].MetricName < out[b].MetricName
		}
		return out[a].Service < out[b].Service
	})
	return out
}

// metricSeriesKey builds the identity key for a metric record.
func metricSeriesKey(metric MetricRecord) string {
	names := make([]string, 0, len(metric.Labels))
	for name := range metric.Labels {
		names = append(names, name)
	}
	sort.Strings(names)
	var builder strings.Builder
	builder.WriteString(metric.MetricName)
	builder.WriteByte(0)
	builder.WriteString(metric.Service)
	for _, name := range names {
		builder.WriteByte(0)
		builder.WriteString(name)
		builder.WriteByte('=')
		builder.WriteString(metric.Labels[name])
	}
	return builder.String()
}

func collectLogServices(logs []LogRecord) []string {
	services := make(map[string]struct{})
	for _, log := range logs {
		if log.Service == "" {
			continue
		}
		services[log.Service] = struct{}{}
	}
	return sortedKeys(services)
}

func collectLogLevels(logs []LogRecord) []string {
	levels := make(map[string]struct{})
	for _, log := range logs {
		if log.Level == "" {
			continue
		}
		levels[log.Level] = struct{}{}
		if len(levels) > maxManifestLabelValues {
			return nil
		}
	}
	return sortedKeys(levels)
}

// Manifest label dictionaries are only used for safe positive pruning. Omit a
// key when its cardinality exceeds the cap so a missing value never becomes a
// false negative.
const (
	maxManifestLabelKeys   = 64
	maxManifestLabelValues = 64
)

func collectLogLabelValues(logs []LogRecord) map[string][]string {
	valuesByName := make(map[string]map[string]struct{})
	for _, log := range logs {
		for name, value := range log.Labels {
			if name == "" || value == "" {
				continue
			}
			values := valuesByName[name]
			if values == nil {
				if len(valuesByName) >= maxManifestLabelKeys {
					continue
				}
				values = make(map[string]struct{})
				valuesByName[name] = values
			}
			if len(values) >= maxManifestLabelValues {
				continue
			}
			values[value] = struct{}{}
		}
	}
	if len(valuesByName) == 0 {
		return nil
	}
	out := make(map[string][]string, len(valuesByName))
	for name, values := range valuesByName {
		// Only retain complete dictionaries. A truncated list could be mistaken
		// for "all values in this chunk" and prune a real match.
		if len(values) >= maxManifestLabelValues {
			continue
		}
		out[name] = sortedKeys(values)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func buildLogTraceBloom(logs []LogRecord) []byte {
	traceIDs := make([]string, 0, len(logs))
	for _, log := range logs {
		if log.TraceID != "" {
			traceIDs = append(traceIDs, log.TraceID)
		}
	}
	return buildTraceBloomFromIDs(traceIDs)
}

func collectMetricServices(metrics []MetricRecord) []string {
	services := make(map[string]struct{})
	for _, metric := range metrics {
		if metric.Service == "" {
			continue
		}
		services[metric.Service] = struct{}{}
	}
	return sortedKeys(services)
}

func collectMetricNames(metrics []MetricRecord) []string {
	names := make(map[string]struct{})
	for _, metric := range metrics {
		if metric.MetricName == "" {
			continue
		}
		names[metric.MetricName] = struct{}{}
	}
	return sortedKeys(names)
}

// Metric manifest label dictionaries are used for safe positive pruning and
// label discovery. A single chunk can contain pathological cardinality, so cap
// the total dictionary size and mark the chunk for sidecar-free discovery
// fallback instead of writing an unbounded metadata object.
const maxMetricManifestLabelValues = 4096

func collectMetricLabelValues(metrics []MetricRecord) (map[string][]string, bool) {
	valuesByName := make(map[string]map[string]struct{})
	total := 0
	truncated := false
	for _, metric := range metrics {
		for name, value := range metric.Labels {
			if name == "" || value == "" {
				continue
			}
			values := valuesByName[name]
			if values == nil {
				values = make(map[string]struct{})
				valuesByName[name] = values
			}
			if _, ok := values[value]; ok {
				continue
			}
			if total >= maxMetricManifestLabelValues {
				truncated = true
				continue
			}
			values[value] = struct{}{}
			total++
		}
	}
	if truncated {
		return nil, true
	}
	if len(valuesByName) == 0 {
		return nil, false
	}
	out := make(map[string][]string, len(valuesByName))
	for name, values := range valuesByName {
		out[name] = sortedKeys(values)
	}
	return out, false
}

func collectTraceServices(spans []SpanRecord) []string {
	services := make(map[string]struct{})
	for _, span := range spans {
		if span.Service == "" {
			continue
		}
		services[span.Service] = struct{}{}
	}
	return sortedKeys(services)
}

func sortedKeys(values map[string]struct{}) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	for value := range values {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

func buildTraceBloom(spans []SpanRecord) []byte {
	traceIDs := make([]string, 0, len(spans))
	for _, span := range spans {
		if span.TraceID != "" {
			traceIDs = append(traceIDs, span.TraceID)
		}
	}
	return buildTraceBloomFromIDs(traceIDs)
}

func buildTraceBloomFromIDs(traceIDs []string) []byte {
	if len(traceIDs) == 0 {
		return nil
	}
	// Size the filter from the number of IDs. A fixed 256-byte filter
	// saturates after a few hundred IDs and makes trace-id pruning useless.
	const (
		minBloomBytes = 256
		maxBloomBytes = 1 << 20
		bloomHashes   = 4
	)
	bloomBytes := minBloomBytes
	if wanted := len(traceIDs) * 2; wanted > bloomBytes {
		bloomBytes = wanted
	}
	if bloomBytes > maxBloomBytes {
		bloomBytes = maxBloomBytes
	}

	bloom := make([]byte, bloomBytes)
	for _, traceID := range traceIDs {
		indexes := bloomIndexes(traceID, bloomBytes*8, bloomHashes)
		for _, idx := range indexes {
			byteIdx := idx / 8
			bitIdx := idx % 8
			bloom[byteIdx] |= 1 << bitIdx
		}
	}
	return bloom
}

func bloomIndexes(value string, bitCount, hashCount int) []int {
	primary := fnv.New64a()
	_, _ = primary.Write([]byte(value))
	primarySum := primary.Sum64()

	secondary := fnv.New64()
	_, _ = secondary.Write([]byte(value))
	secondarySum := secondary.Sum64()
	if secondarySum == 0 {
		secondarySum = 1
	}

	indexes := make([]int, 0, hashCount)
	for idx := 0; idx < hashCount; idx++ {
		combined := primarySum + uint64(idx)*secondarySum
		indexes = append(indexes, int(combined%uint64(bitCount)))
	}
	return indexes
}
