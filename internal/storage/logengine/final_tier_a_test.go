package logengine

import (
	"container/heap"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/radryc/monofs/internal/storage/logquery"
)

func TestIngesterValidationAndTruncationTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	engine := New(NewMockS3Store(t.TempDir()), Config{LocalCacheDir: t.TempDir()})
	ingester := engine.ingester

	if _, err := ingester.FlushChunkWithOptions(ctx, SignalLogs, "", nil, nil, nil, ChunkWriteOptions{}); err == nil {
		t.Fatal("expected invalid chunk id error")
	}
	if _, err := ingester.FlushChunkWithOptions(ctx, Signal("bogus"), "chunk-1", nil, nil, nil, ChunkWriteOptions{}); err == nil {
		t.Fatal("expected unknown signal error")
	}
	if _, err := ingester.FlushChunkWithOptions(ctx, SignalLogs, "chunk-empty-logs", nil, nil, nil, ChunkWriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := ingester.FlushChunkWithOptions(ctx, SignalMetrics, "chunk-empty-metrics", nil, nil, nil, ChunkWriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := ingester.FlushChunkWithOptions(ctx, SignalTraces, "chunk-empty-traces", nil, nil, nil, ChunkWriteOptions{}); err != nil {
		t.Fatal(err)
	}

	// Level dictionaries are omitted once cardinality exceeds the cap.
	levels := make([]LogRecord, 0, maxManifestLabelValues+1)
	for i := 0; i <= maxManifestLabelValues; i++ {
		levels = append(levels, LogRecord{Timestamp: time.Unix(int64(i), 0), Level: "level-" + strings.Repeat("x", i)})
	}
	if got := collectLogLevels(levels); got != nil {
		t.Fatalf("expected nil levels for high cardinality, got %d", len(got))
	}

	// Label dictionaries cap both the key count and the per-key value count.
	labels := map[string]string{}
	for i := 0; i < maxManifestLabelKeys+2; i++ {
		labels["key-"+strings.Repeat("k", i)] = "v"
	}
	if got := collectLogLabelValues([]LogRecord{{Labels: labels}}); len(got) > maxManifestLabelKeys {
		t.Fatalf("label keys = %d", len(got))
	}
	var valueLogs []LogRecord
	for i := 0; i < maxManifestLabelValues+2; i++ {
		valueLogs = append(valueLogs, LogRecord{Labels: map[string]string{"k": "value-" + strings.Repeat("v", i)}})
	}
	if got := collectLogLabelValues(valueLogs); got != nil {
		t.Fatalf("expected truncated label dictionary to be omitted, got %+v", got)
	}
	if got := collectLogLabelValues([]LogRecord{{Labels: map[string]string{"": "x", "k": ""}}}); got != nil {
		t.Fatalf("empty label dictionary = %+v", got)
	}

	// Metric label dictionaries truncate when the total value budget is hit.
	var metricRecords []MetricRecord
	for i := 0; i < maxMetricManifestLabelValues+5; i++ {
		metricRecords = append(metricRecords, MetricRecord{Labels: map[string]string{"key": strings.Repeat("v", i+1)}})
	}
	_, truncated := collectMetricLabelValues(metricRecords)
	if !truncated {
		t.Fatal("expected metric label dictionary truncation")
	}

	// Trace discovery caps keys and per-key values.
	spanAttrs := map[string]string{}
	for i := 0; i < maxTraceDiscoveryTagKeys+2; i++ {
		spanAttrs["key-"+strings.Repeat("k", i)] = "v"
	}
	discovery := collectTraceDiscovery([]SpanRecord{{Attributes: spanAttrs}})
	if !discovery.KeysTruncated {
		t.Fatalf("expected key truncation, keys=%d", len(discovery.Keys))
	}
	var manyValueSpans []SpanRecord
	for i := 0; i < maxTraceDiscoveryTagValues+2; i++ {
		manyValueSpans = append(manyValueSpans, SpanRecord{Attributes: map[string]string{"k": "value-" + strings.Repeat("v", i)}})
	}
	discovery = collectTraceDiscovery(manyValueSpans)
	if len(discovery.ValuesTruncated) == 0 {
		t.Fatal("expected value truncation")
	}
	// Internal tracing keys are skipped and empty status is ignored.
	discovery = collectTraceDiscovery([]SpanRecord{{
		TraceID: "t",
		Attributes: map[string]string{
			"trace_id": "t", "span_id": "s", "parent_span_id": "p", "tag": "value",
		},
	}})
	if _, ok := discovery.Values["trace_id"]; ok {
		t.Fatal("trace_id should not be a tag")
	}
	if len(discovery.Values["tag"]) != 1 {
		t.Fatalf("tag values = %+v", discovery.Values)
	}

	// Series collection skips incomplete records.
	if series := collectMetricSeries([]MetricRecord{{MetricName: "", Timestamp: time.Unix(1, 0)}, {MetricName: "m"}}); series != nil {
		t.Fatalf("incomplete series = %+v", series)
	}
}

func TestQueryHeapPopsTierA(t *testing.T) {
	t.Parallel()

	logs := &logRecordMinHeap{
		{Timestamp: time.Unix(2, 0)},
		{Timestamp: time.Unix(1, 0)},
	}
	heap.Init(logs)
	if popped := heap.Pop(logs).(LogRecord); !popped.Timestamp.Equal(time.Unix(1, 0)) {
		t.Fatalf("log pop = %v", popped)
	}
	spans := &spanRecordMinHeap{
		{Timestamp: time.Unix(2, 0)},
		{Timestamp: time.Unix(1, 0)},
	}
	heap.Init(spans)
	if popped := heap.Pop(spans).(SpanRecord); !popped.Timestamp.Equal(time.Unix(1, 0)) {
		t.Fatalf("span pop = %v", popped)
	}
}

func TestLogRecordFieldAndMatchersTierA(t *testing.T) {
	t.Parallel()

	record := LogRecord{
		Service:    "svc",
		Level:      "info",
		TraceID:    "trace",
		SpanID:     "span",
		RawMessage: "body",
		Labels:     map[string]string{"env": "prod"},
	}
	cases := map[string]string{
		"service": "svc", "service_name": "svc", "level": "info", "severity_text": "info",
		"trace_id": "trace", "span_id": "span", "body": "body", "raw_message": "body", "env": "prod",
	}
	for name, want := range cases {
		if got, ok := logRecordField(record, name); !ok || got != want {
			t.Fatalf("logRecordField(%q) = %q, %v", name, got, ok)
		}
	}
	empty := LogRecord{}
	if _, ok := logRecordField(empty, "trace_id"); ok {
		t.Fatal("empty trace id reported present")
	}
	if _, ok := logRecordField(empty, "span_id"); ok {
		t.Fatal("empty span id reported present")
	}

	compiled, err := compileLogQuery(logquery.Query{Matchers: []logquery.Matcher{
		{Name: "env", Op: "=", Value: "prod"},
		{Name: "env", Op: "!=", Value: "dev"},
		{Name: "env", Op: "=~", Value: "pro.*"},
		{Name: "env", Op: "!~", Value: "dev.*"},
		{Name: "env", Op: "??", Value: "x"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	expect := []bool{true, true, true, true, false}
	for i, matcher := range compiled.matchers {
		if got := matchesLogMatcher("prod", true, matcher); got != expect[i] {
			t.Fatalf("matcher %d (%s) = %v", i, matcher.matcher.Op, got)
		}
	}
	// Missing labels evaluate against the empty string.
	if matchesLogMatcher("", false, compiled.matchers[0]) {
		t.Fatal("missing label must not equal a non-empty value")
	}
	emptyMatcher := compiledLogMatcher{matcher: logquery.Matcher{Name: "env", Op: "=", Value: ""}}
	if !matchesLogMatcher("", false, emptyMatcher) {
		t.Fatal("missing label should equal the empty value")
	}
	// A nil regex for a regex matcher keeps negative filters and drops
	// positive ones.
	nilRegex := compiledLogMatcher{matcher: logquery.Matcher{Name: "env", Op: "=~"}}
	if matchesLogMatcher("prod", true, nilRegex) {
		t.Fatal("nil positive regex matched")
	}
	nilRegex.matcher.Op = "!~"
	if !matchesLogMatcher("prod", true, nilRegex) {
		t.Fatal("nil negative regex should match")
	}

	filters, err := compileLogQuery(logquery.Query{LineFilters: []logquery.LineFilter{
		{Op: "|=", Value: "needle"},
		{Op: "!=", Value: "other"},
		{Op: "|~", Value: "need.*"},
		{Op: "!~", Value: "no.*"},
		{Op: "??", Value: "x"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	filterExpect := []bool{true, true, true, true, false}
	for i, filter := range filters.lineFilters {
		if got := matchesLineFilter("needle", filter); got != filterExpect[i] {
			t.Fatalf("line filter %d (%s) = %v", i, filter.filter.Op, got)
		}
	}
}

func TestParseSearchIndexConfigErrorsTierA(t *testing.T) {
	t.Parallel()

	if _, err := ParseSearchIndexConfig("bogus", "", "", 0); err == nil {
		t.Fatal("expected unsupported mode error")
	}
	if _, err := ParseSearchIndexConfig("sse", "key", "", 1); err == nil {
		t.Fatal("expected ngram size error")
	}
	if _, err := ParseSearchIndexConfig("sse", "key", "", 17); err == nil {
		t.Fatal("expected ngram upper bound error")
	}
	if _, err := ParseSearchIndexConfig("sse", "  ", "", 0); err == nil {
		t.Fatal("expected missing key error")
	}
	if _, err := ParseSearchIndexConfig("sse", "not-base64!!", "", 0); err == nil {
		t.Fatal("expected base64 error")
	}
	if _, err := ParseSearchIndexConfig("sse", "c2hvcnQ=", "", 0); err == nil {
		t.Fatal("expected key length error")
	}
}

func TestStorageParseAndInvalidateEdgesTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Malformed time-prefixed IDs.
	for _, id := range []string{"ts_", "ts_abc_123", "ts_1", "chunk-", "chunk--1", "chunk-1-", "compact-1", "chunk-3-2"} {
		if _, _, ok := ParseChunkTimeRangeFromID(id); ok {
			t.Fatalf("ParseChunkTimeRangeFromID(%q) accepted", id)
		}
	}
	// Overlap filtering handles both bounds.
	now := time.Now()
	minT, maxT := now.Add(-time.Minute), now
	id := FormatTimePrefixedChunkID(minT, maxT, "chunk-x")
	if !chunkPathOverlaps(id, now, now.Add(time.Minute)) {
		t.Fatal("expected overlap with the future window")
	}
	if chunkPathOverlaps(id, now.Add(time.Hour), time.Time{}) {
		t.Fatal("expected pruning before the window")
	}
	if chunkPathOverlaps(id, time.Time{}, now.Add(-time.Hour)) {
		t.Fatal("expected pruning after the window")
	}
	if !chunkPathOverlaps("legacy-chunk", now, now) {
		t.Fatal("legacy ids must be kept")
	}

	// invalidatePath ignores paths outside chunks/ and removes metadata cache
	// entries for manifest writes.
	store := NewCachedStore(&stubObjectStore{}, t.TempDir())
	store.chunks["chunks/logs"] = chunkListCacheEntry{expiresAt: now.Add(time.Hour)}
	store.manifests["chunks/logs/chunk-1/metadata.json"] = manifestCacheEntry{expiresAt: now.Add(time.Hour)}
	store.invalidatePath("")
	store.invalidatePath("other/path")
	store.invalidatePath("chunks")
	store.invalidatePath("chunks/logs/chunk-1/metadata.json")
	if _, ok := store.manifests["chunks/logs/chunk-1/metadata.json"]; ok {
		t.Fatal("metadata cache not invalidated")
	}
	if _, ok := store.chunks["chunks/logs"]; ok {
		t.Fatal("chunk listing cache not invalidated")
	}

	// pruneExpiredLocked sweeps expired series entries too.
	store.nextSweep = now.Add(-time.Minute)
	store.series["chunks/metrics/chunk-1/series.index.json"] = seriesIndexCacheEntry{expiresAt: now.Add(-time.Minute)}
	store.pruneExpiredLocked(now)
	if _, ok := store.series["chunks/metrics/chunk-1/series.index.json"]; ok {
		t.Fatal("expired series entry not pruned")
	}

	// Write errors are passed through.
	failing := NewCachedStore(&flakyStore{inner: NewMockS3Store(t.TempDir()), writeErrAt: 0}, t.TempDir())
	if err := failing.Write(ctx, "chunks/logs/x", strings.NewReader("x")); err == nil {
		t.Fatal("expected write error")
	}

	// Executable/unknown file types in a tar are skipped without error.
	archive := buildTarGz(t, []tarEntry{{name: "link", typeflag: 0}})
	if err := extractTarGz(strings.NewReader(string(archive)), t.TempDir()); err != nil {
		t.Fatalf("extract empty entry: %v", err)
	}
}

func TestObserverGuardsTierA(t *testing.T) {
	t.Parallel()

	observer := beginQueryPathObservation(SignalLogs)
	defer observer.finish()
	// Non-positive counts are ignored.
	observer.addChunksPruned("reason", 0)
	observer.addChunksPruned("reason", -1)
}
