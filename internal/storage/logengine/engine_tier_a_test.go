package logengine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/radryc/monofs/internal/storage"
)

type scriptedDuck struct {
	logs       []LogRecord
	metrics    []MetricRecord
	traces     []SpanRecord
	logsErr    error
	metricsErr error
	tracesErr  error
	sentBefore int
	pingErr    error
	stats      DuckDBStats
	queueDepth int64
	closed     bool
	closeErr   error
}

func (d *scriptedDuck) StreamLogs(_ context.Context, _ string, _ string, _ time.Time, _ time.Time, _ int, yield func(LogRecord) error) error {
	for i := 0; i < d.sentBefore && i < len(d.logs); i++ {
		if err := yield(d.logs[i]); err != nil {
			return err
		}
	}
	if d.logsErr != nil {
		return d.logsErr
	}
	for _, record := range d.logs {
		if err := yield(record); err != nil {
			return err
		}
	}
	return nil
}

func (d *scriptedDuck) StreamMetrics(_ context.Context, _ MetricQuery, _ time.Time, _ time.Time, yield func(MetricRecord) error) error {
	if d.metricsErr != nil {
		return d.metricsErr
	}
	for _, record := range d.metrics {
		if err := yield(record); err != nil {
			return err
		}
	}
	return nil
}

func (d *scriptedDuck) StreamTraces(_ context.Context, _ string, _ string, _ time.Time, _ time.Time, _ int, yield func(SpanRecord) error) error {
	if d.tracesErr != nil {
		return d.tracesErr
	}
	for _, record := range d.traces {
		if err := yield(record); err != nil {
			return err
		}
	}
	return nil
}

func (d *scriptedDuck) Ping(context.Context) error { return d.pingErr }
func (d *scriptedDuck) QueryDuckDB(context.Context, string, ...any) (*sql.Rows, error) {
	return nil, errors.New("not implemented")
}
func (d *scriptedDuck) Stats() DuckDBStats { return d.stats }
func (d *scriptedDuck) Close() error {
	d.closed = true
	return d.closeErr
}
func (d *scriptedDuck) QueueDepth() int64 { return d.queueDepth }

func TestEngineBasicsTierA(t *testing.T) {
	t.Parallel()

	modes := map[string]QueryMode{
		"":         QueryModeAuto,
		"auto":     QueryModeAuto,
		" NATIVE ": QueryModeNative,
		"DUCKDB":   QueryModeDuckDB,
		"bogus":    QueryModeAuto,
	}
	for raw, want := range modes {
		if got := ParseQueryMode(raw); got != want {
			t.Fatalf("ParseQueryMode(%q) = %q, want %q", raw, got, want)
		}
	}

	engine := New(NewMockS3Store(t.TempDir()), Config{
		LocalCacheDir:      t.TempDir(),
		MaxMetricSeries:    7,
		MaxQueryChunks:     9,
		MaxQueryRecords:    11,
		NativeMaxLimit:     13,
		NativeMaxRange:     time.Minute,
		DuckQueueThreshold: 3,
	})
	if engine.Type() != "logengine" {
		t.Fatalf("Type = %q", engine.Type())
	}
	if err := engine.Initialize(context.Background(), storage.BackendConfig{}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if err := engine.Ingest(context.Background(), "id", nil); err != nil {
		t.Fatalf("Ingest: %v", err)
	}
	if engine.query.maxMetricSeries != 7 || engine.query.maxQueryChunks != 9 || engine.query.maxQueryRecords != 11 {
		t.Fatalf("query config not applied: %+v", engine.query)
	}
	if engine.nativeMaxLimit != 13 || engine.nativeMaxRange != time.Minute || engine.duckQueueThreshold != 3 {
		t.Fatalf("routing config not applied: %+v", engine)
	}
	if err := engine.Close(); err != nil {
		t.Fatalf("Close nil duck: %v", err)
	}
}

func TestEngineEmptyQueryAndQueryJSONTierA(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	engine := New(NewMockS3Store(dir), Config{LocalCacheDir: t.TempDir()})
	ctx := context.Background()
	base := time.Date(2026, 6, 7, 8, 0, 0, 0, time.UTC)
	if err := engine.IngestLogs(ctx, "chunk-empty-query", []LogRecord{
		{Timestamp: base, Service: "svc", RawMessage: "hello"},
	}); err != nil {
		t.Fatal(err)
	}

	records, err := engine.QueryLogs(ctx, "   ", "", time.Time{}, time.Time{}, 0)
	if err != nil {
		t.Fatalf("empty query: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("records = %+v", records)
	}

	raw, err := engine.Query(ctx, `{service="svc"}`)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	var decoded []LogRecord
	if err := json.Unmarshal(raw, &decoded); err != nil || len(decoded) != 1 {
		t.Fatalf("decoded = %+v, %v", decoded, err)
	}

	spans, err := engine.QueryTraces(ctx, "", "", time.Time{}, time.Time{}, 0)
	if err != nil {
		t.Fatalf("empty traces: %v", err)
	}
	if len(spans) != 0 {
		t.Fatalf("spans = %+v", spans)
	}
	metrics, err := engine.QueryMetrics(ctx, MetricQuery{}, time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("empty metrics: %v", err)
	}
	if len(metrics) != 0 {
		t.Fatalf("metrics = %+v", metrics)
	}
}

func TestEngineDuckDBHelpersTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	engine := New(NewMockS3Store(t.TempDir()), Config{LocalCacheDir: t.TempDir()})
	if stats := engine.DuckDBStats(); stats.Enabled {
		t.Fatalf("nil duck stats = %+v", stats)
	}
	if err := engine.CheckDuckDB(ctx); !errors.Is(err, ErrDuckDBUnavailable) {
		t.Fatalf("CheckDuckDB nil = %v", err)
	}
	if _, err := engine.QueryDuckDB(ctx, "select 1"); !errors.Is(err, ErrDuckDBUnavailable) {
		t.Fatalf("QueryDuckDB nil = %v", err)
	}

	duck := &scriptedDuck{stats: DuckDBStats{Enabled: true, Memory: "1GB", Threads: 2}, pingErr: errors.New("ping down"), closeErr: errors.New("close down")}
	engine.duck = duck
	engine.duckFallbacks.Add(4)
	stats := engine.DuckDBStats()
	if !stats.Enabled || stats.Fallbacks != 4 || stats.Memory != "1GB" {
		t.Fatalf("duck stats = %+v", stats)
	}
	if err := engine.CheckDuckDB(ctx); err == nil {
		t.Fatal("expected ping error")
	}
	if err := engine.Close(); err == nil || !duck.closed {
		t.Fatalf("Close = %v closed=%v", err, duck.closed)
	}
}

func TestEngineStreamFallbackPathsTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	engine := New(NewMockS3Store(dir), Config{LocalCacheDir: t.TempDir()})
	base := time.Date(2026, 7, 8, 9, 0, 0, 0, time.UTC)
	if err := engine.IngestLogs(ctx, "chunk-fallback", []LogRecord{
		{Timestamp: base, Service: "svc", RawMessage: "native"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := engine.IngestMetrics(ctx, "chunk-fallback-metrics", []MetricRecord{
		{Timestamp: base, Service: "svc", MetricName: "cpu", Value: 1},
	}); err != nil {
		t.Fatal(err)
	}
	if err := engine.IngestTraces(ctx, "chunk-fallback-traces", []SpanRecord{
		{Timestamp: base, TraceID: "t1", SpanID: "s1", Service: "svc", Name: "op"},
	}); err != nil {
		t.Fatal(err)
	}

	// DuckDB-first success.
	engine.queryMode = QueryModeDuckDB
	duck := &scriptedDuck{
		logs:    []LogRecord{{Timestamp: base, Service: "duck"}},
		metrics: []MetricRecord{{Timestamp: base, MetricName: "ducks"}},
		traces:  []SpanRecord{{Timestamp: base, TraceID: "duck-trace"}},
	}
	engine.duck = duck
	var logs []LogRecord
	if err := engine.StreamLogs(ctx, `{service="svc"}`, "", time.Time{}, time.Time{}, 0, func(record LogRecord) error {
		logs = append(logs, record)
		return nil
	}); err != nil || len(logs) != 1 || logs[0].Service != "duck" {
		t.Fatalf("duck logs = %+v, %v", logs, err)
	}
	var metrics []MetricRecord
	if err := engine.StreamMetrics(ctx, MetricQuery{MetricName: "cpu"}, time.Time{}, time.Time{}, func(record MetricRecord) error {
		metrics = append(metrics, record)
		return nil
	}); err != nil || len(metrics) != 1 || metrics[0].MetricName != "ducks" {
		t.Fatalf("duck metrics = %+v, %v", metrics, err)
	}
	var traces []SpanRecord
	if err := engine.StreamTraces(ctx, "trace", "svc", time.Time{}, time.Time{}, 0, func(record SpanRecord) error {
		traces = append(traces, record)
		return nil
	}); err != nil || len(traces) != 1 || traces[0].TraceID != "duck-trace" {
		t.Fatalf("duck traces = %+v, %v", traces, err)
	}

	// DuckDB error without fallback is returned.
	engine.duckFallback = false
	duck.logsErr = errors.New("duck down")
	if err := engine.StreamLogs(ctx, `{service="svc"}`, "", time.Time{}, time.Time{}, 0, func(LogRecord) error { return nil }); err == nil {
		t.Fatal("expected duck error without fallback")
	}

	// DuckDB error with fallback drops to the native scanner.
	engine.duckFallback = true
	duck.logsErr = nil
	engine.duck = &scriptedDuck{logsErr: errors.New("duck down")}
	logs = nil
	if err := engine.StreamLogs(ctx, `{service="svc"}`, "", time.Time{}, time.Time{}, 0, func(record LogRecord) error {
		logs = append(logs, record)
		return nil
	}); err != nil || len(logs) != 1 || logs[0].Service != "svc" {
		t.Fatalf("native fallback logs = %+v, %v", logs, err)
	}

	// If the DuckDB stream already yielded a record, the error is returned and
	// the query is not retried against the native scanner.
	engine.duck = &scriptedDuck{logs: []LogRecord{{Service: "duck"}}, sentBefore: 1, logsErr: errors.New("mid-stream")}
	if err := engine.StreamLogs(ctx, `{service="svc"}`, "", time.Time{}, time.Time{}, 0, func(LogRecord) error { return nil }); err == nil {
		t.Fatal("expected mid-stream error")
	}
}

func TestEngineNativeToDuckFallbackTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	engine := New(NewMockS3Store(dir), Config{LocalCacheDir: t.TempDir()})
	base := time.Date(2026, 8, 9, 10, 0, 0, 0, time.UTC)
	if err := engine.IngestLogs(ctx, "chunk-native-fallback", []LogRecord{
		{Timestamp: base, Service: "svc", RawMessage: "native"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := engine.IngestMetrics(ctx, "chunk-native-fallback-metrics", []MetricRecord{
		{Timestamp: base, Service: "svc", MetricName: "cpu", Value: 1},
	}); err != nil {
		t.Fatal(err)
	}

	// The native path fails because the chunk budget is exceeded; the engine
	// then serves the query from DuckDB.
	engine.query.maxQueryChunks = 1
	// Two chunk paths force the budget error.
	for i := 0; i < 2; i++ {
		path := filepath.Join(dir, "chunks", "logs", "partition=p", "date=2026-08-09", "hour=10", "chunk-extra-"+string(rune('a'+i)))
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	engine.queryMode = QueryModeAuto
	engine.duck = &scriptedDuck{logs: []LogRecord{{Service: "duck"}}}
	engine.duckFallback = true
	var logs []LogRecord
	if err := engine.StreamLogs(ctx, `{service="svc"}`, "", base.Add(-time.Minute), base.Add(time.Minute), 1, func(record LogRecord) error {
		logs = append(logs, record)
		return nil
	}); err != nil {
		t.Fatalf("native->duck fallback: %v", err)
	}
	if len(logs) != 1 || logs[0].Service != "duck" {
		t.Fatalf("logs = %+v", logs)
	}

	// Record budget exhaustion on the duck path also falls back to native.
	engine.query.maxQueryChunks = 0
	engine.duck = &scriptedDuck{metricsErr: errors.New("duck down")}
	engine.duckFallback = true
	engine.queryMode = QueryModeDuckDB
	var metrics []MetricRecord
	if err := engine.StreamMetrics(ctx, MetricQuery{MetricName: "cpu"}, base.Add(-time.Minute), base.Add(time.Minute), func(record MetricRecord) error {
		metrics = append(metrics, record)
		return nil
	}); err != nil {
		t.Fatalf("metric fallback: %v", err)
	}
	if len(metrics) != 1 {
		t.Fatalf("metrics = %+v", metrics)
	}
}

func TestEngineStatsAndRetentionTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	engine := New(NewMockS3Store(dir), Config{LocalCacheDir: t.TempDir()})
	now := time.Now().UTC()

	if err := engine.IngestLogs(ctx, "chunk-stats-logs", []LogRecord{{Timestamp: now, Service: "svc", RawMessage: "x"}}); err != nil {
		t.Fatal(err)
	}
	if err := engine.IngestMetrics(ctx, "chunk-stats-metrics", []MetricRecord{{Timestamp: now, MetricName: "m", Value: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := engine.IngestTraces(ctx, "chunk-stats-traces", []SpanRecord{{Timestamp: now, TraceID: "t"}}); err != nil {
		t.Fatal(err)
	}

	stats, err := engine.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.LogChunks != 1 || stats.MetricChunks != 1 || stats.TraceChunks != 1 {
		t.Fatalf("stats = %+v", stats)
	}
	// The cached result is served for a short TTL.
	cached, err := engine.Stats(ctx)
	if err != nil || cached != stats {
		t.Fatalf("cached stats = %+v, %v", cached, err)
	}

	// A cancelled context does not memoize a truncated listing.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := engine.Stats(cancelled); err != nil {
		t.Fatalf("cancelled stats: %v", err)
	}

	// DeleteBefore with a zero cutoff is a no-op.
	if deleted, err := engine.DeleteBefore(ctx, SignalLogs, time.Time{}); err != nil || deleted != 0 {
		t.Fatalf("zero cutoff = %d, %v", deleted, err)
	}
	// Retention removes everything older than a tiny max age.
	engine.runRetentionOnce(ctx, time.Nanosecond)
	engine.statsMu.Lock()
	engine.statsCacheAt = time.Time{}
	engine.statsMu.Unlock()
	stats, err = engine.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stats.LogChunks != 0 || stats.MetricChunks != 0 || stats.TraceChunks != 0 {
		t.Fatalf("retention left chunks: %+v", stats)
	}

	// Disabled / cancelled retention loops return immediately without blocking.
	engine.RunRetention(ctx, 0, time.Hour)
	engine.RunRetention(ctx, time.Second, 0)
	cancelCtx, cancelRetention := context.WithCancel(ctx)
	cancelRetention()
	engine.RunRetention(cancelCtx, time.Millisecond, time.Hour)
}

func TestEngineStreamMetricSeriesDiscoveryTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	engine := New(NewMockS3Store(t.TempDir()), Config{LocalCacheDir: t.TempDir()})
	base := time.Now().UTC()
	if err := engine.IngestMetrics(ctx, "chunk-series", []MetricRecord{
		{Timestamp: base, Service: "svc", MetricName: "cpu", Value: 1, Labels: map[string]string{"host": "a"}},
	}); err != nil {
		t.Fatal(err)
	}
	var series []MetricSeriesMeta
	if err := engine.StreamMetricSeries(ctx, MetricQuery{MetricName: "cpu"}, time.Time{}, time.Time{}, func(meta MetricSeriesMeta) error {
		series = append(series, meta)
		return nil
	}); err != nil {
		t.Fatalf("series: %v", err)
	}
	if len(series) != 1 || series[0].MetricName != "cpu" {
		t.Fatalf("series = %+v", series)
	}

	// Discovery sentinel routes metrics through the native engine.
	query := MetricQuery{
		MetricName: "cpu",
		LabelMatchers: []MetricLabelMatcher{{
			Name: metricDiscoveryMatcherName, Type: MetricMatchEqual, Value: metricDiscoveryModeNames,
		}},
	}
	records, err := engine.QueryMetrics(ctx, query, time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("discovery metrics: %v", err)
	}
	if len(records) == 0 {
		t.Fatal("expected discovery results")
	}

	if _, err := engine.DiscoverTraceServices(ctx, time.Time{}, time.Time{}); err != nil {
		t.Fatalf("trace services: %v", err)
	}
	if _, err := engine.DiscoverTraceTags(ctx, time.Time{}, time.Time{}); err != nil {
		t.Fatalf("trace tags: %v", err)
	}
	if _, err := engine.DiscoverTraceTagValues(ctx, time.Time{}, time.Time{}, "service"); err != nil {
		t.Fatalf("trace tag values: %v", err)
	}
}

func TestMockS3StoreEdgesTierA(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := NewMockS3Store(dir)

	if path, ok := store.LocalPath(""); ok {
		t.Fatalf("empty path = %q", path)
	}
	if _, ok := store.LocalPath("../escape"); ok {
		t.Fatal("traversal path accepted")
	}
	if _, ok := store.LocalPath("/etc/passwd"); ok {
		t.Fatal("absolute path accepted")
	}
	if _, err := store.Read(context.Background(), "missing"); !errors.Is(err, ErrGhostChunk) {
		t.Fatalf("missing read = %v", err)
	}
	chunks, err := store.ListChunks(context.Background(), "does/not/exist")
	if err != nil || chunks != nil {
		t.Fatalf("missing list = %v, %v", chunks, err)
	}
	if err := store.Delete(context.Background(), "missing"); err != nil {
		t.Fatalf("delete missing: %v", err)
	}

	// Metric query selectivity drives routing decisions.
	selective := []MetricQuery{
		{MetricName: "m", Service: "svc"},
		{MetricName: "m", LabelMatchers: []MetricLabelMatcher{{Name: "env", Value: "prod"}}},
		{MetricName: "m", LabelMatchers: []MetricLabelMatcher{{Name: "env", Type: MetricMatchRegexp, Value: "api-.*"}}},
	}
	for _, query := range selective {
		if !metricQueryIsSelective(query) {
			t.Fatalf("expected selective: %+v", query)
		}
	}
	notSelective := []MetricQuery{
		{},
		{MetricName: "m"},
		{MetricName: "m", LabelMatchers: []MetricLabelMatcher{{Name: "env"}}},
		{MetricName: "m", LabelMatchers: []MetricLabelMatcher{{Name: "", Value: "x"}}},
		{MetricName: "m", LabelMatchers: []MetricLabelMatcher{{Name: metricDiscoveryMatcherName, Value: "x"}}},
		{MetricName: "m", LabelMatchers: []MetricLabelMatcher{{Name: "env", Type: MetricMatchRegexp, Value: ".*"}}},
	}
	for _, query := range notSelective {
		if metricQueryIsSelective(query) {
			t.Fatalf("expected non-selective: %+v", query)
		}
	}

	// withinNativeRange tolerates zero and inverted ranges.
	if !withinRangeHelper(time.Time{}, time.Time{}, time.Minute) {
		t.Fatal("zero range should be native")
	}
	if !withinRangeHelper(time.Now(), time.Now().Add(-time.Minute), time.Minute) {
		t.Fatal("inverted range is treated as unbounded/native")
	}
}

func withinRangeHelper(from, to time.Time, max time.Duration) bool {
	engine := &LogEngine{}
	return engine.withinNativeRange(from, to, max)
}
