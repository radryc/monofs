package logengine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/radryc/monofs/internal/storage/logquery"
)

// pathMatchErrStore fails reads whose path contains a marker, delegating
// everything else to the wrapped store. It lets tests reach deep error
// branches without breaking manifest loading.
type pathMatchErrStore struct {
	inner  ObjectStoreBackend
	marker string
	err    error
}

func (s *pathMatchErrStore) Write(ctx context.Context, path string, reader io.Reader) error {
	return s.inner.Write(ctx, path, reader)
}
func (s *pathMatchErrStore) Read(ctx context.Context, path string) (io.ReadSeekCloser, error) {
	if strings.Contains(path, s.marker) {
		return nil, s.err
	}
	return s.inner.Read(ctx, path)
}
func (s *pathMatchErrStore) ListChunks(ctx context.Context, prefix string) ([]string, error) {
	return s.inner.ListChunks(ctx, prefix)
}
func (s *pathMatchErrStore) Delete(ctx context.Context, path string) error {
	return s.inner.Delete(ctx, path)
}

func TestCompileLogQueryErrorsTierA(t *testing.T) {
	t.Parallel()

	if _, err := compileLogQuery(logquery.Query{Matchers: []logquery.Matcher{{Name: "env", Op: "=~", Value: "["}}}); err == nil {
		t.Fatal("expected matcher regexp error")
	}
	if _, err := compileLogQuery(logquery.Query{LineFilters: []logquery.LineFilter{{Op: "|~", Value: "["}}}); err == nil {
		t.Fatal("expected line filter regexp error")
	}
	if err := (&QueryEngine{}).StreamLogs(context.Background(), `{env=~"["}`, "", time.Time{}, time.Time{}, 0, func(LogRecord) error { return nil }); err == nil {
		t.Fatal("expected compile error through StreamLogs")
	}
}

func TestLogCandidatesIDPruningTierA(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 11, 27, 1, 0, 0, 0, time.UTC)
	from, to := base, base.Add(time.Hour)
	outside := base.Add(3 * time.Hour)
	before := base.Add(-3 * time.Hour)
	chunkAfter := FormatTimePrefixedChunkID(outside, outside.Add(time.Minute), "chunk-a")
	chunkBefore := FormatTimePrefixedChunkID(before, before.Add(time.Minute), "chunk-b")

	store := NewCachedStore(&stubObjectStore{reads: map[string]string{}}, t.TempDir())
	q := NewQueryEngine(store)
	observer := beginQueryPathObservation(SignalLogs)
	defer observer.finish()
	candidates, err := q.logCandidates(context.Background(), []string{chunkAfter, chunkBefore}, "", compiledLogQuery{}, from, to, observer)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 0 {
		t.Fatalf("candidates = %+v", candidates)
	}

	metricChunkAfter := FormatTimePrefixedChunkID(outside, outside.Add(time.Minute), "chunk-a")
	metricChunkBefore := FormatTimePrefixedChunkID(before, before.Add(time.Minute), "chunk-b")
	mobserver := beginQueryPathObservation(SignalMetrics)
	defer mobserver.finish()
	metricCandidates, err := q.metricCandidates(context.Background(), []string{metricChunkAfter, metricChunkBefore}, MetricQuery{}, nil, from, to, mobserver)
	if err != nil {
		t.Fatal(err)
	}
	if len(metricCandidates) != 0 {
		t.Fatalf("metric candidates = %+v", metricCandidates)
	}

	traceAfter := FormatTimePrefixedChunkID(outside, outside.Add(time.Minute), "chunk-a")
	traceBefore := FormatTimePrefixedChunkID(before, before.Add(time.Minute), "chunk-b")
	tobserver := beginQueryPathObservation(SignalTraces)
	defer tobserver.finish()
	traceCandidates, err := q.traceCandidates(context.Background(), []string{traceAfter, traceBefore}, "", "", from, to, tobserver)
	if err != nil {
		t.Fatal(err)
	}
	if len(traceCandidates) != 0 {
		t.Fatalf("trace candidates = %+v", traceCandidates)
	}
}

func TestLogStreamScopeLegacyChunkTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	engine := New(NewMockS3Store(t.TempDir()), Config{LocalCacheDir: t.TempDir()})
	base := time.Date(2026, 11, 27, 2, 0, 0, 0, time.UTC)
	if err := engine.IngestLogs(ctx, "chunk-legacy-scope", []LogRecord{
		{Timestamp: base, Service: "svc", RawMessage: "x", Labels: map[string]string{"guardian.partition": "p2"}},
	}); err != nil {
		t.Fatal(err)
	}
	paths, err := engine.store.ListChunkPaths(ctx, SignalLogs, time.Time{}, time.Time{})
	if err != nil || len(paths) != 1 {
		t.Fatalf("paths = %v, %v", paths, err)
	}
	manifest, err := engine.store.ReadManifest(ctx, SignalLogs, paths[0])
	if err != nil {
		t.Fatal(err)
	}
	// Clear the manifest partition dictionary so the scope filter is applied
	// row-by-row instead of pruning the chunk up front.
	manifest.Partitions = nil
	writeTierAManifest(t, engine.store, SignalLogs, paths[0], manifest)
	engine.store.chunks["chunks/logs"] = chunkListCacheEntry{chunkIDs: []string{paths[0]}, expiresAt: time.Now().Add(time.Hour)}

	restricted := WithQueryScope(ctx, QueryScope{Restricted: true, Partitions: []string{"p1"}})
	var seen []LogRecord
	if err := engine.query.StreamLogs(restricted, `{service="svc"}`, "svc", time.Time{}, time.Time{}, 0, func(record LogRecord) error {
		seen = append(seen, record)
		return nil
	}); err != nil || len(seen) != 0 {
		t.Fatalf("legacy scoped logs = %d, %v", len(seen), err)
	}
}

func TestLogTopNBreakAndReplacementTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	engine := New(NewMockS3Store(t.TempDir()), Config{LocalCacheDir: t.TempDir()})
	base := time.Date(2026, 11, 27, 3, 0, 0, 0, time.UTC)
	chunks := map[string][]LogRecord{
		"chunk-top-a": {
			{Timestamp: base.Add(time.Minute), Service: "svc", RawMessage: "a1"},
			{Timestamp: base.Add(10 * time.Minute), Service: "svc", RawMessage: "a10"},
		},
		"chunk-top-b": {
			{Timestamp: base.Add(9 * time.Minute), Service: "svc", RawMessage: "b9"},
		},
		"chunk-top-c": {
			{Timestamp: base, Service: "svc", RawMessage: "c0"},
		},
	}
	for chunkID, records := range chunks {
		if err := engine.IngestLogs(ctx, chunkID, records); err != nil {
			t.Fatal(err)
		}
	}
	logs, err := engine.QueryLogs(ctx, `{service="svc"}`, "", time.Time{}, time.Time{}, 2)
	if err != nil || len(logs) != 2 {
		t.Fatalf("top logs = %+v, %v", logs, err)
	}
	if logs[0].RawMessage != "a10" || logs[1].RawMessage != "b9" {
		t.Fatalf("top logs = %+v", logs)
	}

	// Trace top-N uses the same heap logic.
	for chunkID, records := range map[string][]SpanRecord{
		"chunk-top-t1": {
			{Timestamp: base.Add(time.Minute), TraceID: "t", SpanID: "s1", Service: "svc"},
			{Timestamp: base.Add(10 * time.Minute), TraceID: "t", SpanID: "s10", Service: "svc"},
		},
		"chunk-top-t2": {
			{Timestamp: base.Add(9 * time.Minute), TraceID: "t", SpanID: "s9", Service: "svc"},
		},
	} {
		if err := engine.IngestTraces(ctx, chunkID, records); err != nil {
			t.Fatal(err)
		}
	}
	spans, err := engine.QueryTraces(ctx, "", "svc", time.Time{}, time.Time{}, 2)
	if err != nil || len(spans) != 2 {
		t.Fatalf("top spans = %+v, %v", spans, err)
	}
	if spans[0].SpanID != "s10" || spans[1].SpanID != "s9" {
		t.Fatalf("top spans = %+v", spans)
	}
}

func TestMetricErrorBranchesTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	base := time.Date(2026, 11, 27, 4, 0, 0, 0, time.UTC)

	// Listing failure.
	broken := NewQueryEngine(NewCachedStore(&tierAErrStore{listErr: errors.New("list down")}, t.TempDir()))
	if err := broken.StreamMetrics(ctx, MetricQuery{}, time.Time{}, time.Time{}, func(MetricRecord) error { return nil }); err == nil {
		t.Fatal("expected metric listing error")
	}

	// Matcher compilation failure.
	engine := New(NewMockS3Store(t.TempDir()), Config{LocalCacheDir: t.TempDir()})
	if err := engine.IngestMetrics(ctx, "chunk-metric-errors", []MetricRecord{{Timestamp: base, Service: "svc", MetricName: "cpu", Value: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := engine.query.StreamMetrics(ctx, MetricQuery{LabelMatchers: []MetricLabelMatcher{{Name: "env", Type: MetricMatchType("bogus")}}}, time.Time{}, time.Time{}, func(MetricRecord) error { return nil }); err == nil {
		t.Fatal("expected matcher compile error")
	}
	if _, _, err := engine.query.metricDiscoveryCandidates(ctx, MetricQuery{LabelMatchers: []MetricLabelMatcher{{Name: "env", Type: MetricMatchType("bogus")}}}, time.Time{}, time.Time{}); err == nil {
		t.Fatal("expected discovery matcher compile error")
	}

	// Scan failure that is not a ghost chunk.
	dir := t.TempDir()
	remote := NewMockS3Store(dir)
	failing := New(remote, Config{LocalCacheDir: t.TempDir()})
	if err := failing.IngestMetrics(ctx, "chunk-metric-scan", []MetricRecord{{Timestamp: base, Service: "svc", MetricName: "cpu", Value: 1}}); err != nil {
		t.Fatal(err)
	}
	failing.query.store = NewCachedStore(&pathMatchErrStore{inner: remote, marker: "segment.parquet", err: errors.New("scan down")}, t.TempDir())
	if err := failing.query.StreamMetrics(ctx, MetricQuery{}, time.Time{}, time.Time{}, func(MetricRecord) error { return nil }); err == nil {
		t.Fatal("expected metric scan error")
	}
	scanPaths, err := failing.query.store.ListChunkPaths(ctx, SignalMetrics, time.Time{}, time.Time{})
	if err != nil || len(scanPaths) == 0 {
		t.Fatalf("scan paths = %v, %v", scanPaths, err)
	}
	if err := os.Remove(filepath.Join(dir, filepath.FromSlash(filepath.Join("chunks", string(SignalMetrics), scanPaths[0], "series.index.json")))); err != nil {
		t.Fatal(err)
	}
	if err := failing.query.StreamMetricSeries(ctx, MetricQuery{}, time.Time{}, time.Time{}, func(MetricSeriesMeta) error { return nil }); err == nil {
		t.Fatal("expected series scan error")
	}

	// Series index read failure that is not a ghost chunk.
	seriesEngine := New(remote, Config{LocalCacheDir: t.TempDir()})
	if err := seriesEngine.IngestMetrics(ctx, "chunk-metric-series", []MetricRecord{{Timestamp: base, Service: "svc", MetricName: "cpu", Value: 1}}); err != nil {
		t.Fatal(err)
	}
	seriesEngine.query.store = NewCachedStore(&pathMatchErrStore{inner: remote, marker: "series.index.json", err: errors.New("series down")}, t.TempDir())
	if err := seriesEngine.query.StreamMetricSeries(ctx, MetricQuery{}, time.Time{}, time.Time{}, func(MetricSeriesMeta) error { return nil }); err == nil {
		t.Fatal("expected series index error")
	}
	paths, err := seriesEngine.store.ListChunkPaths(ctx, SignalMetrics, time.Time{}, time.Time{})
	if err != nil || len(paths) == 0 {
		t.Fatalf("paths = %v, %v", paths, err)
	}
	observer := beginQueryPathObservation(SignalMetrics)
	defer observer.finish()
	if _, err := seriesEngine.query.metricSeriesForChunk(ctx, candidateChunk{chunkID: paths[0]}, observer); err == nil {
		t.Fatal("expected metricSeriesForChunk error")
	}
	if _, err := seriesEngine.query.discoverMetricNames(ctx, MetricQuery{Service: "svc"}, time.Time{}, time.Time{}); err == nil {
		t.Fatal("expected series discovery error")
	}
}

func TestMetricSeriesFallbackAndLimitsTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	remote := NewMockS3Store(dir)
	engine := New(remote, Config{LocalCacheDir: t.TempDir()})
	base := time.Date(2026, 11, 27, 5, 0, 0, 0, time.UTC)

	if err := engine.IngestMetrics(ctx, "chunk-metric-large", []MetricRecord{
		{Timestamp: base, Service: "svc", MetricName: "metric_1", Value: 1, Labels: map[string]string{"host": "host-a"}},
		{Timestamp: base.Add(time.Second), Service: "svc", MetricName: "metric_2", Value: 2, Labels: map[string]string{"host": "host-b"}},
	}); err != nil {
		t.Fatal(err)
	}
	paths, err := engine.store.ListChunkPaths(ctx, SignalMetrics, time.Time{}, time.Time{})
	if err != nil || len(paths) != 1 {
		t.Fatalf("paths = %v, %v", paths, err)
	}
	manifest, err := engine.store.ReadManifest(ctx, SignalMetrics, paths[0])
	if err != nil {
		t.Fatal(err)
	}
	manifest.MetricLabelValues = nil
	manifest.MetricLabelValuesTruncated = true
	writeTierAManifest(t, engine.store, SignalMetrics, paths[0], manifest)

	q := NewQueryEngine(NewCachedStore(remote, t.TempDir()))
	names, err := q.discoverMetricNames(ctx, MetricQuery{MetricName: "metric_1", Service: "svc"}, time.Time{}, time.Time{})
	if err != nil || len(names) != 1 || names[0].MetricName != "metric_1" {
		t.Fatalf("series names = %+v, %v", names, err)
	}
	values, err := q.discoverMetricLabelValues(ctx, MetricQuery{MetricName: "metric_1"}, "host", time.Time{}, time.Time{})
	if err != nil || len(values) != 2 {
		t.Fatalf("series values = %+v, %v", values, err)
	}
	if values, err := q.discoverMetricLabelValues(ctx, MetricQuery{MetricName: "metric_1"}, "missing", time.Time{}, time.Time{}); err != nil || len(values) != 0 {
		t.Fatalf("missing label values = %v, %v", values, err)
	}

	// Legacy fallback: no series index forces the Parquet scan projection.
	if err := os.Remove(filepath.Join(dir, filepath.FromSlash(filepath.Join("chunks", string(SignalMetrics), paths[0], "series.index.json")))); err != nil {
		t.Fatal(err)
	}
	legacy := NewQueryEngine(NewCachedStore(remote, t.TempDir()))
	names, err = legacy.discoverMetricNames(ctx, MetricQuery{MetricName: "metric_1", Service: "svc"}, time.Time{}, time.Time{})
	if err != nil || len(names) != 1 {
		t.Fatalf("legacy names = %+v, %v", names, err)
	}
	values, err = legacy.discoverMetricLabelValues(ctx, MetricQuery{MetricName: "metric_1"}, "host", time.Time{}, time.Time{})
	if err != nil || len(values) != 2 {
		t.Fatalf("legacy values = %+v, %v", values, err)
	}

	// Legacy fallback scan errors surface.
	failing := NewQueryEngine(NewCachedStore(&pathMatchErrStore{inner: remote, marker: "segment.parquet", err: errors.New("scan down")}, t.TempDir()))
	if _, err := failing.discoverMetricNames(ctx, MetricQuery{Service: "svc"}, time.Time{}, time.Time{}); err == nil {
		t.Fatal("expected legacy discovery scan error")
	}
	if _, err := failing.discoverMetricLabelValues(ctx, MetricQuery{}, "host", time.Time{}, time.Time{}); err == nil {
		t.Fatal("expected legacy label value scan error")
	}
}

func TestTraceStreamErrorBranchesTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	broken := NewQueryEngine(NewCachedStore(&tierAErrStore{listErr: errors.New("list down")}, t.TempDir()))
	if err := broken.StreamTraces(ctx, "", "", time.Time{}, time.Time{}, 0, func(SpanRecord) error { return nil }); err == nil {
		t.Fatal("expected trace listing error")
	}
	if _, err := broken.traceDiscoveryManifests(ctx, time.Time{}, time.Time{}); err == nil {
		t.Fatal("expected trace discovery listing error")
	}

	// Scan failure that is not a ghost chunk on the merged path.
	dir := t.TempDir()
	remote := NewMockS3Store(dir)
	engine := New(remote, Config{LocalCacheDir: t.TempDir()})
	base := time.Date(2026, 11, 27, 6, 0, 0, 0, time.UTC)
	if err := engine.IngestTraces(ctx, "chunk-trace-scan", []SpanRecord{{Timestamp: base, TraceID: "t", SpanID: "s", Service: "svc"}}); err != nil {
		t.Fatal(err)
	}
	engine.query.store = NewCachedStore(&pathMatchErrStore{inner: remote, marker: "segment.parquet", err: errors.New("scan down")}, t.TempDir())
	if err := engine.query.StreamTraces(ctx, "", "", time.Time{}, time.Time{}, 0, func(SpanRecord) error { return nil }); err == nil {
		t.Fatal("expected trace scan error")
	}
	if err := engine.query.StreamTraces(ctx, "", "", time.Time{}, time.Time{}, 1, func(SpanRecord) error { return nil }); err == nil {
		t.Fatal("expected top-N trace scan error")
	}
}

func TestCompactorBranchesTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	engine := New(NewMockS3Store(dir), Config{LocalCacheDir: t.TempDir()})
	base := time.Date(2026, 11, 27, 7, 0, 0, 0, time.UTC)

	// Invalid ranges and default options.
	if _, err := engine.CompactRange(ctx, SignalLogs, time.Time{}, base); err == nil {
		t.Fatal("expected zero range error")
	}
	if _, err := engine.CompactRange(ctx, SignalLogs, base, base); err == nil {
		t.Fatal("expected empty range error")
	}
	if _, err := engine.CompactRange(ctx, SignalLogs, base.Add(time.Hour), base); err == nil {
		t.Fatal("expected inverted range error")
	}

	// Fewer than two raw chunks is a no-op.
	ingest := func(chunkID string, ts time.Time) {
		t.Helper()
		if err := engine.IngestLogs(ctx, chunkID, []LogRecord{{Timestamp: ts, Service: "svc", RawMessage: chunkID}}); err != nil {
			t.Fatal(err)
		}
	}
	ingest("chunk-single", base.Add(time.Minute))
	if result, err := engine.CompactRange(ctx, SignalLogs, base, base.Add(time.Hour)); err != nil || result.OutputChunks != 0 {
		t.Fatalf("single chunk compaction = %+v, %v", result, err)
	}

	// An orphaned compacted output (no marker) is removed.
	orphanID := fmt.Sprintf("compact-%d-%d-1", base.Add(-time.Hour).UnixNano(), base.UnixNano())
	writeTierATestFile(t, dir, filepath.ToSlash(filepath.Join("chunks", "logs", orphanID, "metadata.json")), fmt.Sprintf(`{"chunk_id":%q,"compaction_group":"missing"}`, orphanID))
	delete(engine.store.chunks, "chunks/logs")
	if result, err := engine.CompactRange(ctx, SignalLogs, base, base.Add(time.Hour)); err != nil || result.DeletedChunks == 0 {
		t.Fatalf("orphan compaction = %+v, %v", result, err)
	}

	// Legacy compacted chunks (no provenance) block compaction of raw chunks.
	writeTierATestFile(t, dir, filepath.ToSlash(filepath.Join("chunks", "logs", "compact-legacy", "metadata.json")), `{"ChunkID":"compact-legacy"}`)
	ingest("chunk-raw-legacy", base.Add(2*time.Minute))
	delete(engine.store.chunks, "chunks/logs")
	if result, err := engine.CompactRange(ctx, SignalLogs, base, base.Add(time.Hour)); err != nil || result.OutputChunks != 0 {
		t.Fatalf("legacy compaction = %+v, %v", result, err)
	}

	// A cancelled context stops after cleanup.
	engine3 := New(NewMockS3Store(t.TempDir()), Config{LocalCacheDir: t.TempDir()})
	for i := 0; i < 2; i++ {
		if err := engine3.IngestLogs(ctx, fmt.Sprintf("chunk-cancel-%d", i), []LogRecord{{Timestamp: base.Add(time.Duration(i) * time.Minute), Service: "svc", RawMessage: "x"}}); err != nil {
			t.Fatal(err)
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := engine3.CompactRange(cancelled, SignalLogs, base, base.Add(time.Hour)); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled compaction = %v", err)
	}

	// Accumulator flush errors propagate when a new hourly bucket starts and
	// when the record budget is reached.
	flushErr := errors.New("flush down")
	acc := newCompactAccumulator[LogRecord](compactionOptions(SignalLogs), func(record LogRecord) time.Time { return record.Timestamp }, estimateLogRecordSize, func(any, time.Time, time.Time) error {
		return flushErr
	})
	if err := acc.Add(LogRecord{Timestamp: base}); err != nil {
		t.Fatal(err)
	}
	if err := acc.Add(LogRecord{Timestamp: base.Add(2 * time.Hour)}); !errors.Is(err, flushErr) {
		t.Fatalf("bucket flush error = %v", err)
	}
	acc = newCompactAccumulator[LogRecord](CompactionOptions{MaxRecords: 1, MaxBytes: 1}, func(record LogRecord) time.Time { return record.Timestamp }, estimateLogRecordSize, func(any, time.Time, time.Time) error {
		return flushErr
	})
	if err := acc.Add(LogRecord{Timestamp: base}); !errors.Is(err, flushErr) {
		t.Fatalf("budget flush error = %v", err)
	}
	if err := acc.Flush(); err != nil {
		t.Fatalf("empty flush = %v", err)
	}

	// An empty compaction write is a no-op.
	engine2 := New(NewMockS3Store(t.TempDir()), Config{LocalCacheDir: t.TempDir()})
	engine2.compactor.compactionGroup = "group"
	if _, err := engine2.compactor.writeLogCompacted(ctx, nil, 0, new(int), []string{"src"}); err != nil {
		t.Fatalf("empty write: %v", err)
	}
}

func TestCleanupMarkerReadErrorsTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	root := filepath.Join(dir, "chunks", "logs", "compaction-runs")
	if err := os.MkdirAll(filepath.Join(root, "g-err"), 0o755); err != nil {
		t.Fatal(err)
	}
	engine := New(NewMockS3Store(dir), Config{LocalCacheDir: t.TempDir()})
	// Listing failure inside cleanup.
	engine.compactor.store = NewCachedStore(&tierAErrStore{listErr: errors.New("list down")}, t.TempDir())
	if _, err := engine.compactor.cleanupCompactionMarkers(ctx, SignalLogs); err == nil {
		t.Fatal("expected marker listing error")
	}
	// Marker read failure that is not a ghost chunk.
	engine.compactor.store = NewCachedStore(&pathMatchErrStore{inner: NewMockS3Store(dir), marker: "marker.json", err: errors.New("read down")}, t.TempDir())
	if _, err := engine.compactor.cleanupCompactionMarkers(ctx, SignalLogs); err == nil {
		t.Fatal("expected marker read error")
	}
}
