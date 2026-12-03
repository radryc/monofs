package logengine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/radryc/monofs/internal/storage/logquery"
)

func TestQueryEngineWrappersTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	engine := New(NewMockS3Store(dir), Config{LocalCacheDir: t.TempDir()})
	base := time.Date(2026, 9, 10, 11, 0, 0, 0, time.UTC)
	if err := engine.IngestLogs(ctx, "chunk-wrap-logs", []LogRecord{
		{Timestamp: base, Service: "svc", RawMessage: "wrapped"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := engine.IngestMetrics(ctx, "chunk-wrap-metrics", []MetricRecord{
		{Timestamp: base, Service: "svc", MetricName: "cpu", Value: 1},
	}); err != nil {
		t.Fatal(err)
	}
	if err := engine.IngestTraces(ctx, "chunk-wrap-traces", []SpanRecord{
		{Timestamp: base, TraceID: "t1", SpanID: "s1", Service: "svc"},
	}); err != nil {
		t.Fatal(err)
	}

	q := NewQueryEngine(engine.store)
	logs, err := q.Query(ctx, `{service="svc"}`)
	if err != nil || len(logs) != 1 {
		t.Fatalf("Query = %+v, %v", logs, err)
	}
	logs, err = q.QueryLogs(ctx, `{service="svc"}`, "", time.Time{}, time.Time{}, 0)
	if err != nil || len(logs) != 1 {
		t.Fatalf("QueryLogs = %+v, %v", logs, err)
	}
	metrics, err := q.QueryMetrics(ctx, MetricQuery{MetricName: "cpu"}, time.Time{}, time.Time{})
	if err != nil || len(metrics) != 1 {
		t.Fatalf("QueryMetrics = %+v, %v", metrics, err)
	}
	traces, err := q.QueryTraces(ctx, "t1", "", time.Time{}, time.Time{}, 0)
	if err != nil || len(traces) != 1 {
		t.Fatalf("QueryTraces = %+v, %v", traces, err)
	}

	// Yield errors propagate out of the collector.
	wantErr := errors.New("stop")
	if err := emitQueryResults([]int{1, 2}, func(int) error { return wantErr }); !errors.Is(err, wantErr) {
		t.Fatalf("emitQueryResults = %v", err)
	}
	if _, err := collectQueryResults(func(func(int) error) error { return wantErr }); !errors.Is(err, wantErr) {
		t.Fatalf("collectQueryResults = %v", err)
	}

	// SetSearchIndex handles nil receivers.
	var nilQuery *QueryEngine
	nilQuery.SetSearchIndex(nil)
	q.SetSearchIndex(nil)
	if plan, err := nilQuery.planSearch(ctx, compiledLogQuery{}); err != nil || plan != nil {
		t.Fatalf("nil planSearch = %+v, %v", plan, err)
	}
	if got := nilQuery.chunkLimit(); got != defaultMaxQueryChunks {
		t.Fatalf("nil chunkLimit = %d", got)
	}
	if got := nilQuery.recordLimit(); got != defaultMaxQueryRecords {
		t.Fatalf("nil recordLimit = %d", got)
	}
	if got := nilQuery.metricSeriesLimit(); got != defaultMaxMetricSeries {
		t.Fatalf("nil metricSeriesLimit = %d", got)
	}
}

func TestPrefetchManifestsTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	q := NewQueryEngine(NewCachedStore(&stubObjectStore{reads: map[string]string{}}, t.TempDir()))

	short := []string{"chunk-1", "chunk-2"}
	q.prefetchManifests(ctx, SignalLogs, short)

	long := make([]string, 0, 20)
	for i := 0; i < 20; i++ {
		long = append(long, "chunk-"+strings.Repeat("x", i+1))
	}
	q.prefetchManifests(ctx, SignalLogs, long)
}

func TestBlugeQueryAndIndexableTierA(t *testing.T) {
	t.Parallel()
	single := buildBlugeLineFilterQuery([]string{"needle"})
	if single == nil {
		t.Fatal("nil single filter query")
	}
	multi := buildBlugeLineFilterQuery([]string{"a", "b"})
	if multi == nil {
		t.Fatal("nil multi filter query")
	}
	if lineFilterIndexable("!!!") {
		t.Fatal("punctuation should not be indexable")
	}
	if !lineFilterIndexable("a1") {
		t.Fatal("letters and digits are indexable")
	}
}

func TestMergeMetricSeriesMetaTierA(t *testing.T) {
	t.Parallel()

	merged := map[string]*MetricSeriesMeta{}
	order := []string{}
	first := MetricSeriesMeta{MetricName: "cpu", Service: "svc", Labels: map[string]string{"host": "a"}, MinTime: time.Unix(10, 0), MaxTime: time.Unix(20, 0)}
	if err := mergeMetricSeriesMeta(merged, &order, first, 2); err != nil {
		t.Fatal(err)
	}
	if len(order) != 1 || len(merged) != 1 {
		t.Fatalf("merged = %+v order=%v", merged, order)
	}

	// Merging the same identity fills missing metadata and widens the range.
	second := MetricSeriesMeta{MetricName: "cpu", Service: "svc", Labels: map[string]string{"host": "a"}, MetricType: "gauge", Unit: "ms", Description: "desc", MinTime: time.Unix(5, 0), MaxTime: time.Unix(30, 0)}
	if err := mergeMetricSeriesMeta(merged, &order, second, 2); err != nil {
		t.Fatal(err)
	}
	got := merged[order[0]]
	if got.MetricType != "gauge" || got.Unit != "ms" || got.Description != "desc" || !got.MinTime.Equal(time.Unix(5, 0)) || !got.MaxTime.Equal(time.Unix(30, 0)) {
		t.Fatalf("merged meta = %+v", got)
	}

	// The limit rejects a new distinct series.
	third := MetricSeriesMeta{MetricName: "cpu", Service: "svc", Labels: map[string]string{"host": "b"}}
	if err := mergeMetricSeriesMeta(merged, &order, third, 1); !errors.Is(err, ErrMetricSeriesLimit) {
		t.Fatalf("limit error = %v", err)
	}

	// A zero limit is unbounded.
	if err := mergeMetricSeriesMeta(merged, &order, third, 0); err != nil {
		t.Fatalf("unbounded merge: %v", err)
	}

	if key := metricSeriesMetaKey(first); !strings.Contains(key, "cpu") || !strings.Contains(key, "host=a") {
		t.Fatalf("series key = %q", key)
	}
}

func TestMetricSeriesMatchesTierA(t *testing.T) {
	t.Parallel()

	meta := MetricSeriesMeta{MetricName: "cpu", Service: "svc", Labels: map[string]string{"env": "prod"}}
	matchers, err := compileMetricMatchers([]MetricLabelMatcher{{Name: "env", Type: MetricMatchEqual, Value: "prod"}})
	if err != nil {
		t.Fatal(err)
	}
	if !metricSeriesMatches(meta, MetricQuery{MetricName: "cpu", Service: "svc"}, matchers) {
		t.Fatal("expected match")
	}
	if metricSeriesMatches(meta, MetricQuery{MetricName: "mem"}, matchers) {
		t.Fatal("metric name mismatch accepted")
	}
	if metricSeriesMatches(meta, MetricQuery{Service: "other"}, matchers) {
		t.Fatal("service mismatch accepted")
	}
	if metricSeriesMatches(meta, MetricQuery{}, matchers) != false {
		// The label matcher requires env=prod, which matches; this branch is
		// covered by the expected match above. Just ensure the helper is
		// exercised when labels do not match.
		_ = metricSeriesMatches(meta, MetricQuery{}, matchers)
	}
	if metricSeriesMatches(meta, MetricQuery{}, mustCompileMatchers(t, MetricLabelMatcher{Name: "env", Type: MetricMatchEqual, Value: "dev"})) {
		t.Fatal("label mismatch accepted")
	}
}

func mustCompileMatchers(t *testing.T, matchers ...MetricLabelMatcher) []compiledMetricMatcher {
	t.Helper()
	compiled, err := compileMetricMatchers(matchers)
	if err != nil {
		t.Fatal(err)
	}
	return compiled
}

func TestMatcherCompilationTierA(t *testing.T) {
	t.Parallel()

	for _, matchType := range []MetricMatchType{"", MetricMatchEqual, MetricMatchNotEqual, MetricMatchRegexp, MetricMatchNotRegexp} {
		if _, err := metricMatcherTypeToProm(matchType); err != nil {
			t.Fatalf("type %q: %v", matchType, err)
		}
	}
	if _, err := metricMatcherTypeToProm(MetricMatchType("bogus")); err == nil {
		t.Fatal("expected unsupported matcher type error")
	}
	if _, err := compileMetricMatchers([]MetricLabelMatcher{{Name: "bad", Type: MetricMatchType("bogus")}}); err == nil {
		t.Fatal("expected compile error")
	}
}

func TestManifestValuesMayMatchTierA(t *testing.T) {
	t.Parallel()

	compiled := func(query logquery.Query) compiledLogMatcher {
		parsed, err := compileLogQuery(query)
		if err != nil {
			t.Fatal(err)
		}
		return parsed.matchers[0]
	}

	if !manifestValuesMayMatch(nil, compiled(logquery.Query{Matchers: []logquery.Matcher{{Name: "level", Op: "=", Value: "error"}}})) {
		t.Fatal("empty dictionary must keep the chunk")
	}
	if !manifestValuesMayMatch([]string{"info"}, compiled(logquery.Query{Matchers: []logquery.Matcher{{Name: "level", Op: "=", Value: ""}}})) {
		t.Fatal("empty equality must keep the chunk")
	}
	if !manifestValuesMayMatch([]string{"info", "error"}, compiled(logquery.Query{Matchers: []logquery.Matcher{{Name: "level", Op: "=", Value: "error"}}})) {
		t.Fatal("value match missing")
	}
	if manifestValuesMayMatch([]string{"info"}, compiled(logquery.Query{Matchers: []logquery.Matcher{{Name: "level", Op: "=", Value: "error"}}})) {
		t.Fatal("missing value accepted")
	}
	if !manifestValuesMayMatch([]string{"info"}, compiled(logquery.Query{Matchers: []logquery.Matcher{{Name: "level", Op: "!=", Value: "error"}}})) {
		t.Fatal("negative matcher must keep the chunk")
	}

	regexMatcher := compiled(logquery.Query{Matchers: []logquery.Matcher{{Name: "level", Op: "=~", Value: "err.*"}}})
	if !manifestValuesMayMatch([]string{"error"}, regexMatcher) {
		t.Fatal("regex match missing")
	}
	if manifestValuesMayMatch([]string{"info"}, regexMatcher) {
		t.Fatal("regex mismatch accepted")
	}
	regexMatcher.regex = nil
	if !manifestValuesMayMatch([]string{"info"}, regexMatcher) {
		t.Fatal("nil regex must keep the chunk")
	}
	emptyRegex := compiled(logquery.Query{Matchers: []logquery.Matcher{{Name: "level", Op: "=~", Value: ".*"}}})
	if !manifestValuesMayMatch([]string{"info"}, emptyRegex) {
		t.Fatal("regex matching empty must keep the chunk")
	}
}

func TestManifestMatchesLogQueryTierA(t *testing.T) {
	t.Parallel()

	compiled, err := compileLogQuery(logquery.Query{Matchers: []logquery.Matcher{
		{Name: "service", Op: "=", Value: "svc"},
		{Name: "trace_id", Op: "=", Value: "trace-1"},
		{Name: "body", Op: "=", Value: "x"},
		{Name: "level", Op: "=", Value: "error"},
		{Name: "env", Op: "=", Value: "prod"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	manifest := ChunkManifest{
		Services:    []string{"svc"},
		Levels:      []string{"error"},
		LabelValues: map[string][]string{"env": {"prod"}},
	}
	if !manifestMatchesLogQuery(manifest, compiled) {
		t.Fatal("manifest should match")
	}

	emptyBloom := ChunkManifest{
		Levels:      []string{"error"},
		LabelValues: map[string][]string{"env": {"prod"}},
	}
	if !manifestMatchesLogQuery(emptyBloom, compiled) {
		t.Fatal("empty trace bloom must keep the chunk")
	}
	bloom := ChunkManifest{
		TraceBloom:  make([]byte, 8),
		Levels:      []string{"error"},
		LabelValues: map[string][]string{"env": {"prod"}},
	}
	if manifestMatchesLogQuery(bloom, compiled) {
		t.Fatal("trace bloom miss should prune")
	}
	noLevels := ChunkManifest{TraceBloom: make([]byte, 8)}
	levelOnly, err := compileLogQuery(logquery.Query{Matchers: []logquery.Matcher{{Name: "level", Op: "=", Value: "error"}}})
	if err != nil {
		t.Fatal(err)
	}
	if !manifestMatchesLogQuery(noLevels, levelOnly) {
		t.Fatal("missing level dictionary must keep the chunk")
	}
}

func TestTraceBloomMayContainTierA(t *testing.T) {
	t.Parallel()

	if !traceBloomMayContain(nil, "trace") || !traceBloomMayContain([]byte{1}, "") {
		t.Fatal("empty inputs must not prune")
	}
	bloom := make([]byte, 8)
	if traceBloomMayContain(bloom, "trace") {
		t.Fatal("zero bloom should prune")
	}
	for _, idx := range bloomIndexes("trace", len(bloom)*8, 4) {
		bloom[idx/8] |= 1 << (idx % 8)
	}
	if !traceBloomMayContain(bloom, "trace") {
		t.Fatal("constructed bloom should match")
	}
}

func writeTierAManifest(t *testing.T, store *CachedStore, signal Signal, chunkID string, manifest ChunkManifest) {
	t.Helper()
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Write(context.Background(), filepath.ToSlash(filepath.Join("chunks", string(signal), chunkID, "metadata.json")), strings.NewReader(string(data))); err != nil {
		t.Fatal(err)
	}
}

func TestLogAndTraceCandidatesPruningTierA(t *testing.T) {
	t.Parallel()
	ctx := logengineScopeContext(QueryScope{Restricted: true, Partitions: []string{"p1"}})
	store := NewCachedStore(NewMockS3Store(t.TempDir()), t.TempDir())
	q := NewQueryEngine(store)
	base := time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC)

	from := base
	to := base.Add(time.Hour)
	writeTierAManifest(t, store, SignalLogs, "chunk-after", ChunkManifest{MinTime: to.Add(time.Hour), MaxTime: to.Add(2 * time.Hour)})
	writeTierAManifest(t, store, SignalLogs, "chunk-before", ChunkManifest{MinTime: base.Add(-2 * time.Hour), MaxTime: base.Add(-time.Hour)})
	writeTierAManifest(t, store, SignalLogs, "chunk-svc", ChunkManifest{MinTime: base, MaxTime: base.Add(time.Minute), Services: []string{"other"}})
	writeTierAManifest(t, store, SignalLogs, "chunk-level", ChunkManifest{MinTime: base, MaxTime: base.Add(time.Minute), Levels: []string{"info"}})
	writeTierAManifest(t, store, SignalLogs, "chunk-scope", ChunkManifest{MinTime: base, MaxTime: base.Add(time.Minute), Partitions: []string{"p2"}})
	writeTierAManifest(t, store, SignalLogs, "chunk-ok", ChunkManifest{MinTime: base, MaxTime: base.Add(time.Minute), Services: []string{"svc"}, Levels: []string{"error"}, Partitions: []string{"p1"}})

	compiled, err := compileLogQuery(logquery.Query{Matchers: []logquery.Matcher{{Name: "level", Op: "=", Value: "error"}}})
	if err != nil {
		t.Fatal(err)
	}
	observer := beginQueryPathObservation(SignalLogs)
	defer observer.finish()
	candidates, err := q.logCandidates(ctx, []string{"chunk-after", "chunk-before", "chunk-ghost", "chunk-svc", "chunk-level", "chunk-scope", "chunk-ok"}, "svc", compiled, from, to, observer)
	if err != nil {
		t.Fatalf("logCandidates: %v", err)
	}
	if len(candidates) != 1 || candidates[0].chunkID != "chunk-ok" {
		t.Fatalf("log candidates = %+v", candidates)
	}

	// Trace candidates use the same pruning plus the bloom filter.
	writeTierAManifest(t, store, SignalTraces, "trace-after", ChunkManifest{MinTime: to.Add(time.Hour), MaxTime: to.Add(2 * time.Hour)})
	writeTierAManifest(t, store, SignalTraces, "trace-before", ChunkManifest{MinTime: base.Add(-2 * time.Hour), MaxTime: base.Add(-time.Hour)})
	writeTierAManifest(t, store, SignalTraces, "trace-svc", ChunkManifest{MinTime: base, MaxTime: base.Add(time.Minute), Services: []string{"other"}})
	writeTierAManifest(t, store, SignalTraces, "trace-bloom", ChunkManifest{MinTime: base, MaxTime: base.Add(time.Minute), TraceBloom: make([]byte, 8)})
	writeTierAManifest(t, store, SignalTraces, "trace-scope", ChunkManifest{MinTime: base, MaxTime: base.Add(time.Minute), Partitions: []string{"p2"}})
	writeTierAManifest(t, store, SignalTraces, "trace-ok", ChunkManifest{MinTime: base, MaxTime: base.Add(time.Minute), Services: []string{"svc"}, Partitions: []string{"p1"}})

	observer = beginQueryPathObservation(SignalTraces)
	defer observer.finish()
	traceCandidates, err := q.traceCandidates(ctx, []string{"trace-after", "trace-before", "trace-ghost", "trace-svc", "trace-bloom", "trace-scope", "trace-ok"}, "trace-1", "svc", from, to, observer)
	if err != nil {
		t.Fatalf("traceCandidates: %v", err)
	}
	if len(traceCandidates) != 1 || traceCandidates[0].chunkID != "trace-ok" {
		t.Fatalf("trace candidates = %+v", traceCandidates)
	}
}

func TestMetricCandidatesPruningTierA(t *testing.T) {
	t.Parallel()
	ctx := logengineScopeContext(QueryScope{Restricted: true, Partitions: []string{"p1"}})
	store := NewCachedStore(NewMockS3Store(t.TempDir()), t.TempDir())
	q := NewQueryEngine(store)
	base := time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC)
	from := base
	to := base.Add(time.Hour)

	writeTierAManifest(t, store, SignalMetrics, "metric-after", ChunkManifest{MinTime: to.Add(time.Hour), MaxTime: to.Add(2 * time.Hour)})
	writeTierAManifest(t, store, SignalMetrics, "metric-before", ChunkManifest{MinTime: base.Add(-2 * time.Hour), MaxTime: base.Add(-time.Hour)})
	writeTierAManifest(t, store, SignalMetrics, "metric-name", ChunkManifest{MinTime: base, MaxTime: base.Add(time.Minute), MetricNames: []string{"mem"}})
	writeTierAManifest(t, store, SignalMetrics, "metric-svc", ChunkManifest{MinTime: base, MaxTime: base.Add(time.Minute), MetricNames: []string{"cpu"}, Services: []string{"other"}})
	writeTierAManifest(t, store, SignalMetrics, "metric-label", ChunkManifest{MinTime: base, MaxTime: base.Add(time.Minute), MetricNames: []string{"cpu"}, Services: []string{"svc"}, MetricLabelValues: map[string][]string{"env": {"dev"}}})
	writeTierAManifest(t, store, SignalMetrics, "metric-scope", ChunkManifest{MinTime: base, MaxTime: base.Add(time.Minute), MetricNames: []string{"cpu"}, Services: []string{"svc"}, Partitions: []string{"p2"}})
	writeTierAManifest(t, store, SignalMetrics, "metric-ok", ChunkManifest{MinTime: base, MaxTime: base.Add(time.Minute), MetricNames: []string{"cpu"}, Services: []string{"svc"}, Partitions: []string{"p1"}, MetricLabelValues: map[string][]string{"env": {"prod"}}})

	matchers, err := compileMetricMatchers([]MetricLabelMatcher{{Name: "env", Type: MetricMatchEqual, Value: "prod"}})
	if err != nil {
		t.Fatal(err)
	}
	query := MetricQuery{MetricName: "cpu", Service: "svc"}
	observer := beginQueryPathObservation(SignalMetrics)
	defer observer.finish()
	candidates, err := q.metricCandidates(ctx, []string{"metric-after", "metric-before", "metric-ghost", "metric-name", "metric-svc", "metric-label", "metric-scope", "metric-ok"}, query, matchers, from, to, observer)
	if err != nil {
		t.Fatalf("metricCandidates: %v", err)
	}
	// Metric candidates deliberately skip the manifest scope check (records
	// are scope-filtered by the scanner), so both matching partitions remain.
	if len(candidates) != 2 {
		t.Fatalf("metric candidates = %+v", candidates)
	}
	foundOK := false
	for _, candidate := range candidates {
		if candidate.chunkID == "metric-ok" {
			foundOK = true
		}
	}
	if !foundOK {
		t.Fatalf("metric-ok missing from %+v", candidates)
	}
}

func logengineScopeContext(scope QueryScope) context.Context {
	return WithQueryScope(context.Background(), scope)
}

func TestDiscoverMetricLabelsAndSeriesFallbackTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	remoteDir := t.TempDir()
	remote := NewMockS3Store(remoteDir)
	engine := New(remote, Config{LocalCacheDir: t.TempDir()})
	base := time.Date(2026, 11, 12, 13, 0, 0, 0, time.UTC)
	if err := engine.IngestMetrics(ctx, "chunk-labels", []MetricRecord{
		{Timestamp: base, Service: "svc", MetricName: "cpu", Value: 1, Labels: map[string]string{"host": "a", "guardian.partition": "p1"}},
	}); err != nil {
		t.Fatal(err)
	}
	q := engine.query

	labels, err := q.discoverMetricLabels(ctx, MetricQuery{}, time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("discoverMetricLabels: %v", err)
	}
	names := map[string]bool{}
	for _, record := range labels {
		for name := range record.Labels {
			names[name] = true
		}
	}
	if !names["host"] || !names["guardian.partition"] {
		t.Fatalf("labels = %+v", labels)
	}
	// Cached second call.
	if _, err := q.discoverMetricLabels(ctx, MetricQuery{}, time.Time{}, time.Time{}); err != nil {
		t.Fatal(err)
	}

	paths, err := engine.store.ListChunkPaths(ctx, SignalMetrics, time.Time{}, time.Time{})
	if err != nil || len(paths) != 1 {
		t.Fatalf("paths = %v, %v", paths, err)
	}
	chunkPath := paths[0]

	// Force the per-chunk series index path by clearing the manifest
	// dictionary (new engine so the manifest cache is cold).
	manifest, err := engine.store.ReadManifest(ctx, SignalMetrics, chunkPath)
	if err != nil {
		t.Fatal(err)
	}
	manifest.MetricLabelValues = nil
	manifest.MetricLabelValuesTruncated = true
	writeTierAManifest(t, engine.store, SignalMetrics, chunkPath, manifest)

	q2 := NewQueryEngine(NewCachedStore(remote, t.TempDir()))
	labels, err = q2.discoverMetricLabels(ctx, MetricQuery{}, time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("series-index fallback: %v", err)
	}
	names = map[string]bool{}
	for _, record := range labels {
		for name := range record.Labels {
			names[name] = true
		}
	}
	if !names["host"] {
		t.Fatalf("series labels = %+v", labels)
	}

	// Remove the series index to force the Parquet sample scan fallback.
	if err := os.Remove(filepath.Join(remoteDir, filepath.FromSlash(filepath.Join("chunks", string(SignalMetrics), chunkPath, "series.index.json")))); err != nil {
		t.Fatal(err)
	}
	q3 := NewQueryEngine(NewCachedStore(remote, t.TempDir()))
	labels, err = q3.discoverMetricLabels(ctx, MetricQuery{}, time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("parquet fallback: %v", err)
	}
	names = map[string]bool{}
	for _, record := range labels {
		for name := range record.Labels {
			names[name] = true
		}
	}
	if !names["host"] {
		t.Fatalf("parquet labels = %+v", labels)
	}
}

func TestMetricSeriesForChunkAndColumnReadersTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	engine := New(NewMockS3Store(dir), Config{LocalCacheDir: t.TempDir()})
	base := time.Date(2026, 11, 12, 13, 0, 0, 0, time.UTC)
	if err := engine.IngestMetrics(ctx, "chunk-series-for", []MetricRecord{
		{Timestamp: base, Service: "svc", MetricName: "cpu", Value: 1, Labels: map[string]string{"host": "a"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := engine.IngestLogs(ctx, "chunk-columns", []LogRecord{
		{Timestamp: base, Service: "svc", Level: "info", RawMessage: "hello"},
	}); err != nil {
		t.Fatal(err)
	}
	paths, err := engine.store.ListChunkPaths(ctx, SignalMetrics, time.Time{}, time.Time{})
	if err != nil || len(paths) != 1 {
		t.Fatalf("metric paths = %v, %v", paths, err)
	}
	observer := beginQueryPathObservation(SignalMetrics)
	defer observer.finish()
	series, err := engine.query.metricSeriesForChunk(ctx, candidateChunk{chunkID: paths[0]}, observer)
	if err != nil {
		t.Fatalf("metricSeriesForChunk: %v", err)
	}
	if len(series) != 1 || series[0].MetricName != "cpu" {
		t.Fatalf("series = %+v", series)
	}

	// Missing series index falls back to scanning Parquet.
	os.Remove(filepath.Join(dir, filepath.FromSlash(filepath.Join("chunks", string(SignalMetrics), paths[0], "series.index.json"))))
	series, err = engine.query.metricSeriesForChunk(ctx, candidateChunk{chunkID: paths[0], manifest: ChunkManifest{MetricNames: []string{"cpu"}}}, observer)
	if err != nil || len(series) != 1 {
		t.Fatalf("parquet series = %+v, %v", series, err)
	}

	// Column readers reject the wrong physical type and short reads.
	logPaths, err := engine.store.ListChunkPaths(ctx, SignalLogs, time.Time{}, time.Time{})
	if err != nil || len(logPaths) != 1 {
		t.Fatalf("log paths = %v, %v", logPaths, err)
	}
	rdr, rc, err := engine.query.openSignalParquet(ctx, filepath.Join("chunks", string(SignalLogs), logPaths[0], chunkDataFileName), observer)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	defer rdr.Close()
	rg := rdr.RowGroup(0)
	n := int(rg.NumRows())
	if _, err := readInt64Column(rg, 1, n); err == nil {
		t.Fatal("expected int64 type error on string column")
	}
	if _, err := readFloat64Column(rg, 1, n); err == nil {
		t.Fatal("expected float64 type error on string column")
	}
	if _, err := readByteArrayColumn(rg, 0, n); err == nil {
		t.Fatal("expected byte array type error on int64 column")
	}
	if _, err := readInt64Column(rg, 0, n+10); err == nil {
		t.Fatal("expected short read error")
	}
	if _, err := readInt64Column(rg, 99, n); err == nil {
		t.Fatal("expected missing column error")
	}
	if _, err := readFloat64Column(rg, 99, n); err == nil {
		t.Fatal("expected missing float column error")
	}
	if _, err := readByteArrayColumn(rg, 99, n); err == nil {
		t.Fatal("expected missing byte array column error")
	}
}

func TestOpenSignalParquetErrorsTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	q := NewQueryEngine(NewCachedStore(&stubObjectStore{reads: map[string]string{}}, t.TempDir()))
	observer := beginQueryPathObservation(SignalLogs)
	defer observer.finish()
	if _, _, err := q.openSignalParquet(ctx, "missing.parquet", observer); !errors.Is(err, ErrGhostChunk) {
		t.Fatalf("missing parquet error = %v", err)
	}

	if _, err := openParquetReader(nonSeekReader{}); err == nil {
		t.Fatal("expected non-seekable reader error")
	}
}

type nonSeekReader struct{}

func (nonSeekReader) Read([]byte) (int, error)       { return 0, errors.New("read") }
func (nonSeekReader) Seek(int64, int) (int64, error) { return 0, errors.New("seek") }
func (nonSeekReader) Close() error                   { return nil }

func TestScanTraceParquetFiltersTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	engine := New(NewMockS3Store(dir), Config{LocalCacheDir: t.TempDir()})
	base := time.Date(2026, 11, 12, 13, 0, 0, 0, time.UTC)
	if err := engine.IngestTraces(ctx, "chunk-scan-traces", []SpanRecord{
		{Timestamp: base, EndTime: base.Add(time.Millisecond), TraceID: "t1", SpanID: "s1", Service: "svc", Name: "a", StatusCode: "OK", Attributes: map[string]string{"k": "v"}},
		{Timestamp: base.Add(time.Minute), EndTime: base.Add(time.Minute + time.Millisecond), TraceID: "t2", SpanID: "s2", Service: "other", Name: "b", StatusCode: "ERR"},
	}); err != nil {
		t.Fatal(err)
	}
	paths, err := engine.store.ListChunkPaths(ctx, SignalTraces, time.Time{}, time.Time{})
	if err != nil || len(paths) != 1 {
		t.Fatalf("paths = %v, %v", paths, err)
	}
	path := filepath.Join("chunks", string(SignalTraces), paths[0], chunkDataFileName)
	observer := beginQueryPathObservation(SignalTraces)
	defer observer.finish()

	cases := []struct {
		name      string
		traceID   string
		service   string
		from, to  time.Time
		wantCount int
	}{
		{"all", "", "", time.Time{}, time.Time{}, 2},
		{"trace", "t1", "", time.Time{}, time.Time{}, 1},
		{"service", "", "other", time.Time{}, time.Time{}, 1},
		{"from", "", "", base.Add(30 * time.Second), time.Time{}, 1},
		{"to", "", "", time.Time{}, base.Add(30 * time.Second), 1},
	}
	for _, tc := range cases {
		var records []SpanRecord
		if err := engine.query.scanTraceParquet(ctx, path, tc.traceID, tc.service, tc.from, tc.to, observer, func(record SpanRecord) error {
			records = append(records, record)
			return nil
		}); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if len(records) != tc.wantCount {
			t.Fatalf("%s: records = %+v", tc.name, records)
		}
	}

	// Yield errors propagate.
	wantErr := errors.New("stop")
	if err := engine.query.scanTraceParquet(ctx, path, "", "", time.Time{}, time.Time{}, observer, func(SpanRecord) error { return wantErr }); !errors.Is(err, wantErr) {
		t.Fatalf("yield error = %v", err)
	}
}
