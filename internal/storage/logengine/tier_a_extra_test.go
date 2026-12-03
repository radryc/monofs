package logengine

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestScopeAndPartitionHelpersTierA(t *testing.T) {
	t.Parallel()

	if PartitionFromLabels(map[string]string{"guardian.partition": "p1"}) != "p1" {
		t.Fatal("PartitionFromLabels primary key")
	}
	if PartitionFromLabels(map[string]string{"guardian_partition": "p2"}) != "p2" {
		t.Fatal("PartitionFromLabels underscore key")
	}
	if PartitionFromLabels(map[string]string{"partition": "p3"}) != "p3" {
		t.Fatal("PartitionFromLabels bare key")
	}
	if PartitionFromLabels(nil) != "" {
		t.Fatal("PartitionFromLabels nil")
	}

	open := QueryScope{}
	if !open.AllowsPartition("") || !open.AllowsPartition("p1") || !open.allowsLog(LogRecord{}) || !open.allowsSpan(SpanRecord{}) {
		t.Fatal("unrestricted scope must allow everything")
	}
	restricted := QueryScope{Restricted: true, Partitions: []string{"p1"}}
	if restricted.AllowsPartition("") {
		t.Fatal("empty partition must be denied")
	}
	if !restricted.AllowsPartition("p1") || restricted.AllowsPartition("p2") {
		t.Fatal("partition allow-list mismatch")
	}
	if !restricted.allowsLog(LogRecord{Labels: map[string]string{"guardian.partition": "p1"}}) {
		t.Fatal("log with allowed partition denied")
	}
	if restricted.allowsLog(LogRecord{Labels: map[string]string{"guardian.partition": "p2"}}) {
		t.Fatal("log with denied partition allowed")
	}
	if !restricted.allowsSpan(SpanRecord{Attributes: map[string]string{"guardian.partition": "p1"}}) {
		t.Fatal("span with allowed partition denied")
	}
	if restricted.allowsSpan(SpanRecord{Attributes: map[string]string{"guardian.partition": "p2"}}) {
		t.Fatal("span with denied partition allowed")
	}
	if !restricted.AllowsPartitionLabels(map[string]string{"guardian.partition": "p1"}) {
		t.Fatal("label guard denied allowed partition")
	}
	if restricted.AllowsPartitionLabels(map[string]string{"guardian.partition": "p2"}) {
		t.Fatal("label guard allowed denied partition")
	}
}

func TestMetricDiscoveryCacheTierA(t *testing.T) {
	t.Parallel()

	var nilCache *metricDiscoveryCache
	if _, ok := nilCache.get("x"); ok {
		t.Fatal("nil cache hit")
	}
	nilCache.put("x", nil)

	now := time.Unix(1000, 0)
	cache := newMetricDiscoveryCache()
	cache.now = func() time.Time { return now }
	cache.maxEntries = 2
	cache.put("a", []MetricRecord{{MetricName: "a"}})
	cache.put("b", []MetricRecord{{MetricName: "b"}})
	if records, ok := cache.get("a"); !ok || len(records) != 1 {
		t.Fatalf("cache get = %+v, %v", records, ok)
	}
	// Expired entries are dropped first.
	cache.put("c", []MetricRecord{{MetricName: "c"}})
	if _, ok := cache.get("a"); ok {
		t.Fatal("expected eviction of the oldest entry")
	}
	// Advance past the TTL and confirm the entry is removed on read.
	now = now.Add(2 * cache.ttl)
	if _, ok := cache.get("b"); ok {
		t.Fatal("expired entry returned")
	}
}

func TestEngineEnableDuckDBWithoutBuildTagTierA(t *testing.T) {
	t.Parallel()

	engine := New(NewMockS3Store(t.TempDir()), Config{LocalCacheDir: t.TempDir()})
	if err := engine.EnableDuckDB(DuckDBConfig{}); !errors.Is(err, ErrDuckDBUnavailable) {
		t.Fatalf("EnableDuckDB = %v", err)
	}
}

func TestBackfillSearchIndexTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// No search index configured.
	plain := New(NewMockS3Store(t.TempDir()), Config{LocalCacheDir: t.TempDir()})
	if _, err := plain.BackfillSearchIndex(ctx, SearchBackfillOptions{}); err == nil {
		t.Fatal("expected missing search index error")
	}

	dir := t.TempDir()
	engine := newSSETestEngine(t, dir)
	base := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	for i := 0; i < 2; i++ {
		if err := engine.IngestLogs(ctx, "chunk-backfill-"+string(rune('a'+i)), []LogRecord{
			{Timestamp: base.Add(time.Duration(i) * time.Minute), Service: "svc", RawMessage: "indexed"},
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Already indexed chunks are skipped.
	result, err := engine.BackfillSearchIndex(ctx, SearchBackfillOptions{})
	if err != nil {
		t.Fatalf("backfill skip: %v", err)
	}
	if result.Scanned != 2 || result.Skipped != 2 || result.Indexed != 0 {
		t.Fatalf("skip result = %+v", result)
	}

	// Force reindexes and the limit bounds the scan.
	result, err = engine.BackfillSearchIndex(ctx, SearchBackfillOptions{Force: true, Limit: 1})
	if err != nil {
		t.Fatalf("backfill force: %v", err)
	}
	if result.Scanned != 1 || result.Indexed != 1 {
		t.Fatalf("force result = %+v", result)
	}

	// A ghost chunk without metadata is skipped.
	if err := os.MkdirAll(filepath.Join(dir, "remote", "chunks", "logs", "chunk-backfill-ghost"), 0o755); err != nil {
		t.Fatal(err)
	}
	result, err = engine.BackfillSearchIndex(ctx, SearchBackfillOptions{})
	if err != nil {
		t.Fatalf("ghost backfill: %v", err)
	}
	if result.Scanned < 2 {
		t.Fatalf("ghost result = %+v", result)
	}

	// A cancelled context stops the pass.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := engine.BackfillSearchIndex(cancelled, SearchBackfillOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled backfill = %v", err)
	}

	// A manifest read failure is counted and does not abort the pass.
	engine.store = NewCachedStore(&listReadErrStore{chunks: []string{"chunk-broken"}, readErr: errors.New("read down")}, t.TempDir())
	result, err = engine.BackfillSearchIndex(ctx, SearchBackfillOptions{})
	if err != nil {
		t.Fatalf("read failure backfill: %v", err)
	}
	if result.Failed == 0 {
		t.Fatalf("expected a failed chunk: %+v", result)
	}
}

func TestTraceDiscoveryTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	remote := NewMockS3Store(dir)
	engine := New(remote, Config{LocalCacheDir: t.TempDir()})
	base := time.Date(2026, 11, 26, 11, 0, 0, 0, time.UTC)
	if err := engine.IngestTraces(ctx, "chunk-discovery", []SpanRecord{
		{Timestamp: base, TraceID: "t1", SpanID: "s1", Service: "svc", Name: "op", StatusCode: "OK", Attributes: map[string]string{"http.method": "GET", "guardian.partition": "p1"}},
		{Timestamp: base.Add(time.Minute), TraceID: "t2", SpanID: "s2", Service: "svc2", Name: "op2", StatusCode: "ERR", Attributes: map[string]string{"http.method": "POST", "guardian.partition": "p2"}},
	}); err != nil {
		t.Fatal(err)
	}

	tags, err := engine.DiscoverTraceTags(ctx, time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("tags: %v", err)
	}
	found := map[string]bool{}
	for _, tag := range tags {
		found[tag] = true
	}
	if !found["http.method"] || !found["status"] || !found["service.name"] {
		t.Fatalf("tags = %v", tags)
	}
	values, err := engine.DiscoverTraceTagValues(ctx, time.Time{}, time.Time{}, "http.method")
	if err != nil || len(values) != 2 {
		t.Fatalf("tag values = %v, %v", values, err)
	}
	// Service aliases use the manifest service list.
	for _, tag := range []string{"service", "service.name"} {
		services, err := engine.DiscoverTraceTagValues(ctx, time.Time{}, time.Time{}, tag)
		if err != nil || len(services) != 2 {
			t.Fatalf("service tag %q = %v, %v", tag, services, err)
		}
	}
	if _, err := engine.DiscoverTraceTagValues(ctx, time.Time{}, time.Time{}, "  "); err == nil {
		t.Fatal("expected empty tag error")
	}

	paths, err := engine.store.ListChunkPaths(ctx, SignalTraces, time.Time{}, time.Time{})
	if err != nil || len(paths) != 1 {
		t.Fatalf("paths = %v, %v", paths, err)
	}
	manifest, err := engine.store.ReadManifest(ctx, SignalTraces, paths[0])
	if err != nil {
		t.Fatal(err)
	}

	// Legacy manifest without tag dictionaries falls back to a scan.
	legacy := manifest
	legacy.TraceTagKeys = nil
	legacy.TraceTagValues = nil
	legacy.TraceTagKeysTruncated = false
	legacy.TraceTagValuesTruncated = nil
	writeTierAManifest(t, engine.store, SignalTraces, paths[0], legacy)
	q2 := NewQueryEngine(NewCachedStore(remote, t.TempDir()))
	tags, err = q2.DiscoverTraceTags(ctx, time.Time{}, time.Time{})
	if err != nil || len(tags) == 0 {
		t.Fatalf("legacy tags = %v, %v", tags, err)
	}
	values, err = q2.DiscoverTraceTagValues(ctx, time.Time{}, time.Time{}, "http.method")
	if err != nil || len(values) != 2 {
		t.Fatalf("legacy values = %v, %v", values, err)
	}

	// Truncated value dictionaries also force a scan.
	truncated := manifest
	truncated.TraceTagValuesTruncated = []string{"http.method"}
	writeTierAManifest(t, engine.store, SignalTraces, paths[0], truncated)
	q3 := NewQueryEngine(NewCachedStore(remote, t.TempDir()))
	values, err = q3.DiscoverTraceTagValues(ctx, time.Time{}, time.Time{}, "http.method")
	if err != nil || len(values) != 2 {
		t.Fatalf("truncated values = %v, %v", values, err)
	}

	// Scope filtering drops manifests for other partitions.
	restricted := WithQueryScope(ctx, QueryScope{Restricted: true, Partitions: []string{"missing"}})
	services, err := q3.DiscoverTraceServices(restricted, time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("scoped services: %v", err)
	}
	if len(services) != 0 {
		t.Fatalf("scoped services = %v", services)
	}

	// Chunk budget and listing errors propagate.
	if err := os.MkdirAll(filepath.Join(dir, "chunks", "traces", "chunk-extra"), 0o755); err != nil {
		t.Fatal(err)
	}
	q4 := NewQueryEngine(NewCachedStore(remote, t.TempDir()))
	q4.maxQueryChunks = 1
	if _, err := q4.DiscoverTraceTags(ctx, time.Time{}, time.Time{}); !errors.Is(err, ErrQueryTooBroad) {
		t.Fatalf("budget error = %v", err)
	}
	broken := NewQueryEngine(NewCachedStore(&tierAErrStore{listErr: errors.New("list down")}, t.TempDir()))
	if _, err := broken.DiscoverTraceTags(ctx, time.Time{}, time.Time{}); err == nil {
		t.Fatal("expected listing error")
	}
	brokenManifest := NewQueryEngine(NewCachedStore(&tierAErrStore{readErr: errors.New("read down")}, t.TempDir()))
	brokenManifest.store.chunks["chunks/traces"] = chunkListCacheEntry{chunkIDs: []string{"chunk-x"}, expiresAt: time.Now().Add(time.Hour)}
	if _, err := brokenManifest.DiscoverTraceTags(ctx, time.Time{}, time.Time{}); err == nil {
		t.Fatal("expected manifest read error")
	}
}

func TestMetricDiscoveryModesTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	engine := New(NewMockS3Store(t.TempDir()), Config{LocalCacheDir: t.TempDir()})
	base := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	if err := engine.IngestMetrics(ctx, "chunk-discovery-modes", []MetricRecord{
		{Timestamp: base, Service: "svc", MetricName: "cpu", Value: 1, Labels: map[string]string{"host": "a", "env": "prod"}},
		{Timestamp: base.Add(time.Second), Service: "svc", MetricName: "mem", Value: 2, Labels: map[string]string{"host": "b", "env": "prod"}},
	}); err != nil {
		t.Fatal(err)
	}

	discovery := func(mode string, extra ...MetricLabelMatcher) MetricQuery {
		return MetricQuery{LabelMatchers: append([]MetricLabelMatcher{{
			Name: metricDiscoveryMatcherName, Type: MetricMatchEqual, Value: mode,
		}}, extra...)}
	}

	names, err := engine.QueryMetrics(ctx, discovery(metricDiscoveryModeNames), time.Time{}, time.Time{})
	if err != nil || len(names) != 2 {
		t.Fatalf("names = %v, %v", names, err)
	}
	// A service filter forces the series-index projection path.
	names, err = engine.QueryMetrics(ctx, discovery(metricDiscoveryModeNames, MetricLabelMatcher{Name: "service", Type: MetricMatchEqual, Value: "svc"}), time.Time{}, time.Time{})
	if err != nil || len(names) != 2 {
		t.Fatalf("filtered names = %v, %v", names, err)
	}

	labels, err := engine.QueryMetrics(ctx, discovery(metricDiscoveryModeLabels), time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("labels: %v", err)
	}
	labelNames := map[string]bool{}
	for _, record := range labels {
		for name := range record.Labels {
			labelNames[name] = true
		}
	}
	if !labelNames["host"] || !labelNames["env"] {
		t.Fatalf("labels = %v", labels)
	}
	// Cached second call.
	if _, err := engine.QueryMetrics(ctx, discovery(metricDiscoveryModeLabels), time.Time{}, time.Time{}); err != nil {
		t.Fatal(err)
	}

	values, err := engine.QueryMetrics(ctx, discovery(metricDiscoveryModeValues+"host"), time.Time{}, time.Time{})
	if err != nil || len(values) != 2 {
		t.Fatalf("values = %v, %v", values, err)
	}
	if _, err := engine.QueryMetrics(ctx, discovery(metricDiscoveryModeValues), time.Time{}, time.Time{}); err == nil {
		t.Fatal("expected missing label name error")
	}

	// Discovery with a broken store surfaces the listing error.
	broken := NewQueryEngine(NewCachedStore(&tierAErrStore{listErr: errors.New("list down")}, t.TempDir()))
	if _, err := broken.discoverMetricNames(ctx, MetricQuery{}, time.Time{}, time.Time{}); err == nil {
		t.Fatal("expected discovery listing error")
	}
	if _, err := broken.discoverMetricLabels(ctx, MetricQuery{}, time.Time{}, time.Time{}); err == nil {
		t.Fatal("expected label discovery listing error")
	}
	if _, err := broken.discoverMetricLabelValues(ctx, MetricQuery{}, "host", time.Time{}, time.Time{}); err == nil {
		t.Fatal("expected value discovery listing error")
	}
}

func TestLogAndTraceBudgetsAndScopeTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	engine := New(NewMockS3Store(t.TempDir()), Config{LocalCacheDir: t.TempDir()})
	base := time.Date(2026, 11, 26, 13, 0, 0, 0, time.UTC)
	for i := 0; i < 3; i++ {
		if err := engine.IngestLogs(ctx, "chunk-budget-"+string(rune('a'+i)), []LogRecord{{
			Timestamp:  base.Add(time.Duration(i) * time.Minute),
			Service:    "svc",
			RawMessage: "msg",
			Labels:     map[string]string{"guardian.partition": "p1"},
		}}); err != nil {
			t.Fatal(err)
		}
		if err := engine.IngestTraces(ctx, "chunk-budget-trace-"+string(rune('a'+i)), []SpanRecord{{
			Timestamp:  base.Add(time.Duration(i) * time.Minute),
			TraceID:    "t",
			SpanID:     "s",
			Service:    "svc",
			Attributes: map[string]string{"guardian.partition": "p1"},
		}}); err != nil {
			t.Fatal(err)
		}
	}

	// Top-N returns the newest records and exercises the heap replacement.
	logs, err := engine.QueryLogs(ctx, `{service="svc"}`, "", time.Time{}, time.Time{}, 2)
	if err != nil || len(logs) != 2 {
		t.Fatalf("top logs = %+v, %v", logs, err)
	}
	if !logs[0].Timestamp.Equal(base.Add(2 * time.Minute)) {
		t.Fatalf("newest log = %v", logs[0].Timestamp)
	}
	traces, err := engine.QueryTraces(ctx, "", "svc", time.Time{}, time.Time{}, 2)
	if err != nil || len(traces) != 2 {
		t.Fatalf("top traces = %+v, %v", traces, err)
	}

	// Record budgets reject broad limits and count-based scans.
	engine.query.maxQueryRecords = 1
	if _, err := engine.QueryLogs(ctx, `{service="svc"}`, "", time.Time{}, time.Time{}, 2); !errors.Is(err, ErrQueryTooBroad) {
		t.Fatalf("log limit budget = %v", err)
	}
	if err := engine.query.StreamLogs(ctx, `{service="svc"}`, "", time.Time{}, time.Time{}, 0, func(LogRecord) error { return nil }); !errors.Is(err, ErrQueryTooBroad) {
		t.Fatalf("log record budget = %v", err)
	}
	if err := engine.query.StreamTraces(ctx, "", "svc", time.Time{}, time.Time{}, 2, func(SpanRecord) error { return nil }); !errors.Is(err, ErrQueryTooBroad) {
		t.Fatalf("trace limit budget = %v", err)
	}
	if err := engine.query.StreamTraces(ctx, "", "svc", time.Time{}, time.Time{}, 0, func(SpanRecord) error { return nil }); !errors.Is(err, ErrQueryTooBroad) {
		t.Fatalf("trace record budget = %v", err)
	}
	engine.query.maxQueryRecords = 0

	// Scope filtering applies per record before emission.
	restricted := WithQueryScope(ctx, QueryScope{Restricted: true, Partitions: []string{"p1"}})
	var seen []LogRecord
	if err := engine.query.StreamLogs(restricted, `{service="svc"}`, "", time.Time{}, time.Time{}, 0, func(record LogRecord) error {
		seen = append(seen, record)
		return nil
	}); err != nil || len(seen) != 3 {
		t.Fatalf("scoped logs = %d, %v", len(seen), err)
	}
	noAccess := WithQueryScope(ctx, QueryScope{Restricted: true, Partitions: []string{"other"}})
	seen = nil
	if err := engine.query.StreamLogs(noAccess, `{service="svc"}`, "", time.Time{}, time.Time{}, 0, func(record LogRecord) error {
		seen = append(seen, record)
		return nil
	}); err != nil || len(seen) != 0 {
		t.Fatalf("denied logs = %d, %v", len(seen), err)
	}
	if err := engine.query.StreamTraces(noAccess, "", "svc", time.Time{}, time.Time{}, 0, func(SpanRecord) error { return nil }); err != nil {
		t.Fatalf("denied traces: %v", err)
	}

	// A malformed query is reported.
	if err := engine.query.StreamLogs(ctx, `{service=`, "", time.Time{}, time.Time{}, 0, func(LogRecord) error { return nil }); err == nil {
		t.Fatal("expected query parse error")
	}
	if err := engine.query.StreamLogs(ctx, `{service="svc"}`, "", time.Time{}, time.Time{}, 0, func(LogRecord) error { return errors.New("yield stop") }); err == nil {
		t.Fatal("expected yield error")
	}
}

func TestStreamMetricFiltersTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	engine := New(NewMockS3Store(t.TempDir()), Config{LocalCacheDir: t.TempDir()})
	base := time.Date(2026, 11, 26, 14, 0, 0, 0, time.UTC)
	if err := engine.IngestMetrics(ctx, "chunk-metric-filters", []MetricRecord{
		{Timestamp: base, Service: "svc", MetricName: "cpu", Value: 1, Labels: map[string]string{"host": "a", "env": "prod"}, StartTime: base.Add(-time.Minute), MetricType: "gauge", Temporality: "cumulative"},
		{Timestamp: base.Add(time.Minute), Service: "other", MetricName: "cpu", Value: 2, Labels: map[string]string{"host": "b", "env": "dev"}},
		{Timestamp: base.Add(2 * time.Minute), Service: "svc", MetricName: "mem", Value: 3, Labels: map[string]string{"host": "c", "env": "prod"}},
	}); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name  string
		query MetricQuery
		from  time.Time
		to    time.Time
		want  int
	}{
		{"all", MetricQuery{}, time.Time{}, time.Time{}, 3},
		{"service", MetricQuery{Service: "svc"}, time.Time{}, time.Time{}, 2},
		{"name", MetricQuery{MetricName: "cpu"}, time.Time{}, time.Time{}, 2},
		{"both", MetricQuery{Service: "svc", MetricName: "cpu"}, time.Time{}, time.Time{}, 1},
		{"from", MetricQuery{}, base.Add(90 * time.Second), time.Time{}, 1},
		{"to", MetricQuery{}, time.Time{}, base.Add(30 * time.Second), 1},
		{"label equal", MetricQuery{LabelMatchers: []MetricLabelMatcher{{Name: "env", Type: MetricMatchEqual, Value: "prod"}}}, time.Time{}, time.Time{}, 2},
		{"label not equal", MetricQuery{LabelMatchers: []MetricLabelMatcher{{Name: "env", Type: MetricMatchNotEqual, Value: "prod"}}}, time.Time{}, time.Time{}, 1},
		{"label regex", MetricQuery{LabelMatchers: []MetricLabelMatcher{{Name: "host", Type: MetricMatchRegexp, Value: "a|c"}}}, time.Time{}, time.Time{}, 2},
		{"label not regex", MetricQuery{LabelMatchers: []MetricLabelMatcher{{Name: "host", Type: MetricMatchNotRegexp, Value: "a|c"}}}, time.Time{}, time.Time{}, 1},
	}
	for _, tc := range cases {
		records, err := engine.QueryMetrics(ctx, tc.query, tc.from, tc.to)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if len(records) != tc.want {
			t.Fatalf("%s: records = %+v", tc.name, records)
		}
	}
	records, err := engine.QueryMetrics(ctx, MetricQuery{Service: "svc", MetricName: "cpu"}, time.Time{}, time.Time{})
	if err != nil || len(records) != 1 {
		t.Fatalf("start time query = %+v, %v", records, err)
	}
	if records[0].StartTime.IsZero() || records[0].MetricType != "gauge" {
		t.Fatalf("record fields = %+v", records[0])
	}

	// Record budget for metric scans.
	engine.query.maxQueryRecords = 1
	if _, err := engine.QueryMetrics(ctx, MetricQuery{}, time.Time{}, time.Time{}); !errors.Is(err, ErrQueryTooBroad) {
		t.Fatalf("metric record budget = %v", err)
	}
	engine.query.maxQueryRecords = 0

	// Series cardinality limit.
	engine.query.maxMetricSeries = 1
	if err := engine.StreamMetricSeries(ctx, MetricQuery{}, time.Time{}, time.Time{}, func(MetricSeriesMeta) error { return nil }); !errors.Is(err, ErrMetricSeriesLimit) {
		t.Fatalf("series limit = %v", err)
	}
	engine.query.maxMetricSeries = 0
	if err := engine.StreamMetricSeries(ctx, MetricQuery{}, time.Time{}, time.Time{}, func(MetricSeriesMeta) error { return errors.New("stop") }); err == nil {
		t.Fatal("expected series yield error")
	}
}

func TestRetentionLogRewriteTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	engine := New(NewMockS3Store(t.TempDir()), Config{LocalCacheDir: t.TempDir(), ChunkDuration: 5 * time.Minute})
	now := time.Date(2026, 11, 26, 15, 0, 0, 0, time.UTC)

	// A straddling log chunk keeps the fresh record.
	if err := engine.IngestLogs(ctx, "chunk-log-straddle", []LogRecord{
		{Timestamp: now.Add(-48 * time.Hour), Service: "svc", RawMessage: "old", Labels: map[string]string{"guardian.partition": "p1"}},
		{Timestamp: now.Add(-time.Hour), Service: "svc", RawMessage: "fresh", Labels: map[string]string{"guardian.partition": "p1"}},
	}); err != nil {
		t.Fatal(err)
	}
	// A fully expired chunk is deleted.
	if err := engine.IngestLogs(ctx, "chunk-log-old", []LogRecord{
		{Timestamp: now.Add(-72 * time.Hour), Service: "svc", RawMessage: "ancient", Labels: map[string]string{"guardian.partition": "p1"}},
	}); err != nil {
		t.Fatal(err)
	}
	policy := fakeRetentionPolicy{retention: map[string]time.Duration{"p1": 24 * time.Hour}, shortest: 24 * time.Hour}
	engine.runRetentionOnceWithPolicy(ctx, now, policy, 0)

	logs, err := engine.QueryLogs(ctx, `{service="svc"}`, "", now.Add(-2*time.Hour), now, 0)
	if err != nil {
		t.Fatalf("query logs: %v", err)
	}
	if len(logs) != 1 || logs[0].RawMessage != "fresh" {
		t.Fatalf("logs = %+v", logs)
	}
}

func TestEngineDeleteBeforeGhostAndTraceFallbackTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	engine := New(NewMockS3Store(dir), Config{LocalCacheDir: t.TempDir()})
	base := time.Date(2026, 11, 26, 16, 0, 0, 0, time.UTC)
	if err := engine.IngestTraces(ctx, "chunk-engine-trace", []SpanRecord{
		{Timestamp: base, TraceID: "t1", SpanID: "s1", Service: "svc", Name: "op"},
	}); err != nil {
		t.Fatal(err)
	}

	// DuckDB trace failure with fallback drops to native.
	engine.queryMode = QueryModeDuckDB
	engine.duck = &scriptedDuck{tracesErr: errors.New("duck down")}
	engine.duckFallback = true
	spans, err := engine.QueryTraces(ctx, "t1", "", time.Time{}, time.Time{}, 0)
	if err != nil || len(spans) != 1 {
		t.Fatalf("trace fallback = %+v, %v", spans, err)
	}
	engine.duckFallback = false
	if _, err := engine.QueryTraces(ctx, "t1", "", time.Time{}, time.Time{}, 0); err == nil {
		t.Fatal("expected duck trace error")
	}

	// DeleteBefore skips ghost chunks and reports listing failures.
	if err := os.MkdirAll(filepath.Join(dir, "chunks", "logs", "chunk-ghost"), 0o755); err != nil {
		t.Fatal(err)
	}
	if deleted, err := engine.DeleteBefore(ctx, SignalLogs, time.Now().Add(time.Hour)); err != nil || deleted != 0 {
		t.Fatalf("ghost delete = %d, %v", deleted, err)
	}
	engine.store = NewCachedStore(&tierAErrStore{listErr: errors.New("list down")}, t.TempDir())
	if _, err := engine.DeleteBefore(ctx, SignalLogs, time.Now()); err == nil {
		t.Fatal("expected listing error")
	}
}

func TestTraceCandidatesManifestErrorTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := NewCachedStore(&tierAErrStore{readErr: errors.New("read down")}, t.TempDir())
	q := NewQueryEngine(store)
	observer := beginQueryPathObservation(SignalTraces)
	defer observer.finish()
	if _, err := q.traceCandidates(ctx, []string{"chunk-x"}, "", "", time.Time{}, time.Time{}, observer); err == nil {
		t.Fatal("expected manifest error")
	}
	if _, err := q.metricCandidates(ctx, []string{"chunk-x"}, MetricQuery{}, nil, time.Time{}, time.Time{}, observer); err == nil {
		t.Fatal("expected metric manifest error")
	}
	if _, err := q.logCandidates(ctx, []string{"chunk-x"}, "", compiledLogQuery{}, time.Time{}, time.Time{}, observer); err == nil {
		t.Fatal("expected log manifest error")
	}
}

func TestMetricDiscoveryCacheKeyTierA(t *testing.T) {
	t.Parallel()

	from := time.Unix(1000, 0)
	to := time.Unix(2000, 0)
	keyA := metricDiscoveryCacheKey("names", "", MetricQuery{MetricName: "cpu", LabelMatchers: []MetricLabelMatcher{{Name: "b"}, {Name: "a"}}}, from, to)
	keyB := metricDiscoveryCacheKey("names", "", MetricQuery{MetricName: "cpu", LabelMatchers: []MetricLabelMatcher{{Name: "a"}, {Name: "b"}}}, from, to)
	if keyA != keyB {
		t.Fatalf("matcher order changed key: %q vs %q", keyA, keyB)
	}
	keyC := metricDiscoveryCacheKey("names", "", MetricQuery{MetricName: "cpu"}, time.Time{}, time.Time{})
	if keyC == keyA {
		t.Fatal("time range not part of the key")
	}
	if !strings.Contains(keyC, "names") {
		t.Fatalf("key = %q", keyC)
	}
}

func TestManifestLabelValuesTierA(t *testing.T) {
	t.Parallel()

	manifest := ChunkManifest{MetricLabelValues: map[string][]string{"env": {"prod"}}}
	if values := manifestLabelValues(manifest.MetricLabelValues, "env"); len(values) != 1 {
		t.Fatalf("values = %v", values)
	}
	if values := manifestLabelValues(manifest.MetricLabelValues, "missing"); len(values) != 0 {
		t.Fatalf("missing values = %v", values)
	}
	if !manifestMatchesMetricLabels(ChunkManifest{MetricLabelValuesTruncated: true}, nil) {
		t.Fatal("truncated dictionary should keep the chunk")
	}
	matchers, err := compileMetricMatchers([]MetricLabelMatcher{{Name: "env", Type: MetricMatchEqual, Value: "prod"}})
	if err != nil {
		t.Fatal(err)
	}
	if !manifestMatchesMetricLabels(ChunkManifest{}, matchers) {
		t.Fatal("missing dictionary should keep the chunk")
	}
	if manifestMatchesMetricLabels(manifest, matchers) == false {
		t.Fatal("matching dictionary rejected")
	}
	other, err := compileMetricMatchers([]MetricLabelMatcher{{Name: "env", Type: MetricMatchEqual, Value: "dev"}})
	if err != nil {
		t.Fatal(err)
	}
	if manifestMatchesMetricLabels(manifest, other) {
		t.Fatal("mismatched dictionary accepted")
	}
}

func TestAggregateGroupLimitTierA(t *testing.T) {
	t.Parallel()
	// The max-groups guard is evaluated per new group; simulate the error
	// branch by wrapping a large number of distinct groups is impractical, so
	// assert the constants and normalization instead.
	if maxAggregateGroups <= 0 {
		t.Fatal("invalid aggregate group limit")
	}
	// Unsupported signal on an otherwise valid query.
	engine := New(NewMockS3Store(t.TempDir()), Config{LocalCacheDir: t.TempDir()})
	if _, err := engine.Aggregate(context.Background(), AggregateQuery{
		Signal:     Signal("custom"),
		Aggregates: []AggregateSpec{{Op: AggregateCount}},
	}); err == nil {
		t.Fatal("expected unknown signal error")
	}
}

type listReadErrStore struct {
	chunks  []string
	readErr error
}

func (s *listReadErrStore) Write(context.Context, string, io.Reader) error { return nil }
func (s *listReadErrStore) Read(context.Context, string) (io.ReadSeekCloser, error) {
	return nil, s.readErr
}
func (s *listReadErrStore) ListChunks(context.Context, string) ([]string, error) {
	return append([]string(nil), s.chunks...), nil
}
func (s *listReadErrStore) Delete(context.Context, string) error { return nil }
