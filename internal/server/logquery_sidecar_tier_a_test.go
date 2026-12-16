package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/storage/logengine"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeItemStream implements the generic server-streaming client for
// QueryResultItem without a real gRPC connection.
type fakeItemStream struct {
	grpc.ClientStream
	items   []*pb.QueryResultItem
	err     error
	index   int
	recvErr error
}

func (s *fakeItemStream) Recv() (*pb.QueryResultItem, error) {
	if s.index < len(s.items) {
		item := s.items[s.index]
		s.index++
		return item, nil
	}
	if s.recvErr != nil {
		err := s.recvErr
		s.recvErr = nil
		return nil, err
	}
	if s.err != nil {
		return nil, s.err
	}
	return nil, io.EOF
}

type fakeSeriesStream struct {
	grpc.ClientStream
	items   []*pb.MetricSeriesItem
	err     error
	index   int
	recvErr error
}

func (s *fakeSeriesStream) Recv() (*pb.MetricSeriesItem, error) {
	if s.index < len(s.items) {
		item := s.items[s.index]
		s.index++
		return item, nil
	}
	if s.recvErr != nil {
		err := s.recvErr
		s.recvErr = nil
		return nil, err
	}
	if s.err != nil {
		return nil, s.err
	}
	return nil, io.EOF
}

// fakeMonoFSClient embeds the client interface (nil) and overrides only the
// telemetry RPCs used by the sidecar backend.
type fakeMonoFSClient struct {
	pb.MonoFSClient

	streamLogs    *fakeItemStream
	streamLogsErr error
	queryLogsResp *pb.QueryLogsResponse
	queryLogsErr  error

	streamMetrics    *fakeItemStream
	streamMetricsErr error
	queryMetricsResp *pb.QueryMetricsResponse
	queryMetricsErr  error

	streamTraces    *fakeItemStream
	streamTracesErr error
	queryTracesResp *pb.QueryTracesResponse
	queryTracesErr  error

	seriesStream *fakeSeriesStream
	seriesErr    error

	duckResp *pb.QueryDuckDBSQLResponse
	duckErr  error
	aggResp  *pb.AggregateTelemetryResponse
	aggErr   error

	lastLogsReq    *pb.QueryLogsRequest
	lastMetricsReq *pb.QueryMetricsRequest
	lastTracesReq  *pb.QueryTracesRequest
	lastDuckReq    *pb.QueryDuckDBSQLRequest
	lastAggReq     *pb.AggregateTelemetryRequest
}

func (f *fakeMonoFSClient) StreamQueryLogs(_ context.Context, in *pb.QueryLogsRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[pb.QueryResultItem], error) {
	f.lastLogsReq = in
	if f.streamLogsErr != nil {
		return nil, f.streamLogsErr
	}
	if f.streamLogs == nil {
		f.streamLogs = &fakeItemStream{}
	}
	return f.streamLogs, nil
}

func (f *fakeMonoFSClient) QueryLogs(_ context.Context, in *pb.QueryLogsRequest, _ ...grpc.CallOption) (*pb.QueryLogsResponse, error) {
	f.lastLogsReq = in
	return f.queryLogsResp, f.queryLogsErr
}

func (f *fakeMonoFSClient) StreamQueryMetrics(_ context.Context, in *pb.QueryMetricsRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[pb.QueryResultItem], error) {
	f.lastMetricsReq = in
	if f.streamMetricsErr != nil {
		return nil, f.streamMetricsErr
	}
	if f.streamMetrics == nil {
		f.streamMetrics = &fakeItemStream{}
	}
	return f.streamMetrics, nil
}

func (f *fakeMonoFSClient) QueryMetrics(_ context.Context, in *pb.QueryMetricsRequest, _ ...grpc.CallOption) (*pb.QueryMetricsResponse, error) {
	f.lastMetricsReq = in
	return f.queryMetricsResp, f.queryMetricsErr
}

func (f *fakeMonoFSClient) StreamQueryTraces(_ context.Context, in *pb.QueryTracesRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[pb.QueryResultItem], error) {
	f.lastTracesReq = in
	if f.streamTracesErr != nil {
		return nil, f.streamTracesErr
	}
	if f.streamTraces == nil {
		f.streamTraces = &fakeItemStream{}
	}
	return f.streamTraces, nil
}

func (f *fakeMonoFSClient) QueryTraces(_ context.Context, in *pb.QueryTracesRequest, _ ...grpc.CallOption) (*pb.QueryTracesResponse, error) {
	f.lastTracesReq = in
	return f.queryTracesResp, f.queryTracesErr
}

func (f *fakeMonoFSClient) StreamMetricSeries(_ context.Context, _ *pb.QueryMetricsRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[pb.MetricSeriesItem], error) {
	if f.seriesErr != nil {
		return nil, f.seriesErr
	}
	if f.seriesStream == nil {
		f.seriesStream = &fakeSeriesStream{}
	}
	return f.seriesStream, nil
}

func (f *fakeMonoFSClient) QueryDuckDBSQL(_ context.Context, in *pb.QueryDuckDBSQLRequest, _ ...grpc.CallOption) (*pb.QueryDuckDBSQLResponse, error) {
	f.lastDuckReq = in
	return f.duckResp, f.duckErr
}

func (f *fakeMonoFSClient) AggregateTelemetry(_ context.Context, in *pb.AggregateTelemetryRequest, _ ...grpc.CallOption) (*pb.AggregateTelemetryResponse, error) {
	f.lastAggReq = in
	return f.aggResp, f.aggErr
}

func sidecarTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newSidecarForTest(local DoctorBackend, client pb.MonoFSClient, fallback, proxyTraces bool) *sidecarBackend {
	return newSidecarBackend(local, client, sidecarTestLogger(), fallback, proxyTraces)
}

func encodeItems(t *testing.T, values ...any) []*pb.QueryResultItem {
	t.Helper()
	items := make([]*pb.QueryResultItem, 0, len(values))
	for _, value := range values {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		items = append(items, &pb.QueryResultItem{ItemJson: data})
	}
	return items
}

func TestSidecarStreamLogsTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	base := time.Unix(100, 0).UTC()
	local := &doctorStreamBackendStub{}
	client := &fakeMonoFSClient{streamLogs: &fakeItemStream{items: encodeItems(t,
		logengine.LogRecord{Timestamp: base, Service: "sidecar", RawMessage: "one"},
		logengine.LogRecord{Timestamp: base.Add(time.Second), Service: "sidecar", RawMessage: "two"},
	)}}
	backend := newSidecarForTest(local, client, false, false)

	var records []logengine.LogRecord
	if err := backend.StreamLogs(ctx, `{service="svc"}`, "svc", base, base.Add(time.Minute), 5, func(record logengine.LogRecord) error {
		records = append(records, record)
		return nil
	}); err != nil {
		t.Fatalf("StreamLogs: %v", err)
	}
	if len(records) != 2 || records[0].RawMessage != "one" {
		t.Fatalf("records = %+v", records)
	}
	if client.lastLogsReq == nil || client.lastLogsReq.Limit != 5 || client.lastLogsReq.FromUnixNano != base.UnixNano() {
		t.Fatalf("request = %+v", client.lastLogsReq)
	}

	// ItemsJson batches and empty/nil items are handled.
	client = &fakeMonoFSClient{streamLogs: &fakeItemStream{items: []*pb.QueryResultItem{
		nil,
		{},
		{ItemsJson: [][]byte{[]byte(`{"raw_message":"batched"}`), nil, {}}},
		{ItemJson: []byte(`{"raw_message":"single"}`)},
	}}}
	backend = newSidecarForTest(local, client, false, false)
	records = nil
	if err := backend.StreamLogs(ctx, "{}", "", time.Time{}, time.Time{}, 0, func(record logengine.LogRecord) error {
		records = append(records, record)
		return nil
	}); err != nil {
		t.Fatalf("batched StreamLogs: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("batched records = %+v", records)
	}

	// Malformed JSON and yield errors propagate.
	client = &fakeMonoFSClient{streamLogs: &fakeItemStream{items: []*pb.QueryResultItem{{ItemJson: []byte("not-json")}}}}
	backend = newSidecarForTest(local, client, false, false)
	if err := backend.StreamLogs(ctx, "{}", "", time.Time{}, time.Time{}, 0, func(logengine.LogRecord) error { return nil }); err == nil {
		t.Fatal("expected decode error")
	}
	client = &fakeMonoFSClient{streamLogs: &fakeItemStream{items: encodeItems(t, logengine.LogRecord{})}}
	backend = newSidecarForTest(local, client, false, false)
	if err := backend.StreamLogs(ctx, "{}", "", time.Time{}, time.Time{}, 0, func(logengine.LogRecord) error { return errors.New("stop") }); err == nil {
		t.Fatal("expected yield error")
	}
}

func TestSidecarLogFallbacksTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	base := time.Unix(200, 0).UTC()
	local := &doctorStreamBackendStub{logs: []logengine.LogRecord{{Timestamp: base, Service: "local"}}}

	// Unavailable without fallback returns the sidecar error.
	client := &fakeMonoFSClient{streamLogsErr: status.Error(codes.Unavailable, "down")}
	backend := newSidecarForTest(local, client, false, false)
	if err := backend.StreamLogs(ctx, "{}", "", time.Time{}, time.Time{}, 0, func(logengine.LogRecord) error { return nil }); err == nil {
		t.Fatal("expected unavailable error")
	}

	// Unavailable with fallback uses the local backend.
	backend = newSidecarForTest(local, client, true, false)
	var records []logengine.LogRecord
	if err := backend.StreamLogs(ctx, "{}", "", time.Time{}, time.Time{}, 0, func(record logengine.LogRecord) error {
		records = append(records, record)
		return nil
	}); err != nil || len(records) != 1 || records[0].Service != "local" {
		t.Fatalf("fallback records = %+v, %v", records, err)
	}

	// A non-retryable status is not downgraded.
	client = &fakeMonoFSClient{streamLogsErr: status.Error(codes.InvalidArgument, "bad")}
	backend = newSidecarForTest(local, client, true, false)
	if err := backend.StreamLogs(ctx, "{}", "", time.Time{}, time.Time{}, 0, func(logengine.LogRecord) error { return nil }); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("invalid argument error = %v", err)
	}

	// A mid-stream failure after sending records is returned, not retried.
	client = &fakeMonoFSClient{streamLogs: &fakeItemStream{
		items:   encodeItems(t, logengine.LogRecord{Service: "sidecar"}),
		recvErr: status.Error(codes.Unavailable, "mid"),
	}}
	backend = newSidecarForTest(local, client, true, false)
	sent := 0
	if err := backend.StreamLogs(ctx, "{}", "", time.Time{}, time.Time{}, 0, func(logengine.LogRecord) error {
		sent++
		return nil
	}); err == nil || sent != 1 {
		t.Fatalf("mid-stream sent=%d err=%v", sent, err)
	}
	if local.streamLogsCalls != 1 {
		t.Fatalf("local stream calls = %d", local.streamLogsCalls)
	}
}

func TestSidecarQueryLogsTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	base := time.Unix(300, 0).UTC()
	data, _ := json.Marshal([]logengine.LogRecord{{Timestamp: base, Service: "sidecar"}})

	client := &fakeMonoFSClient{queryLogsResp: &pb.QueryLogsResponse{ResultsJson: data}}
	backend := newSidecarForTest(&doctorStreamBackendStub{}, client, false, false)
	records, err := backend.QueryLogs(ctx, "{}", "svc", base, base.Add(time.Minute), 3)
	if err != nil || len(records) != 1 {
		t.Fatalf("QueryLogs = %+v, %v", records, err)
	}
	if client.lastLogsReq.Limit != 3 || client.lastLogsReq.Service != "svc" {
		t.Fatalf("request = %+v", client.lastLogsReq)
	}

	// Decode errors.
	client.queryLogsResp = &pb.QueryLogsResponse{ResultsJson: []byte("nope")}
	if _, err := backend.QueryLogs(ctx, "{}", "", time.Time{}, time.Time{}, 0); err == nil {
		t.Fatal("expected decode error")
	}

	// Fallback and non-retryable errors.
	local := &doctorStreamBackendStub{logs: []logengine.LogRecord{{Service: "local"}}}
	client = &fakeMonoFSClient{queryLogsErr: status.Error(codes.DeadlineExceeded, "slow")}
	backend = newSidecarForTest(local, client, true, false)
	records, err = backend.QueryLogs(ctx, "{}", "", time.Time{}, time.Time{}, 0)
	if err != nil || len(records) != 1 || records[0].Service != "local" {
		t.Fatalf("fallback = %+v, %v", records, err)
	}
	backend = newSidecarForTest(local, client, false, false)
	if _, err := backend.QueryLogs(ctx, "{}", "", time.Time{}, time.Time{}, 0); err == nil {
		t.Fatal("expected deadline error")
	}
}

func TestSidecarDuckDBSQLTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	result := logengine.DuckDBSQLResult{Dataset: "logs", RowCount: 2}
	data, _ := json.Marshal(result)
	client := &fakeMonoFSClient{duckResp: &pb.QueryDuckDBSQLResponse{ResultsJson: string(data)}}
	backend := newSidecarForTest(&doctorStreamBackendStub{}, client, false, false)

	out, err := backend.QueryDuckDBSQL(ctx, "logs", "select 1", time.Time{}, time.Time{}, 10, logengine.QueryScope{Restricted: true, Partitions: []string{"p1"}})
	if err != nil || out.RowCount != 2 {
		t.Fatalf("QueryDuckDBSQL = %+v, %v", out, err)
	}
	if !client.lastDuckReq.VisiblePartitionsSet || len(client.lastDuckReq.VisiblePartitions) != 1 {
		t.Fatalf("scope request = %+v", client.lastDuckReq)
	}

	client.duckResp = &pb.QueryDuckDBSQLResponse{ResultsJson: "{"}
	if _, err := backend.QueryDuckDBSQL(ctx, "logs", "select 1", time.Time{}, time.Time{}, 0, logengine.QueryScope{}); err == nil {
		t.Fatal("expected decode error")
	}

	local := &doctorStreamBackendStub{}
	// SQL overload/deadline must fast-fail instead of falling back to a local
	// DuckDB engine and amplifying saturation.
	client = &fakeMonoFSClient{duckErr: status.Error(codes.ResourceExhausted, "busy")}
	backend = newSidecarForTest(local, client, true, false)
	if _, err := backend.QueryDuckDBSQL(ctx, "logs", "select 1", time.Time{}, time.Time{}, 0, logengine.QueryScope{}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("resource exhausted error = %v, want ResourceExhausted without fallback", err)
	}
	// A genuinely unavailable sidecar still falls back when configured.
	client = &fakeMonoFSClient{duckErr: status.Error(codes.Unavailable, "restarting")}
	backend = newSidecarForTest(local, client, true, false)
	if _, err := backend.QueryDuckDBSQL(ctx, "logs", "select 1", time.Time{}, time.Time{}, 0, logengine.QueryScope{}); err != nil {
		t.Fatalf("unavailable fallback: %v", err)
	}
	backend = newSidecarForTest(local, client, false, false)
	if _, err := backend.QueryDuckDBSQL(ctx, "logs", "select 1", time.Time{}, time.Time{}, 0, logengine.QueryScope{}); err == nil {
		t.Fatal("expected duckdb error")
	}
}

func TestSidecarMetricsTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	base := time.Unix(400, 0).UTC()
	local := &doctorStreamBackendStub{metrics: []logengine.MetricRecord{{Service: "local"}}}

	client := &fakeMonoFSClient{streamMetrics: &fakeItemStream{items: encodeItems(t,
		logengine.MetricRecord{MetricName: "cpu", Value: 1},
		logengine.MetricRecord{MetricName: "cpu", Value: 2},
	)}}
	backend := newSidecarForTest(local, client, false, false)
	var metrics []logengine.MetricRecord
	if err := backend.StreamMetrics(ctx, logengine.MetricQuery{MetricName: "cpu", LabelMatchers: []logengine.MetricLabelMatcher{
		{Name: "env", Type: logengine.MetricMatchRegexp, Value: "prod"},
	}}, base, base.Add(time.Minute), func(record logengine.MetricRecord) error {
		metrics = append(metrics, record)
		return nil
	}); err != nil || len(metrics) != 2 {
		t.Fatalf("StreamMetrics = %+v, %v", metrics, err)
	}
	if client.lastMetricsReq == nil || len(client.lastMetricsReq.LabelMatchers) != 1 {
		t.Fatalf("metric request = %+v", client.lastMetricsReq)
	}

	// Decode and yield errors.
	client = &fakeMonoFSClient{streamMetrics: &fakeItemStream{items: []*pb.QueryResultItem{{ItemJson: []byte("bad")}}}}
	backend = newSidecarForTest(local, client, false, false)
	if err := backend.StreamMetrics(ctx, logengine.MetricQuery{}, time.Time{}, time.Time{}, func(logengine.MetricRecord) error { return nil }); err == nil {
		t.Fatal("expected metric decode error")
	}
	client = &fakeMonoFSClient{streamMetrics: &fakeItemStream{items: encodeItems(t, logengine.MetricRecord{})}}
	backend = newSidecarForTest(local, client, false, false)
	if err := backend.StreamMetrics(ctx, logengine.MetricQuery{}, time.Time{}, time.Time{}, func(logengine.MetricRecord) error { return errors.New("stop") }); err == nil {
		t.Fatal("expected metric yield error")
	}

	// Client error with fallback, and without.
	client = &fakeMonoFSClient{streamMetricsErr: status.Error(codes.Unimplemented, "no")}
	backend = newSidecarForTest(local, client, true, false)
	metrics = nil
	if err := backend.StreamMetrics(ctx, logengine.MetricQuery{}, time.Time{}, time.Time{}, func(record logengine.MetricRecord) error {
		metrics = append(metrics, record)
		return nil
	}); err != nil || len(metrics) != 1 {
		t.Fatalf("metric fallback = %+v, %v", metrics, err)
	}
	backend = newSidecarForTest(local, client, false, false)
	if err := backend.StreamMetrics(ctx, logengine.MetricQuery{}, time.Time{}, time.Time{}, func(logengine.MetricRecord) error { return nil }); err == nil {
		t.Fatal("expected metric unimplemented error")
	}

	// QueryMetrics success, decode error, fallback.
	respData, _ := json.Marshal([]logengine.MetricRecord{{MetricName: "sidecar"}})
	client = &fakeMonoFSClient{queryMetricsResp: &pb.QueryMetricsResponse{ResultsJson: respData}}
	backend = newSidecarForTest(local, client, false, false)
	if records, err := backend.QueryMetrics(ctx, logengine.MetricQuery{}, time.Time{}, time.Time{}); err != nil || len(records) != 1 {
		t.Fatalf("QueryMetrics = %+v, %v", records, err)
	}
	client.queryMetricsResp = &pb.QueryMetricsResponse{ResultsJson: []byte("bad")}
	if _, err := backend.QueryMetrics(ctx, logengine.MetricQuery{}, time.Time{}, time.Time{}); err == nil {
		t.Fatal("expected metric query decode error")
	}
	client = &fakeMonoFSClient{queryMetricsErr: status.Error(codes.Unavailable, "down")}
	backend = newSidecarForTest(local, client, true, false)
	if records, err := backend.QueryMetrics(ctx, logengine.MetricQuery{}, time.Time{}, time.Time{}); err != nil || len(records) != 1 {
		t.Fatalf("metric query fallback = %+v, %v", records, err)
	}
	backend = newSidecarForTest(local, client, false, false)
	if _, err := backend.QueryMetrics(ctx, logengine.MetricQuery{}, time.Time{}, time.Time{}); err == nil {
		t.Fatal("expected metric query error")
	}
}

func TestSidecarTracesTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	base := time.Unix(500, 0).UTC()
	local := &doctorStreamBackendStub{traces: []logengine.SpanRecord{{TraceID: "local"}}}

	// proxyTraces=false delegates to the local backend.
	client := &fakeMonoFSClient{}
	backend := newSidecarForTest(local, client, false, false)
	var spans []logengine.SpanRecord
	if err := backend.StreamTraces(ctx, "t", "svc", base, base.Add(time.Minute), 1, func(record logengine.SpanRecord) error {
		spans = append(spans, record)
		return nil
	}); err != nil || len(spans) != 1 || spans[0].TraceID != "local" {
		t.Fatalf("local traces = %+v, %v", spans, err)
	}
	if records, err := backend.QueryTraces(ctx, "t", "svc", base, base.Add(time.Minute), 1); err != nil || len(records) != 1 || records[0].TraceID != "local" {
		t.Fatalf("local query traces = %+v, %v", records, err)
	}

	// proxyTraces=true streams from the sidecar.
	client = &fakeMonoFSClient{streamTraces: &fakeItemStream{items: encodeItems(t, logengine.SpanRecord{TraceID: "sidecar"})}}
	backend = newSidecarForTest(local, client, false, true)
	spans = nil
	if err := backend.StreamTraces(ctx, "t", "svc", base, base.Add(time.Minute), 1, func(record logengine.SpanRecord) error {
		spans = append(spans, record)
		return nil
	}); err != nil || len(spans) != 1 || spans[0].TraceID != "sidecar" {
		t.Fatalf("sidecar traces = %+v, %v", spans, err)
	}
	if client.lastTracesReq == nil || client.lastTracesReq.TraceId != "t" {
		t.Fatalf("trace request = %+v", client.lastTracesReq)
	}

	// Decode and yield errors.
	client.streamTraces = &fakeItemStream{items: []*pb.QueryResultItem{{ItemJson: []byte("bad")}}}
	if err := backend.StreamTraces(ctx, "t", "", time.Time{}, time.Time{}, 0, func(logengine.SpanRecord) error { return nil }); err == nil {
		t.Fatal("expected trace decode error")
	}
	client.streamTraces = &fakeItemStream{items: encodeItems(t, logengine.SpanRecord{})}
	if err := backend.StreamTraces(ctx, "t", "", time.Time{}, time.Time{}, 0, func(logengine.SpanRecord) error { return errors.New("stop") }); err == nil {
		t.Fatal("expected trace yield error")
	}

	// Client errors with and without fallback, plus mid-stream.
	client = &fakeMonoFSClient{streamTracesErr: status.Error(codes.Unavailable, "down")}
	backend = newSidecarForTest(local, client, true, true)
	spans = nil
	if err := backend.StreamTraces(ctx, "t", "", time.Time{}, time.Time{}, 0, func(record logengine.SpanRecord) error {
		spans = append(spans, record)
		return nil
	}); err != nil || len(spans) != 1 {
		t.Fatalf("trace fallback = %+v, %v", spans, err)
	}
	backend = newSidecarForTest(local, client, false, true)
	if err := backend.StreamTraces(ctx, "t", "", time.Time{}, time.Time{}, 0, func(logengine.SpanRecord) error { return nil }); err == nil {
		t.Fatal("expected trace unavailable error")
	}
	client = &fakeMonoFSClient{streamTraces: &fakeItemStream{items: encodeItems(t, logengine.SpanRecord{}), recvErr: status.Error(codes.Unavailable, "mid")}}
	backend = newSidecarForTest(local, client, true, true)
	if err := backend.StreamTraces(ctx, "t", "", time.Time{}, time.Time{}, 0, func(logengine.SpanRecord) error { return nil }); err == nil {
		t.Fatal("expected mid-stream trace error")
	}

	// QueryTraces success, decode error and fallback.
	respData, _ := json.Marshal([]logengine.SpanRecord{{TraceID: "sidecar"}})
	client = &fakeMonoFSClient{queryTracesResp: &pb.QueryTracesResponse{ResultsJson: respData}}
	backend = newSidecarForTest(local, client, false, true)
	if records, err := backend.QueryTraces(ctx, "t", "", time.Time{}, time.Time{}, 0); err != nil || len(records) != 1 {
		t.Fatalf("QueryTraces = %+v, %v", records, err)
	}
	client.queryTracesResp = &pb.QueryTracesResponse{ResultsJson: []byte("bad")}
	if _, err := backend.QueryTraces(ctx, "t", "", time.Time{}, time.Time{}, 0); err == nil {
		t.Fatal("expected trace query decode error")
	}
	client = &fakeMonoFSClient{queryTracesErr: status.Error(codes.Unavailable, "down")}
	backend = newSidecarForTest(local, client, true, true)
	if records, err := backend.QueryTraces(ctx, "t", "", time.Time{}, time.Time{}, 0); err != nil || len(records) != 1 {
		t.Fatalf("trace query fallback = %+v, %v", records, err)
	}
	backend = newSidecarForTest(local, client, false, true)
	if _, err := backend.QueryTraces(ctx, "t", "", time.Time{}, time.Time{}, 0); err == nil {
		t.Fatal("expected trace query error")
	}
}

func TestSidecarMetricSeriesTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	client := &fakeMonoFSClient{seriesStream: &fakeSeriesStream{items: []*pb.MetricSeriesItem{
		{MetricName: "cpu", Service: "svc", Labels: map[string]string{"host": "a"}, MinTimeUnixNano: 10, MaxTimeUnixNano: 20},
		{MetricName: "mem", Service: "svc"},
	}}}
	backend := newSidecarForTest(&doctorStreamBackendStub{}, client, false, false)
	var series []logengine.MetricSeriesMeta
	if err := backend.StreamMetricSeries(ctx, logengine.MetricQuery{}, time.Time{}, time.Time{}, func(meta logengine.MetricSeriesMeta) error {
		series = append(series, meta)
		return nil
	}); err != nil || len(series) != 2 {
		t.Fatalf("StreamMetricSeries = %+v, %v", series, err)
	}
	if series[0].MetricName != "cpu" || series[0].MinTime.IsZero() {
		t.Fatalf("series = %+v", series[0])
	}

	// Client, receive and yield errors.
	client = &fakeMonoFSClient{seriesErr: errors.New("client down")}
	backend = newSidecarForTest(&doctorStreamBackendStub{}, client, false, false)
	if err := backend.StreamMetricSeries(ctx, logengine.MetricQuery{}, time.Time{}, time.Time{}, func(logengine.MetricSeriesMeta) error { return nil }); err == nil {
		t.Fatal("expected series client error")
	}
	client = &fakeMonoFSClient{seriesStream: &fakeSeriesStream{recvErr: errors.New("recv down")}}
	backend = newSidecarForTest(&doctorStreamBackendStub{}, client, false, false)
	if err := backend.StreamMetricSeries(ctx, logengine.MetricQuery{}, time.Time{}, time.Time{}, func(logengine.MetricSeriesMeta) error { return nil }); err == nil {
		t.Fatal("expected series receive error")
	}
	client = &fakeMonoFSClient{seriesStream: &fakeSeriesStream{items: []*pb.MetricSeriesItem{{MetricName: "cpu"}}}}
	backend = newSidecarForTest(&doctorStreamBackendStub{}, client, false, false)
	if err := backend.StreamMetricSeries(ctx, logengine.MetricQuery{}, time.Time{}, time.Time{}, func(logengine.MetricSeriesMeta) error { return errors.New("stop") }); err == nil {
		t.Fatal("expected series yield error")
	}
}

type discoveryBackend struct {
	*doctorStreamBackendStub
	services []string
	tags     []string
	values   []string
	err      error
}

func (d *discoveryBackend) DiscoverTraceServices(context.Context, time.Time, time.Time) ([]string, error) {
	return d.services, d.err
}
func (d *discoveryBackend) DiscoverTraceTags(context.Context, time.Time, time.Time) ([]string, error) {
	return d.tags, d.err
}
func (d *discoveryBackend) DiscoverTraceTagValues(context.Context, time.Time, time.Time, string) ([]string, error) {
	return d.values, d.err
}

func TestSidecarTraceDiscoveryTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// The plain stub does not implement discovery.
	backend := newSidecarForTest(&doctorStreamBackendStub{}, &fakeMonoFSClient{}, false, false)
	if _, err := backend.DiscoverTraceServices(ctx, time.Time{}, time.Time{}); err == nil {
		t.Fatal("expected unsupported services error")
	}
	if _, err := backend.DiscoverTraceTags(ctx, time.Time{}, time.Time{}); err == nil {
		t.Fatal("expected unsupported tags error")
	}
	if _, err := backend.DiscoverTraceTagValues(ctx, time.Time{}, time.Time{}, "tag"); err == nil {
		t.Fatal("expected unsupported tag values error")
	}

	local := &discoveryBackend{doctorStreamBackendStub: &doctorStreamBackendStub{}, services: []string{"a"}, tags: []string{"b"}, values: []string{"c"}}
	backend = newSidecarForTest(local, &fakeMonoFSClient{}, false, false)
	if services, err := backend.DiscoverTraceServices(ctx, time.Time{}, time.Time{}); err != nil || len(services) != 1 {
		t.Fatalf("services = %v, %v", services, err)
	}
	if tags, err := backend.DiscoverTraceTags(ctx, time.Time{}, time.Time{}); err != nil || len(tags) != 1 {
		t.Fatalf("tags = %v, %v", tags, err)
	}
	if values, err := backend.DiscoverTraceTagValues(ctx, time.Time{}, time.Time{}, "tag"); err != nil || len(values) != 1 {
		t.Fatalf("values = %v, %v", values, err)
	}
}

func TestSidecarAggregateTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rows := []logengine.AggregateRow{{Group: map[string]string{"service": "svc"}, Values: map[string]any{"count": json.Number("2")}}}
	rowsJSON, _ := json.Marshal(rows)
	client := &fakeMonoFSClient{aggResp: &pb.AggregateTelemetryResponse{RowsJson: rowsJSON}}
	local := &doctorStreamBackendStub{aggregateRows: []logengine.AggregateRow{{Values: map[string]any{"count": int64(1)}}}}
	backend := newSidecarForTest(local, client, false, false)

	query := logengine.AggregateQuery{
		Signal:  logengine.SignalLogs,
		Query:   "{}",
		From:    time.Unix(10, 0),
		To:      time.Unix(20, 0),
		Service: "svc",
		GroupBy: []string{"service"},
		Aggregates: []logengine.AggregateSpec{
			{Op: logengine.AggregateCount},
			{Op: logengine.AggregateSum, Field: "value"},
			{Op: logengine.AggregateMin, Field: "value"},
			{Op: logengine.AggregateMax, Field: "value"},
			{Op: logengine.AggregateOp("bogus")},
		},
		MetricQuery: logengine.MetricQuery{MetricName: "cpu", LabelMatchers: []logengine.MetricLabelMatcher{
			{Name: "env", Type: logengine.MetricMatchNotRegexp, Value: "dev"},
		}},
		Limit: 5,
	}
	result, err := backend.Aggregate(ctx, query)
	if err != nil || len(result) != 1 {
		t.Fatalf("Aggregate = %+v, %v", result, err)
	}
	if client.lastAggReq == nil || client.lastAggReq.Limit != 5 || len(client.lastAggReq.Aggregates) != 5 {
		t.Fatalf("aggregate request = %+v", client.lastAggReq)
	}
	if client.lastAggReq.Aggregates[4].Op != pb.AggregateOp_AGGREGATE_OP_UNSPECIFIED {
		t.Fatalf("unknown op = %v", client.lastAggReq.Aggregates[4].Op)
	}
	if client.lastAggReq.LabelMatchers[0].Type != pb.MetricLabelMatcherType_METRIC_LABEL_MATCHER_TYPE_NOT_REGEXP {
		t.Fatalf("matcher type = %v", client.lastAggReq.LabelMatchers[0].Type)
	}

	// Empty rows return nil.
	client.aggResp = &pb.AggregateTelemetryResponse{}
	if result, err := backend.Aggregate(ctx, query); err != nil || result != nil {
		t.Fatalf("empty aggregate = %v, %v", result, err)
	}
	// Decode errors.
	client.aggResp = &pb.AggregateTelemetryResponse{RowsJson: []byte("{")}
	if _, err := backend.Aggregate(ctx, query); err == nil {
		t.Fatal("expected aggregate decode error")
	}
	// Fallback and error.
	client = &fakeMonoFSClient{aggErr: status.Error(codes.Unavailable, "down")}
	backend = newSidecarForTest(local, client, true, false)
	if result, err := backend.Aggregate(ctx, query); err != nil || len(result) != 1 {
		t.Fatalf("aggregate fallback = %+v, %v", result, err)
	}
	backend = newSidecarForTest(local, client, false, false)
	if _, err := backend.Aggregate(ctx, query); err == nil {
		t.Fatal("expected aggregate error")
	}
	// Trace aggregation with proxyTraces=false stays local.
	traceQuery := query
	traceQuery.Signal = logengine.SignalTraces
	if result, err := backend.Aggregate(ctx, traceQuery); err != nil || len(result) != 1 {
		t.Fatalf("local trace aggregate = %+v, %v", result, err)
	}

	// Scope propagation.
	scoped := logengine.WithQueryScope(ctx, logengine.QueryScope{Restricted: true, Partitions: []string{"p1", "p2"}})
	if result, err := backend.Aggregate(scoped, query); err != nil {
		_ = result
	}
	if !client.lastAggReq.VisiblePartitionsSet || len(client.lastAggReq.VisiblePartitions) != 2 {
		t.Fatalf("aggregate scope = %+v", client.lastAggReq)
	}
}

func TestSidecarScopeAndHelpersTierA(t *testing.T) {
	t.Parallel()

	// Restricted log/trace scopes are propagated to requests.
	logCtx := logengine.WithQueryScope(context.Background(), logengine.QueryScope{Restricted: true, Partitions: []string{"p1"}})
	logReq := &pb.QueryLogsRequest{}
	applyLogScope(logCtx, logReq)
	if !logReq.VisiblePartitionsSet || len(logReq.VisiblePartitions) != 1 {
		t.Fatalf("log scope = %+v", logReq)
	}
	unrestrictedLog := &pb.QueryLogsRequest{}
	applyLogScope(context.Background(), unrestrictedLog)
	if unrestrictedLog.VisiblePartitionsSet {
		t.Fatal("unrestricted log scope set")
	}
	traceReq := &pb.QueryTracesRequest{}
	applyTraceScope(logCtx, traceReq)
	if !traceReq.VisiblePartitionsSet {
		t.Fatal("trace scope not set")
	}

	// Matcher type mapping covers every enum.
	cases := map[logengine.MetricMatchType]pb.MetricLabelMatcherType{
		logengine.MetricMatchNotEqual:  pb.MetricLabelMatcherType_METRIC_LABEL_MATCHER_TYPE_NOT_EQUAL,
		logengine.MetricMatchRegexp:    pb.MetricLabelMatcherType_METRIC_LABEL_MATCHER_TYPE_REGEXP,
		logengine.MetricMatchNotRegexp: pb.MetricLabelMatcherType_METRIC_LABEL_MATCHER_TYPE_NOT_REGEXP,
		logengine.MetricMatchEqual:     pb.MetricLabelMatcherType_METRIC_LABEL_MATCHER_TYPE_EQUAL,
	}
	for input, want := range cases {
		if got := metricMatcherTypePB(input); got != want {
			t.Fatalf("metricMatcherTypePB(%q) = %v", input, got)
		}
	}

	if unixNanoOrZero(time.Time{}) != 0 {
		t.Fatal("zero time must map to zero")
	}
	if unixNanoOrZero(time.Unix(0, 5)) != 5 {
		t.Fatal("nonzero time mismatch")
	}

	// forEachSidecarItem handles nil, empty and multiple payloads.
	if err := forEachSidecarItem(nil, func([]byte) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := forEachSidecarItem(&pb.QueryResultItem{}, func([]byte) error { return nil }); err != nil {
		t.Fatal(err)
	}
	seen := 0
	if err := forEachSidecarItem(&pb.QueryResultItem{ItemsJson: [][]byte{[]byte("a"), nil, []byte("b")}}, func([]byte) error {
		seen++
		return nil
	}); err != nil || seen != 2 {
		t.Fatalf("items seen = %d, %v", seen, err)
	}
	if err := forEachSidecarItem(&pb.QueryResultItem{ItemsJson: [][]byte{[]byte("a")}}, func([]byte) error { return errors.New("stop") }); err == nil {
		t.Fatal("expected item callback error")
	}

	// shouldFallbackSidecar only retries transient statuses.
	for _, code := range []codes.Code{codes.Unavailable, codes.DeadlineExceeded, codes.ResourceExhausted, codes.Unimplemented} {
		if !shouldFallbackSidecar(status.Error(code, "x")) {
			t.Fatalf("status %v should fall back", code)
		}
	}
	if shouldFallbackSidecar(status.Error(codes.InvalidArgument, "x")) {
		t.Fatal("invalid argument should not fall back")
	}
	if shouldFallbackSidecar(errors.New("plain")) {
		t.Fatal("plain errors should not fall back")
	}
}
