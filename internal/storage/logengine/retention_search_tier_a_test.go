package logengine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/radryc/monofs/internal/storage/logquery"
	"github.com/radryc/sse"
)

func TestRunRetentionWithPolicyDisabledTierA(t *testing.T) {
	t.Parallel()

	engine := New(NewMockS3Store(t.TempDir()), Config{LocalCacheDir: t.TempDir()})
	engine.RunRetentionWithPolicy(context.Background(), 0, nil, time.Hour)
	engine.RunRetentionWithPolicy(context.Background(), time.Hour, nil, 0)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	engine.RunRetentionWithPolicy(ctx, time.Hour, nil, time.Hour)
}

func TestRetentionPolicyMetricsAndTracesTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	engine := New(NewMockS3Store(dir), Config{LocalCacheDir: t.TempDir(), ChunkDuration: 5 * time.Minute})
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)

	// A metric chunk straddles the cutoff: the expired sample is dropped and
	// the chunk is rewritten.
	if err := engine.IngestMetrics(ctx, "chunk-metric-straddle", []MetricRecord{
		{Timestamp: now.Add(-48 * time.Hour), Service: "svc", MetricName: "cpu", Value: 1, Labels: map[string]string{"guardian.partition": "p1"}},
		{Timestamp: now.Add(-time.Hour), Service: "svc", MetricName: "cpu", Value: 2, Labels: map[string]string{"guardian.partition": "p1"}},
	}); err != nil {
		t.Fatal(err)
	}
	// A trace chunk entirely beyond retention is deleted.
	if err := engine.IngestTraces(ctx, "chunk-trace-old", []SpanRecord{
		{Timestamp: now.Add(-48 * time.Hour), TraceID: "t-old", SpanID: "s-old", Service: "svc", Attributes: map[string]string{"guardian.partition": "p1"}},
	}); err != nil {
		t.Fatal(err)
	}

	policy := fakeRetentionPolicy{
		retention: map[string]time.Duration{"p1": 24 * time.Hour},
		shortest:  24 * time.Hour,
	}
	engine.runRetentionOnceWithPolicy(ctx, now, policy, 0)

	remaining, err := engine.store.ListChunkPaths(ctx, SignalMetrics, time.Time{}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 1 {
		t.Fatalf("metric chunks = %v", remaining)
	}
	records, err := engine.QueryMetrics(ctx, MetricQuery{MetricName: "cpu"}, now.Add(-2*time.Hour), now)
	if err != nil {
		t.Fatalf("query metrics: %v", err)
	}
	if len(records) != 1 || records[0].Value != 2 {
		t.Fatalf("surviving metrics = %+v", records)
	}

	traces, err := engine.store.ListChunkPaths(ctx, SignalTraces, time.Time{}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(traces) != 0 {
		t.Fatalf("trace chunks = %v", traces)
	}

	// The compactor records the retention pass counters.
	stats := engine.CompactionStats()
	if stats.RetentionRuns == 0 || stats.RetentionDeletedChunks == 0 || stats.RetentionRewrittenChunks == 0 {
		t.Fatalf("retention stats = %+v", stats)
	}

	// applyRetentionPolicy handles a context cancellation and listing errors.
	if _, err := engine.applyRetentionPolicy(ctx, SignalLogs, now, now, policy, 0); err != nil {
		t.Fatalf("apply logs: %v", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := engine.applyRetentionPolicy(cancelled, SignalMetrics, now, now, policy, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled apply = %v", err)
	}
}

func TestRewriteChunkUnknownSignalTierA(t *testing.T) {
	t.Parallel()

	engine := New(NewMockS3Store(t.TempDir()), Config{LocalCacheDir: t.TempDir()})
	_, err := engine.rewriteChunkForRetention(context.Background(), Signal("bogus"), "chunk-x", ChunkManifest{MinTime: time.Now()}, time.Now(), fakeRetentionPolicy{}, 0)
	if err == nil {
		t.Fatal("expected unknown signal error")
	}
}

func TestRetentionResolutionTierA(t *testing.T) {
	t.Parallel()

	policy := fakeRetentionPolicy{retention: map[string]time.Duration{"p1": 2 * time.Hour}, shortest: time.Hour}
	if got, ok := retentionFor(policy, time.Hour, "p1", SignalLogs); !ok || got != 2*time.Hour {
		t.Fatalf("policy retention = %v, %v", got, ok)
	}
	if got, ok := retentionFor(policy, time.Hour, "p2", SignalLogs); !ok || got != time.Hour {
		t.Fatalf("fallback retention = %v, %v", got, ok)
	}
	if got, ok := retentionFor(policy, 0, "p2", SignalLogs); ok {
		t.Fatalf("unexpected retention = %v", got)
	}
	if got, ok := retentionFor(nil, 0, "p1", SignalLogs); ok {
		t.Fatalf("nil policy retention = %v", got)
	}
	if got, ok := retentionFor(nil, time.Hour, "p1", SignalLogs); !ok || got != time.Hour {
		t.Fatalf("nil policy fallback = %v, %v", got, ok)
	}

	if got, ok := minRetentionFor(policy, time.Hour, SignalLogs); !ok || got != time.Hour {
		t.Fatalf("min retention should prefer the shorter fallback = %v, %v", got, ok)
	}
	if got, ok := minRetentionFor(policy, 0, SignalLogs); !ok || got != time.Hour {
		t.Fatalf("min retention = %v, %v", got, ok)
	}
	if got, ok := minRetentionFor(nil, 0, SignalLogs); ok {
		t.Fatalf("nil min retention = %v", got)
	}
	if got, ok := minRetentionFor(nil, 2*time.Hour, SignalLogs); !ok || got != 2*time.Hour {
		t.Fatalf("nil min fallback = %v, %v", got, ok)
	}
	if got, ok := minRetentionFor(policy, 2*time.Hour, SignalLogs); !ok || got != time.Hour {
		t.Fatalf("policy min = %v, %v", got, ok)
	}

	// A chunk with no partitions uses the empty partition key.
	allExpired, mayExpire := retentionChunkState(ChunkManifest{MinTime: time.Unix(0, 0), MaxTime: time.Unix(0, 0)}, time.Now(), nil, 0, SignalLogs)
	if allExpired || mayExpire {
		t.Fatalf("no-policy chunk state = %v, %v", allExpired, mayExpire)
	}
	allExpired, mayExpire = retentionChunkState(ChunkManifest{MinTime: time.Unix(0, 0), MaxTime: time.Unix(0, 0)}, time.Now(), nil, time.Hour, SignalLogs)
	if !allExpired || !mayExpire {
		t.Fatalf("expired chunk state = %v, %v", allExpired, mayExpire)
	}
}

func TestSearchFallbackReasonTierA(t *testing.T) {
	t.Parallel()

	cases := map[error]string{
		sse.ErrSegmentNotFound:     "missing",
		sse.ErrCorruptSegment:      "corrupt",
		sse.ErrIncompatibleSegment: "incompatible",
		sse.ErrUnsafePlan:          "unsafe",
		errors.New("other"):        "error",
	}
	for err, want := range cases {
		if got := searchFallbackReason(err); got != want {
			t.Fatalf("searchFallbackReason(%v) = %q, want %q", err, got, want)
		}
	}

	if !sseContainsString([]string{"a", "b"}, "b") {
		t.Fatal("sseContainsString missed value")
	}
	if sseContainsString([]string{"a"}, "b") {
		t.Fatal("sseContainsString false positive")
	}
}

func TestSearchSegmentStoreTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	remote := NewMockS3Store(dir)
	store := NewCachedStore(remote, t.TempDir())
	segment := &searchSegmentStore{store: store, tenant: "default"}

	// Path validation.
	if _, err := segment.segmentPath(sse.SegmentRef{Signal: sse.SignalMetrics, ID: "chunk-1"}); err == nil {
		t.Fatal("non-log signal accepted")
	}
	for _, id := range []string{"", "chunk/../escape", "chunk/./dot", "chunk//empty"} {
		if _, err := segment.segmentPath(sse.SegmentRef{Signal: sse.SignalLogs, ID: id}); err == nil {
			t.Fatalf("invalid id accepted: %q", id)
		}
	}
	path, err := segment.segmentPath(sse.SegmentRef{Signal: sse.SignalLogs, ID: "chunk-1"})
	if err != nil || path != "chunks/logs/chunk-1/search.sse" {
		t.Fatalf("segment path = %q, %v", path, err)
	}

	// Put/Get/Delete round trip through the object store.
	data := []byte("segment-data")
	if err := segment.Put(ctx, sse.SegmentRef{Signal: sse.SignalLogs, ID: "chunk-1"}, data); err != nil {
		t.Fatalf("put: %v", err)
	}
	got, err := segment.Get(ctx, sse.SegmentRef{Signal: sse.SignalLogs, ID: "chunk-1"})
	if err != nil || string(got) != string(data) {
		t.Fatalf("get = %q, %v", got, err)
	}
	if err := segment.Delete(ctx, sse.SegmentRef{Signal: sse.SignalLogs, ID: "chunk-1"}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := segment.Get(ctx, sse.SegmentRef{Signal: sse.SignalLogs, ID: "chunk-1"}); !errors.Is(err, sse.ErrSegmentNotFound) {
		t.Fatalf("missing segment error = %v", err)
	}

	// Invalid refs surface the validation error on every operation.
	badRef := sse.SegmentRef{Signal: sse.SignalMetrics, ID: "chunk-1"}
	if err := segment.Put(ctx, badRef, nil); err == nil {
		t.Fatal("put invalid ref")
	}
	if _, err := segment.Get(ctx, badRef); err == nil {
		t.Fatal("get invalid ref")
	}
	if err := segment.Delete(ctx, badRef); err == nil {
		t.Fatal("delete invalid ref")
	}
}

func TestSearchSegmentListTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	engine := newSSETestEngine(t, dir)
	base := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	if err := engine.IngestLogs(ctx, "chunk-list", []LogRecord{
		{Timestamp: base, Service: "svc", RawMessage: "indexed", Labels: map[string]string{"guardian.partition": "p1"}},
	}); err != nil {
		t.Fatal(err)
	}
	segment := engine.query.search.store

	if refs, err := segment.List(ctx, sse.Scope{Tenant: "other", Signal: sse.SignalLogs}); err != nil || refs != nil {
		t.Fatalf("other tenant = %v, %v", refs, err)
	}
	if refs, err := segment.List(ctx, sse.Scope{Tenant: "default", Signal: sse.SignalMetrics}); err != nil || refs != nil {
		t.Fatalf("metric signal = %v, %v", refs, err)
	}
	refs, err := segment.List(ctx, sse.Scope{Tenant: "default", Signal: sse.SignalLogs})
	if err != nil || len(refs) != 1 {
		t.Fatalf("list = %v, %v", refs, err)
	}
	if refs[0].Partition != "p1" || refs[0].ID == "" {
		t.Fatalf("ref = %+v", refs[0])
	}
	// A partition filter that does not match excludes the chunk.
	if refs, err := segment.List(ctx, sse.Scope{Tenant: "default", Signal: sse.SignalLogs, Partitions: []string{"p2"}}); err != nil || len(refs) != 0 {
		t.Fatalf("filtered list = %v, %v", refs, err)
	}
	// A matching partition keeps it.
	if refs, err := segment.List(ctx, sse.Scope{Tenant: "default", Signal: sse.SignalLogs, Partitions: []string{"p1"}}); err != nil || len(refs) != 1 {
		t.Fatalf("matching list = %v, %v", refs, err)
	}

	// Ghost chunk directories are skipped during listing.
	if err := os.MkdirAll(filepath.Join(dir, "remote", "chunks", "logs", "chunk-ghost"), 0o755); err != nil {
		t.Fatal(err)
	}
	refs, err = segment.List(ctx, sse.Scope{Tenant: "default", Signal: sse.SignalLogs})
	if err != nil || len(refs) != 1 {
		t.Fatalf("ghost list = %v, %v", refs, err)
	}
}

func TestSearchIndexCandidateRowsDisabledTierA(t *testing.T) {
	t.Parallel()

	var index *searchIndex
	if _, err := index.CandidateRows(context.Background(), candidateChunk{}, searchPlan{}); err == nil {
		t.Fatal("expected disabled index error")
	}
	if plan, err := index.PlanLineFilters(context.Background(), nil); err != nil || plan != nil {
		t.Fatalf("disabled plan = %+v, %v", plan, err)
	}
	if err := index.IndexLogs(context.Background(), "op", "chunk", ChunkManifest{}, nil); err != nil {
		t.Fatalf("nil index ingest = %v", err)
	}

	// A real index without a segment falls back with the missing reason.
	engine := newSSETestEngine(t, t.TempDir())
	plan, err := engine.query.search.PlanLineFilters(context.Background(), []logquery.LineFilter{{Op: "|=", Value: "needle"}})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if plan == nil {
		t.Fatal("expected a search plan")
	}
	if _, err := engine.query.search.CandidateRows(context.Background(), candidateChunk{chunkID: "chunk-missing"}, *plan); !errors.Is(err, sse.ErrSegmentNotFound) {
		t.Fatalf("missing segment error = %v", err)
	}
}

func TestCleanupCompactionMarkersTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	engine := New(NewMockS3Store(dir), Config{LocalCacheDir: t.TempDir()})
	compactor := engine.compactor
	base := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)

	// Invalid marker JSON is discarded.
	invalidPath := compactionMarkerPath(SignalLogs, "g-invalid")
	writeTierATestFile(t, dir, filepath.ToSlash(invalidPath), "not-json")

	// Marker with a missing output is rolled back: its outputs are deleted.
	writeTierATestFile(t, dir, filepath.ToSlash(filepath.Join("chunks", "logs", "out-partial", chunkDataFileName)), "data")
	partial := compactionRunMarker{
		Signal:  SignalLogs,
		Group:   "g-partial",
		Outputs: []string{"out-partial"},
		Sources: []string{"src-partial"},
	}
	if err := compactor.writeCompactionMarker(ctx, SignalLogs, partial); err != nil {
		t.Fatal(err)
	}

	// A complete marker deletes the sources that still exist.
	outManifest, _ := jsonMarshalForTest(ChunkManifest{ChunkID: "out-complete"})
	srcManifest, _ := jsonMarshalForTest(ChunkManifest{ChunkID: "src-complete"})
	writeTierATestFile(t, dir, filepath.ToSlash(filepath.Join("chunks", "logs", "out-complete", "metadata.json")), outManifest)
	writeTierATestFile(t, dir, filepath.ToSlash(filepath.Join("chunks", "logs", "out-complete", chunkDataFileName)), "data")
	writeTierATestFile(t, dir, filepath.ToSlash(filepath.Join("chunks", "logs", "src-complete", "metadata.json")), srcManifest)
	writeTierATestFile(t, dir, filepath.ToSlash(filepath.Join("chunks", "logs", "src-complete", chunkDataFileName)), "data")
	complete := compactionRunMarker{
		Signal:  SignalLogs,
		Group:   "g-complete",
		Outputs: []string{"out-complete"},
		Sources: []string{"src-complete"},
		From:    base,
		To:      base.Add(time.Hour),
	}
	if err := compactor.writeCompactionMarker(ctx, SignalLogs, complete); err != nil {
		t.Fatal(err)
	}

	valid, err := compactor.cleanupCompactionMarkers(ctx, SignalLogs)
	if err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if _, ok := valid["g-complete"]; !ok {
		t.Fatalf("valid groups = %v", valid)
	}
	if _, err := os.Stat(filepath.Join(dir, "chunks", "logs", "src-complete")); !os.IsNotExist(err) {
		t.Fatalf("complete source not deleted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "chunks", "logs", "out-partial")); !os.IsNotExist(err) {
		t.Fatalf("partial output not rolled back: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "chunks", "logs", "compaction-runs", "g-invalid")); !os.IsNotExist(err) {
		t.Fatalf("invalid marker not discarded: %v", err)
	}
}

func jsonMarshalForTest(value any) (string, error) {
	data, err := json.Marshal(value)
	return string(data), err
}

func TestCompactorStatsFallbacksTierA(t *testing.T) {
	t.Parallel()

	empty := &Compactor{}
	stats := empty.Stats()
	if stats.TargetBytes != defaultCompactionMaxBytes {
		t.Fatalf("empty stats = %+v", stats)
	}
	empty.recordRetentionPass(RetentionResult{ChunksDeleted: 1})

	engine := &LogEngine{}
	if stats := engine.CompactionStats(); stats.Runs != 0 {
		t.Fatalf("nil compactor stats = %+v", stats)
	}
	engine.RunCompactorWithStartupDelay(context.Background(), 0, time.Minute, time.Minute)
	engine.RunCompactor(context.Background(), 0, time.Minute)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	engine.compactor = nil
	engine.compactor = New(NewMockS3Store(t.TempDir()), Config{LocalCacheDir: t.TempDir()}).compactor
	engine.compactRecent(cancelled, time.Minute)
}

func TestEstimateSpanRecordSizeTierA(t *testing.T) {
	t.Parallel()

	record := SpanRecord{TraceID: "t", SpanID: "s", ParentSpanID: "p", Service: "svc", Name: "n", StatusCode: "OK", Attributes: map[string]string{"a": "b"}}
	if got := estimateSpanRecordSize(record); got <= 0 {
		t.Fatalf("estimate = %d", got)
	}
}
