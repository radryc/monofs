package logengine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type flakyStore struct {
	inner       ObjectStoreBackend
	writeErrAt  int
	deleteErrAt int
	readErrAt   int
	listErrAt   int
	writes      int
	deletes     int
	reads       int
	lists       int
}

var errFlaky = errors.New("flaky store")

func (s *flakyStore) Write(ctx context.Context, path string, reader io.Reader) error {
	if s.writeErrAt >= 0 && s.writes >= s.writeErrAt {
		s.writes++
		return errFlaky
	}
	s.writes++
	return s.inner.Write(ctx, path, reader)
}
func (s *flakyStore) Read(ctx context.Context, path string) (io.ReadSeekCloser, error) {
	if s.readErrAt >= 0 && s.reads >= s.readErrAt {
		s.reads++
		return nil, errFlaky
	}
	s.reads++
	return s.inner.Read(ctx, path)
}
func (s *flakyStore) ListChunks(ctx context.Context, prefix string) ([]string, error) {
	if s.listErrAt >= 0 && s.lists >= s.listErrAt {
		s.lists++
		return nil, errFlaky
	}
	s.lists++
	return s.inner.ListChunks(ctx, prefix)
}
func (s *flakyStore) Delete(ctx context.Context, path string) error {
	if s.deleteErrAt >= 0 && s.deletes >= s.deleteErrAt {
		s.deletes++
		return errFlaky
	}
	s.deletes++
	return s.inner.Delete(ctx, path)
}

func (s *flakyStore) resetFailures() {
	s.writeErrAt = -1
	s.deleteErrAt = -1
	s.readErrAt = -1
	s.listErrAt = -1
}

func newFlakyEngine(t *testing.T, store *flakyStore) *LogEngine {
	t.Helper()
	return New(store, Config{LocalCacheDir: t.TempDir(), ChunkDuration: 5 * time.Minute})
}

func TestIngesterWriteFailuresTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	base := time.Date(2026, 11, 26, 17, 0, 0, 0, time.UTC)

	for failAt := 0; failAt < 5; failAt++ {
		store := &flakyStore{inner: NewMockS3Store(t.TempDir())}
		store.resetFailures()
		engine := newFlakyEngine(t, store)
		store.writeErrAt = failAt
		// Errors are expected at each write stage; the last iterations may
		// succeed once the write count exceeds the scripted failure point.
		_ = engine.IngestLogs(ctx, "chunk-fail-logs", []LogRecord{{Timestamp: base, Service: "svc", RawMessage: "x"}})
		_ = engine.IngestMetrics(ctx, "chunk-fail-metrics", []MetricRecord{{Timestamp: base, Service: "svc", MetricName: "m", Value: 1}})
		_ = engine.IngestTraces(ctx, "chunk-fail-traces", []SpanRecord{{Timestamp: base, TraceID: "t", SpanID: "s"}})
	}

}

func TestCompactorWriteFailuresTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	base := time.Date(2026, 11, 26, 18, 0, 0, 0, time.UTC)

	signals := []struct {
		name   string
		signal Signal
		ingest func(*LogEngine) error
	}{
		{"logs", SignalLogs, func(engine *LogEngine) error {
			for i := 0; i < 2; i++ {
				records := []LogRecord{{Timestamp: base.Add(time.Duration(i) * time.Minute), Service: "svc", RawMessage: fmt.Sprintf("msg-%d", i)}}
				if err := engine.IngestLogs(ctx, fmt.Sprintf("chunk-c-%d", i), records); err != nil {
					return err
				}
			}
			return nil
		}},
		{"metrics", SignalMetrics, func(engine *LogEngine) error {
			for i := 0; i < 2; i++ {
				records := []MetricRecord{{Timestamp: base.Add(time.Duration(i) * time.Minute), Service: "svc", MetricName: "m", Value: float64(i)}}
				if err := engine.IngestMetrics(ctx, fmt.Sprintf("chunk-c-%d", i), records); err != nil {
					return err
				}
			}
			return nil
		}},
		{"traces", SignalTraces, func(engine *LogEngine) error {
			for i := 0; i < 2; i++ {
				records := []SpanRecord{{Timestamp: base.Add(time.Duration(i) * time.Minute), TraceID: fmt.Sprintf("t-%d", i), SpanID: fmt.Sprintf("s-%d", i), Service: "svc"}}
				if err := engine.IngestTraces(ctx, fmt.Sprintf("chunk-c-%d", i), records); err != nil {
					return err
				}
			}
			return nil
		}},
	}

	for _, tc := range signals {
		for failAt := 0; failAt < 6; failAt++ {
			store := &flakyStore{inner: NewMockS3Store(t.TempDir())}
			store.resetFailures()
			engine := newFlakyEngine(t, store)
			if err := tc.ingest(engine); err != nil {
				t.Fatalf("%s ingest: %v", tc.name, err)
			}
			store.writeErrAt = failAt
			window := compactionWindow(tc.signal)
			_, _ = engine.CompactRange(ctx, tc.signal, base.Truncate(window), base.Add(window))
		}
		// Delete failures after the marker is durable.
		store := &flakyStore{inner: NewMockS3Store(t.TempDir())}
		store.resetFailures()
		engine := newFlakyEngine(t, store)
		if err := tc.ingest(engine); err != nil {
			t.Fatalf("%s ingest: %v", tc.name, err)
		}
		store.deleteErrAt = 0
		window := compactionWindow(tc.signal)
		if _, err := engine.CompactRange(ctx, tc.signal, base.Truncate(window), base.Add(window)); err == nil {
			t.Fatalf("%s: expected source delete failure", tc.name)
		}
	}
}

func TestRetentionRewriteFailuresTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 11, 26, 19, 0, 0, 0, time.UTC)
	policy := fakeRetentionPolicy{retention: map[string]time.Duration{"p1": 24 * time.Hour}, shortest: 24 * time.Hour}

	signals := []struct {
		name   string
		signal Signal
		ingest func(*LogEngine, string) error
	}{
		{"logs", SignalLogs, func(engine *LogEngine, path string) error {
			return engine.IngestLogs(ctx, path, []LogRecord{
				{Timestamp: now.Add(-48 * time.Hour), Service: "svc", RawMessage: "old", Labels: map[string]string{"guardian.partition": "p1"}},
				{Timestamp: now.Add(-time.Hour), Service: "svc", RawMessage: "new", Labels: map[string]string{"guardian.partition": "p1"}},
			})
		}},
		{"metrics", SignalMetrics, func(engine *LogEngine, path string) error {
			return engine.IngestMetrics(ctx, path, []MetricRecord{
				{Timestamp: now.Add(-48 * time.Hour), Service: "svc", MetricName: "m", Value: 1, Labels: map[string]string{"guardian.partition": "p1"}},
				{Timestamp: now.Add(-time.Hour), Service: "svc", MetricName: "m", Value: 2, Labels: map[string]string{"guardian.partition": "p1"}},
			})
		}},
		{"traces", SignalTraces, func(engine *LogEngine, path string) error {
			return engine.IngestTraces(ctx, path, []SpanRecord{
				{Timestamp: now.Add(-48 * time.Hour), TraceID: "t1", SpanID: "s1", Service: "svc", Attributes: map[string]string{"guardian.partition": "p1"}},
				{Timestamp: now.Add(-time.Hour), TraceID: "t2", SpanID: "s2", Service: "svc", Attributes: map[string]string{"guardian.partition": "p1"}},
			})
		}},
	}

	for _, tc := range signals {
		for failAt := 0; failAt < 6; failAt++ {
			store := &flakyStore{inner: NewMockS3Store(t.TempDir())}
			store.resetFailures()
			engine := newFlakyEngine(t, store)
			if err := tc.ingest(engine, "chunk-retention-fail"); err != nil {
				t.Fatalf("%s ingest: %v", tc.name, err)
			}
			paths, err := engine.store.ListChunkPaths(ctx, tc.signal, time.Time{}, time.Time{})
			if err != nil || len(paths) != 1 {
				t.Fatalf("%s paths = %v, %v", tc.name, paths, err)
			}
			manifest, err := engine.store.ReadManifest(ctx, tc.signal, paths[0])
			if err != nil {
				t.Fatal(err)
			}
			store.writeErrAt = failAt
			_, _ = engine.rewriteChunkForRetention(ctx, tc.signal, paths[0], manifest, now, policy, 0)
		}
	}
}

func TestStreamScanCancelledTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	engine := New(NewMockS3Store(dir), Config{LocalCacheDir: t.TempDir()})
	base := time.Date(2026, 11, 26, 20, 0, 0, 0, time.UTC)
	if err := engine.IngestLogs(ctx, "chunk-cancel-logs", []LogRecord{{Timestamp: base, Service: "svc", RawMessage: "x"}}); err != nil {
		t.Fatal(err)
	}
	if err := engine.IngestMetrics(ctx, "chunk-cancel-metrics", []MetricRecord{{Timestamp: base, Service: "svc", MetricName: "m", Value: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := engine.IngestTraces(ctx, "chunk-cancel-traces", []SpanRecord{{Timestamp: base, TraceID: "t", SpanID: "s"}}); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()

	logPaths, _ := engine.store.ListChunkPaths(ctx, SignalLogs, time.Time{}, time.Time{})
	metricPaths, _ := engine.store.ListChunkPaths(ctx, SignalMetrics, time.Time{}, time.Time{})
	tracePaths, _ := engine.store.ListChunkPaths(ctx, SignalTraces, time.Time{}, time.Time{})
	observerL := beginQueryPathObservation(SignalLogs)
	defer observerL.finish()
	observerM := beginQueryPathObservation(SignalMetrics)
	defer observerM.finish()
	observerT := beginQueryPathObservation(SignalTraces)
	defer observerT.finish()

	if err := engine.query.scanLogParquet(cancelled, "chunks/logs/"+logPaths[0]+"/"+chunkDataFileName, nil, compiledLogQuery{}, time.Time{}, time.Time{}, observerL, func(LogRecord) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled log scan = %v", err)
	}
	if err := engine.query.scanMetricParquet(cancelled, "chunks/metrics/"+metricPaths[0]+"/"+chunkDataFileName, MetricQuery{}, nil, time.Time{}, time.Time{}, observerM, func(MetricRecord) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled metric scan = %v", err)
	}
	if err := engine.query.scanTraceParquet(cancelled, "chunks/traces/"+tracePaths[0]+"/"+chunkDataFileName, "", "", time.Time{}, time.Time{}, observerT, func(SpanRecord) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled trace scan = %v", err)
	}

	// A stored object that is not Parquet surfaces an open error.
	if err := os.MkdirAll(filepath.Join(dir, "chunks", "logs", "chunk-bad"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "chunks", "logs", "chunk-bad", chunkDataFileName), []byte("nope"), 0o644); err != nil {
		t.Fatal(err)
	}
	engine.store.chunks["chunks/logs"] = chunkListCacheEntry{chunkIDs: []string{"chunk-bad"}, expiresAt: time.Now().Add(time.Hour)}
	engine.store.manifests["chunks/logs/chunk-bad/metadata.json"] = manifestCacheEntry{manifest: ChunkManifest{MinTime: base, MaxTime: base, Services: []string{"svc"}}, expiresAt: time.Now().Add(time.Hour)}
	if err := engine.query.StreamLogs(ctx, `{service="svc"}`, "", time.Time{}, time.Time{}, 0, func(LogRecord) error { return nil }); err == nil {
		t.Fatal("expected corrupt parquet error")
	}
}

func TestMetricLabelsMatchTierA(t *testing.T) {
	t.Parallel()

	matchers, err := compileMetricMatchers([]MetricLabelMatcher{
		{Name: "__name__", Type: MetricMatchEqual, Value: "cpu"},
		{Name: "service", Type: MetricMatchEqual, Value: "svc"},
		{Name: "env", Type: MetricMatchEqual, Value: "prod"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !metricLabelsMatch("cpu", "svc", map[string]string{"env": "prod"}, matchers) {
		t.Fatal("expected match")
	}
	if metricLabelsMatch("mem", "svc", map[string]string{"env": "prod"}, matchers) {
		t.Fatal("metric name mismatch accepted")
	}
	if metricLabelsMatch("cpu", "other", map[string]string{"env": "prod"}, matchers) {
		t.Fatal("service mismatch accepted")
	}
	if metricLabelsMatch("cpu", "svc", map[string]string{"env": "dev"}, matchers) {
		t.Fatal("label mismatch accepted")
	}
	if _, err := compileMetricMatchers([]MetricLabelMatcher{{Name: "env", Type: MetricMatchRegexp, Value: "["}}); err == nil {
		t.Fatal("expected invalid regex error")
	}
}

func TestStripMetricDiscoveryMatchersTierA(t *testing.T) {
	t.Parallel()

	query := MetricQuery{LabelMatchers: []MetricLabelMatcher{{Name: metricDiscoveryMatcherName, Type: MetricMatchEqual, Value: metricDiscoveryModeNames}}}
	stripped, mode := StripMetricDiscoveryMatchers(query)
	if mode != metricDiscoveryModeNames || len(stripped.LabelMatchers) != 0 {
		t.Fatalf("stripped = %+v, %q", stripped, mode)
	}
}

func TestMergedTracePathTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	engine := New(NewMockS3Store(t.TempDir()), Config{LocalCacheDir: t.TempDir()})
	base := time.Date(2026, 11, 26, 21, 0, 0, 0, time.UTC)
	for i := 0; i < 3; i++ {
		if err := engine.IngestTraces(ctx, fmt.Sprintf("chunk-merged-%d", i), []SpanRecord{{
			Timestamp: base.Add(time.Duration(i) * time.Minute),
			TraceID:   "t",
			SpanID:    fmt.Sprintf("s-%d", i),
			Service:   "svc",
		}}); err != nil {
			t.Fatal(err)
		}
	}
	spans, err := engine.QueryTraces(ctx, "", "svc", time.Time{}, time.Time{}, 0)
	if err != nil || len(spans) != 3 {
		t.Fatalf("merged traces = %d, %v", len(spans), err)
	}
	if !spans[0].Timestamp.After(spans[2].Timestamp) {
		t.Fatalf("merged traces not newest-first: %+v", spans)
	}
	// A yield error propagates through the merged path.
	if err := engine.query.StreamTraces(ctx, "", "svc", time.Time{}, time.Time{}, 0, func(SpanRecord) error { return errors.New("stop") }); err == nil {
		t.Fatal("expected merged yield error")
	}
	// Recording limit in the merged path.
	engine.query.maxQueryRecords = 1
	if err := engine.query.StreamTraces(ctx, "", "svc", time.Time{}, time.Time{}, 0, func(SpanRecord) error { return nil }); !errors.Is(err, ErrQueryTooBroad) {
		t.Fatalf("merged budget error = %v", err)
	}
}
