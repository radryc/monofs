package server

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/radryc/monofs/internal/storage/logengine"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestSidecarStreamReceiveFallbacksTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	local := &doctorStreamBackendStub{
		logs:    []logengine.LogRecord{{Service: "local-log"}},
		metrics: []logengine.MetricRecord{{MetricName: "local-metric"}},
		traces:  []logengine.SpanRecord{{TraceID: "local-trace"}},
	}

	// A stream that fails before yielding any item falls back.
	client := &fakeMonoFSClient{streamLogs: &fakeItemStream{recvErr: status.Error(codes.Unavailable, "down")}}
	backend := newSidecarForTest(local, client, true, false)
	var logs []logengine.LogRecord
	if err := backend.StreamLogs(ctx, "{}", "", time.Time{}, time.Time{}, 0, func(record logengine.LogRecord) error {
		logs = append(logs, record)
		return nil
	}); err != nil || len(logs) != 1 || logs[0].Service != "local-log" {
		t.Fatalf("log fallback = %+v, %v", logs, err)
	}

	client = &fakeMonoFSClient{streamMetrics: &fakeItemStream{recvErr: status.Error(codes.DeadlineExceeded, "slow")}}
	backend = newSidecarForTest(local, client, true, false)
	var metrics []logengine.MetricRecord
	if err := backend.StreamMetrics(ctx, logengine.MetricQuery{}, time.Time{}, time.Time{}, func(record logengine.MetricRecord) error {
		metrics = append(metrics, record)
		return nil
	}); err != nil || len(metrics) != 1 {
		t.Fatalf("metric fallback = %+v, %v", metrics, err)
	}

	client = &fakeMonoFSClient{streamTraces: &fakeItemStream{recvErr: status.Error(codes.ResourceExhausted, "busy")}}
	backend = newSidecarForTest(local, client, true, true)
	var traces []logengine.SpanRecord
	if err := backend.StreamTraces(ctx, "t", "", time.Time{}, time.Time{}, 0, func(record logengine.SpanRecord) error {
		traces = append(traces, record)
		return nil
	}); err != nil || len(traces) != 1 || traces[0].TraceID != "local-trace" {
		t.Fatalf("trace fallback = %+v, %v", traces, err)
	}
}

// minimalTraceStore implements TraceStore without the optional stats/SQL
// interfaces so the hybrid backend's fallback paths run.
type minimalTraceStore struct{}

func (minimalTraceStore) IngestTraces(context.Context, string, []logengine.SpanRecord) error {
	return nil
}
func (minimalTraceStore) QueryTraces(context.Context, string, string, time.Time, time.Time, int) ([]logengine.SpanRecord, error) {
	return nil, nil
}
func (minimalTraceStore) StreamTraces(context.Context, string, string, time.Time, time.Time, int, func(logengine.SpanRecord) error) error {
	return nil
}
func (minimalTraceStore) DiscoverTraceServices(context.Context, time.Time, time.Time) ([]string, error) {
	return nil, errors.New("no discovery")
}
func (minimalTraceStore) DiscoverTraceTags(context.Context, time.Time, time.Time) ([]string, error) {
	return nil, errors.New("no discovery")
}
func (minimalTraceStore) DiscoverTraceTagValues(context.Context, time.Time, time.Time, string) ([]string, error) {
	return nil, errors.New("no discovery")
}

type clickBase struct {
	doctorStreamBackendStub
}

func (c *clickBase) ClickHouseStats(context.Context) logengine.ClickHouseStats {
	return logengine.ClickHouseStats{Enabled: true, Version: "base"}
}

func TestHybridClickHouseFallbackTierA(t *testing.T) {
	t.Parallel()

	// With no stats provider anywhere the snapshot is empty.
	hybrid := NewHybridBackend(&doctorStreamBackendStub{}, minimalTraceStore{})
	if stats := hybrid.ClickHouseStats(context.Background()); stats.Enabled {
		t.Fatalf("empty clickhouse stats = %+v", stats)
	}
	// Otherwise the base backend supplies it.
	hybrid = NewHybridBackend(&clickBase{}, minimalTraceStore{})
	if stats := hybrid.ClickHouseStats(context.Background()); !stats.Enabled || stats.Version != "base" {
		t.Fatalf("base clickhouse stats = %+v", stats)
	}
	// Trace SQL and partial remain unsupported for this store.
	if _, err := hybrid.QueryDuckDBSQL(context.Background(), "traces", "select 1", time.Time{}, time.Time{}, 0, logengine.QueryScope{}); err == nil {
		t.Fatal("expected trace SQL error")
	}
	if _, err := hybrid.QueryPartial(context.Background(), "traces", "select 1", time.Time{}, time.Time{}, 0, logengine.QueryScope{}); err == nil {
		t.Fatal("expected trace partial error")
	}
}
