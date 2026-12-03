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

type fakeQueryResultServer struct {
	grpc.ServerStream
	ctx     context.Context
	items   []*pb.QueryResultItem
	sendErr error
}

func (s *fakeQueryResultServer) Send(item *pb.QueryResultItem) error {
	if s.sendErr != nil {
		return s.sendErr
	}
	s.items = append(s.items, item)
	return nil
}
func (s *fakeQueryResultServer) Context() context.Context {
	if s.ctx == nil {
		return context.Background()
	}
	return s.ctx
}

type fakeMetricSeriesServer struct {
	grpc.ServerStream
	ctx     context.Context
	items   []*pb.MetricSeriesItem
	sendErr error
}

func (s *fakeMetricSeriesServer) Send(item *pb.MetricSeriesItem) error {
	if s.sendErr != nil {
		return s.sendErr
	}
	s.items = append(s.items, item)
	return nil
}
func (s *fakeMetricSeriesServer) Context() context.Context {
	if s.ctx == nil {
		return context.Background()
	}
	return s.ctx
}

type queryBackendStub struct {
	doctorStreamBackendStub
	duckResult    logengine.DuckDBSQLResult
	duckErr       error
	partialResult logengine.DuckDBSQLResult
	partialErr    error
	ingestErr     error
	aggregateErr  error
	streamErr     error
	queryErr      error
	seriesErr     error
}

func (s *queryBackendStub) QueryDuckDBSQL(context.Context, string, string, time.Time, time.Time, int, logengine.QueryScope) (logengine.DuckDBSQLResult, error) {
	return s.duckResult, s.duckErr
}
func (s *queryBackendStub) QueryPartial(context.Context, string, string, time.Time, time.Time, int, logengine.QueryScope) (logengine.DuckDBSQLResult, error) {
	return s.partialResult, s.partialErr
}
func (s *queryBackendStub) IngestLogs(context.Context, string, []logengine.LogRecord) error {
	return s.ingestErr
}
func (s *queryBackendStub) IngestMetrics(context.Context, string, []logengine.MetricRecord) error {
	return s.ingestErr
}
func (s *queryBackendStub) IngestTraces(context.Context, string, []logengine.SpanRecord) error {
	return s.ingestErr
}
func (s *queryBackendStub) StreamLogs(_ context.Context, _ string, _ string, _ time.Time, _ time.Time, _ int, yield func(logengine.LogRecord) error) error {
	if s.streamErr != nil {
		return s.streamErr
	}
	return yield(logengine.LogRecord{Service: "svc"})
}
func (s *queryBackendStub) StreamMetrics(_ context.Context, _ logengine.MetricQuery, _ time.Time, _ time.Time, yield func(logengine.MetricRecord) error) error {
	if s.streamErr != nil {
		return s.streamErr
	}
	return yield(logengine.MetricRecord{MetricName: "cpu"})
}
func (s *queryBackendStub) StreamMetricSeries(_ context.Context, _ logengine.MetricQuery, _ time.Time, _ time.Time, yield func(logengine.MetricSeriesMeta) error) error {
	if s.seriesErr != nil {
		return s.seriesErr
	}
	return yield(logengine.MetricSeriesMeta{MetricName: "cpu"})
}
func (s *queryBackendStub) StreamTraces(_ context.Context, _ string, _ string, _ time.Time, _ time.Time, _ int, yield func(logengine.SpanRecord) error) error {
	if s.streamErr != nil {
		return s.streamErr
	}
	return yield(logengine.SpanRecord{TraceID: "t"})
}
func (s *queryBackendStub) Aggregate(ctx context.Context, query logengine.AggregateQuery) ([]logengine.AggregateRow, error) {
	if s.aggregateErr != nil {
		return nil, s.aggregateErr
	}
	return s.doctorStreamBackendStub.Aggregate(ctx, query)
}
func (s *queryBackendStub) QueryLogs(context.Context, string, string, time.Time, time.Time, int) ([]logengine.LogRecord, error) {
	return []logengine.LogRecord{{Service: "svc"}}, s.queryErr
}
func (s *queryBackendStub) QueryMetrics(context.Context, logengine.MetricQuery, time.Time, time.Time) ([]logengine.MetricRecord, error) {
	return []logengine.MetricRecord{{MetricName: "cpu"}}, s.queryErr
}
func (s *queryBackendStub) QueryTraces(context.Context, string, string, time.Time, time.Time, int) ([]logengine.SpanRecord, error) {
	return []logengine.SpanRecord{{TraceID: "t"}}, s.queryErr
}

func protocolTestServer(backend DoctorBackend) *Server {
	return &Server{
		logEngine:     backend,
		internalToken: "secret",
		logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func TestStreamQueryLogsProtocolTierA(t *testing.T) {
	t.Parallel()

	// Missing backend.
	server := &Server{}
	stream := &fakeQueryResultServer{}
	if err := server.StreamQueryLogs(&pb.QueryLogsRequest{Query: "{}"}, stream); status.Code(err) != codes.Unavailable {
		t.Fatalf("missing backend = %v", err)
	}

	backend := &queryBackendStub{}
	server = protocolTestServer(backend)
	stream = &fakeQueryResultServer{}
	if err := server.StreamQueryLogs(&pb.QueryLogsRequest{
		Query:                "{}",
		Service:              "svc",
		FromUnixNano:         10,
		ToUnixNano:           20,
		Limit:                1,
		VisiblePartitionsSet: true,
		VisiblePartitions:    []string{"p1"},
	}, stream); err != nil {
		t.Fatal(err)
	}
	if len(stream.items) != 1 {
		t.Fatalf("items = %d", len(stream.items))
	}
	var record logengine.LogRecord
	if err := json.Unmarshal(stream.items[0].GetItemJson(), &record); err != nil || record.Service != "svc" {
		t.Fatalf("record = %+v, %v", record, err)
	}

	// Batched streaming groups records and flushes on close.
	stream = &fakeQueryResultServer{}
	if err := server.StreamQueryLogs(&pb.QueryLogsRequest{Query: "{}", BatchSize: 4}, stream); err != nil {
		t.Fatal(err)
	}
	if len(stream.items) != 1 || len(stream.items[0].GetItemsJson()) != 1 {
		t.Fatalf("batched items = %+v", stream.items)
	}

	// An oversized record is sent alone after flushing the pending batch.
	big := &doctorStreamBackendStub{logs: []logengine.LogRecord{
		{RawMessage: "small"},
		{RawMessage: string(make([]byte, maxQueryResultBatchBytes+10))},
	}}
	server = protocolTestServer(big)
	stream = &fakeQueryResultServer{}
	if err := server.StreamQueryLogs(&pb.QueryLogsRequest{Query: "{}", BatchSize: 10}, stream); err != nil {
		t.Fatal(err)
	}
	if len(stream.items) != 2 {
		t.Fatalf("oversize items = %d", len(stream.items))
	}

	// Backend budget errors map to ResourceExhausted.
	server = protocolTestServer(&queryBackendStub{streamErr: logengine.ErrQueryTooBroad})
	if err := server.StreamQueryLogs(&pb.QueryLogsRequest{Query: "{}"}, &fakeQueryResultServer{}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("budget error = %v", err)
	}

	// Send failures propagate.
	server = protocolTestServer(&queryBackendStub{})
	if err := server.StreamQueryLogs(&pb.QueryLogsRequest{Query: "{}"}, &fakeQueryResultServer{sendErr: errors.New("send down")}); err == nil {
		t.Fatal("expected send error")
	}
	// Batcher flush failure propagates too.
	if err := server.StreamQueryLogs(&pb.QueryLogsRequest{Query: "{}", BatchSize: 1}, &fakeQueryResultServer{sendErr: errors.New("send down")}); err == nil {
		t.Fatal("expected batch send error")
	}
}

func TestStreamQueryMetricsAndTracesProtocolTierA(t *testing.T) {
	t.Parallel()

	server := protocolTestServer(&queryBackendStub{})
	stream := &fakeQueryResultServer{}
	if err := server.StreamQueryMetrics(&pb.QueryMetricsRequest{
		MetricName:           "cpu",
		Service:              "svc",
		VisiblePartitionsSet: true,
		VisiblePartitions:    []string{"p1"},
		LabelMatchers:        []*pb.MetricLabelMatcher{{Name: "env", Type: pb.MetricLabelMatcherType_METRIC_LABEL_MATCHER_TYPE_REGEXP, Value: "prod"}, nil},
	}, stream); err != nil {
		t.Fatal(err)
	}
	if len(stream.items) != 1 {
		t.Fatalf("metric items = %d", len(stream.items))
	}

	// Batched metrics.
	stream = &fakeQueryResultServer{}
	if err := server.StreamQueryMetrics(&pb.QueryMetricsRequest{BatchSize: 1}, stream); err != nil {
		t.Fatal(err)
	}
	if len(stream.items) != 1 || len(stream.items[0].GetItemsJson()) != 1 {
		t.Fatalf("batched metric items = %+v", stream.items)
	}
	if err := server.StreamQueryMetrics(&pb.QueryMetricsRequest{}, &fakeQueryResultServer{sendErr: errors.New("down")}); err == nil {
		t.Fatal("expected metric send error")
	}

	// Traces with scope, batch and discovery.
	stream = &fakeQueryResultServer{}
	if err := server.StreamQueryTraces(&pb.QueryTracesRequest{
		TraceId:              "t",
		VisiblePartitionsSet: true,
		VisiblePartitions:    []string{"p1"},
	}, stream); err != nil {
		t.Fatal(err)
	}
	if len(stream.items) != 1 {
		t.Fatalf("trace items = %d", len(stream.items))
	}
	stream = &fakeQueryResultServer{}
	if err := server.StreamQueryTraces(&pb.QueryTracesRequest{BatchSize: 1}, stream); err != nil {
		t.Fatal(err)
	}
	if len(stream.items) != 1 {
		t.Fatalf("batched trace items = %d", len(stream.items))
	}
	if err := server.StreamQueryTraces(&pb.QueryTracesRequest{}, &fakeQueryResultServer{sendErr: errors.New("down")}); err == nil {
		t.Fatal("expected trace send error")
	}

	// Discovery modes.
	discovery := &discoveryBackend{doctorStreamBackendStub: &doctorStreamBackendStub{}, services: []string{"svc"}, tags: []string{"http.method"}, values: []string{"GET"}}
	server = protocolTestServer(discovery)
	cases := map[string]int{"services": 1, "tags": 1, "tag_values": 1}
	for mode, want := range cases {
		stream = &fakeQueryResultServer{}
		if err := server.StreamQueryTraces(&pb.QueryTracesRequest{Discovery: mode, DiscoveryTag: "http.method"}, stream); err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		if len(stream.items) != want {
			t.Fatalf("%s items = %d", mode, len(stream.items))
		}
	}
	// Unsupported backend, unknown mode, backend error and send error.
	server = protocolTestServer(&queryBackendStub{})
	if err := server.StreamQueryTraces(&pb.QueryTracesRequest{Discovery: "services"}, &fakeQueryResultServer{}); status.Code(err) != codes.Unimplemented {
		t.Fatalf("unsupported discovery = %v", err)
	}
	server = protocolTestServer(discovery)
	if err := server.StreamQueryTraces(&pb.QueryTracesRequest{Discovery: "bogus"}, &fakeQueryResultServer{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("unknown discovery = %v", err)
	}
	discovery.err = errors.New("discovery down")
	if err := server.StreamQueryTraces(&pb.QueryTracesRequest{Discovery: "services"}, &fakeQueryResultServer{}); status.Code(err) != codes.Internal {
		t.Fatalf("discovery error = %v", err)
	}
	discovery.err = nil
	if err := server.StreamQueryTraces(&pb.QueryTracesRequest{Discovery: "services"}, &fakeQueryResultServer{sendErr: errors.New("down")}); err == nil {
		t.Fatal("expected discovery send error")
	}
}

func TestStreamMetricSeriesProtocolTierA(t *testing.T) {
	t.Parallel()

	server := protocolTestServer(&queryBackendStub{})
	stream := &fakeMetricSeriesServer{}
	if err := server.StreamMetricSeries(&pb.QueryMetricsRequest{
		MetricName:           "cpu",
		VisiblePartitionsSet: true,
		VisiblePartitions:    []string{"p1"},
	}, stream); err != nil {
		t.Fatal(err)
	}
	if len(stream.items) != 1 || stream.items[0].GetMetricName() != "cpu" {
		t.Fatalf("series items = %+v", stream.items)
	}

	// Limit and generic errors.
	server = protocolTestServer(&queryBackendStub{seriesErr: logengine.ErrMetricSeriesLimit})
	if err := server.StreamMetricSeries(&pb.QueryMetricsRequest{}, &fakeMetricSeriesServer{}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("series limit = %v", err)
	}
	server = protocolTestServer(&queryBackendStub{seriesErr: errors.New("boom")})
	if err := server.StreamMetricSeries(&pb.QueryMetricsRequest{}, &fakeMetricSeriesServer{}); status.Code(err) != codes.Internal {
		t.Fatalf("series error = %v", err)
	}
	server = &Server{}
	if err := server.StreamMetricSeries(&pb.QueryMetricsRequest{}, &fakeMetricSeriesServer{}); status.Code(err) != codes.Unavailable {
		t.Fatalf("missing backend = %v", err)
	}
	server = protocolTestServer(&queryBackendStub{})
	if err := server.StreamMetricSeries(&pb.QueryMetricsRequest{}, &fakeMetricSeriesServer{sendErr: errors.New("down")}); err == nil {
		t.Fatal("expected series send error")
	}
}

func TestQueryUnaryProtocolTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	server := protocolTestServer(&queryBackendStub{})

	if resp, err := server.QueryLogs(ctx, &pb.QueryLogsRequest{
		Query:                "{}",
		VisiblePartitionsSet: true,
		VisiblePartitions:    []string{"p1"},
	}); err != nil || len(resp.GetResultsJson()) == 0 {
		t.Fatalf("QueryLogs = %+v, %v", resp, err)
	}
	if resp, err := server.QueryMetrics(ctx, &pb.QueryMetricsRequest{
		MetricName:           "cpu",
		VisiblePartitionsSet: true,
		VisiblePartitions:    []string{"p1"},
		LabelMatchers:        []*pb.MetricLabelMatcher{{Name: "env", Type: pb.MetricLabelMatcherType_METRIC_LABEL_MATCHER_TYPE_NOT_EQUAL, Value: "dev"}},
	}); err != nil || len(resp.GetResultsJson()) == 0 {
		t.Fatalf("QueryMetrics = %+v, %v", resp, err)
	}
	if resp, err := server.QueryTraces(ctx, &pb.QueryTracesRequest{
		TraceId:              "t",
		VisiblePartitionsSet: true,
		VisiblePartitions:    []string{"p1"},
	}); err != nil || len(resp.GetResultsJson()) == 0 {
		t.Fatalf("QueryTraces = %+v, %v", resp, err)
	}

	// Errors map through telemetryQueryError.
	failing := &queryBackendStub{queryErr: logengine.ErrQueryTooBroad}
	server = protocolTestServer(failing)
	if _, err := server.QueryLogs(ctx, &pb.QueryLogsRequest{}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("QueryLogs error = %v", err)
	}
	if _, err := server.QueryMetrics(ctx, &pb.QueryMetricsRequest{}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("QueryMetrics error = %v", err)
	}
	if _, err := server.QueryTraces(ctx, &pb.QueryTracesRequest{}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("QueryTraces error = %v", err)
	}

	// Missing backend.
	empty := &Server{}
	if _, err := empty.QueryLogs(ctx, &pb.QueryLogsRequest{}); status.Code(err) != codes.Unavailable {
		t.Fatalf("empty QueryLogs = %v", err)
	}
	if _, err := empty.QueryMetrics(ctx, &pb.QueryMetricsRequest{}); status.Code(err) != codes.Unavailable {
		t.Fatalf("empty QueryMetrics = %v", err)
	}
	if _, err := empty.QueryTraces(ctx, &pb.QueryTracesRequest{}); status.Code(err) != codes.Unavailable {
		t.Fatalf("empty QueryTraces = %v", err)
	}
}

func TestQueryDuckDBAndPartialProtocolTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Disabled without an internal token.
	server := &Server{logEngine: &queryBackendStub{}}
	if _, err := server.QueryDuckDBSQL(ctx, &pb.QueryDuckDBSQLRequest{}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("disabled SQL = %v", err)
	}
	if _, err := server.QueryPartial(ctx, &pb.QueryPartialRequest{}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("disabled partial = %v", err)
	}

	server = protocolTestServer(&queryBackendStub{duckResult: logengine.DuckDBSQLResult{Dataset: "logs", RowCount: 1}, partialResult: logengine.DuckDBSQLResult{Dataset: "logs", RowCount: 2}})
	internal := contextWithInternalCall(ctx)
	if resp, err := server.QueryDuckDBSQL(internal, &pb.QueryDuckDBSQLRequest{
		Dataset:              "logs",
		Query:                "select 1",
		VisiblePartitionsSet: true,
		VisiblePartitions:    []string{"p1"},
	}); err != nil || resp.GetResultsJson() == "" {
		t.Fatalf("QueryDuckDBSQL = %+v, %v", resp, err)
	}
	if resp, err := server.QueryPartial(internal, &pb.QueryPartialRequest{
		Dataset:              "logs",
		Sql:                  "select 1",
		VisiblePartitionsSet: true,
		VisiblePartitions:    []string{"p1"},
	}); err != nil || resp.GetResultsJson() == "" {
		t.Fatalf("QueryPartial = %+v, %v", resp, err)
	}

	// Truncated partial results are rejected.
	server = protocolTestServer(&queryBackendStub{partialResult: logengine.DuckDBSQLResult{Truncated: true}})
	if _, err := server.QueryPartial(internal, &pb.QueryPartialRequest{Dataset: "logs"}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("truncated partial = %v", err)
	}

	// DuckDB unavailable and generic errors.
	for _, tc := range []struct {
		err  error
		code codes.Code
	}{
		{logengine.ErrDuckDBUnavailable, codes.FailedPrecondition},
		{errors.New("boom"), codes.Internal},
	} {
		server = protocolTestServer(&queryBackendStub{duckErr: tc.err, partialErr: tc.err})
		if _, err := server.QueryDuckDBSQL(internal, &pb.QueryDuckDBSQLRequest{Dataset: "logs"}); status.Code(err) != tc.code {
			t.Fatalf("duck sql code for %v = %v", tc.err, err)
		}
		if _, err := server.QueryPartial(internal, &pb.QueryPartialRequest{Dataset: "logs"}); status.Code(err) != tc.code {
			t.Fatalf("partial code for %v = %v", tc.err, err)
		}
	}

	// Missing backend after the SQL gate.
	empty := &Server{internalToken: "secret"}
	if _, err := empty.QueryDuckDBSQL(internal, &pb.QueryDuckDBSQLRequest{}); status.Code(err) != codes.Unavailable {
		t.Fatalf("empty duck sql = %v", err)
	}
	if _, err := empty.QueryPartial(internal, &pb.QueryPartialRequest{}); status.Code(err) != codes.Unavailable {
		t.Fatalf("empty partial = %v", err)
	}
}

func TestIngestProtocolTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	server := protocolTestServer(&queryBackendStub{})

	if resp, err := server.IngestLogs(ctx, &pb.IngestLogsRequest{ChunkId: "c", Logs: []*pb.LogEntry{{TimestampUnixNano: 1}}}); err != nil || !resp.GetOk() {
		t.Fatalf("IngestLogs = %+v, %v", resp, err)
	}
	if resp, err := server.IngestMetrics(ctx, &pb.IngestMetricsRequest{ChunkId: "c", Metrics: []*pb.MetricEntry{{TimestampUnixNano: 1}}}); err != nil || !resp.GetOk() {
		t.Fatalf("IngestMetrics = %+v, %v", resp, err)
	}
	if resp, err := server.IngestTraces(ctx, &pb.IngestTracesRequest{ChunkId: "c", Spans: []*pb.SpanEntry{{StartUnixNano: 1}}}); err != nil || !resp.GetOk() {
		t.Fatalf("IngestTraces = %+v, %v", resp, err)
	}

	failing := protocolTestServer(&queryBackendStub{ingestErr: errors.New("boom")})
	if _, err := failing.IngestLogs(ctx, &pb.IngestLogsRequest{}); status.Code(err) != codes.Internal {
		t.Fatalf("failing logs = %v", err)
	}
	if _, err := failing.IngestMetrics(ctx, &pb.IngestMetricsRequest{}); status.Code(err) != codes.Internal {
		t.Fatalf("failing metrics = %v", err)
	}
	if _, err := failing.IngestTraces(ctx, &pb.IngestTracesRequest{}); status.Code(err) != codes.Internal {
		t.Fatalf("failing traces = %v", err)
	}

	empty := &Server{}
	if _, err := empty.IngestLogs(ctx, &pb.IngestLogsRequest{}); status.Code(err) != codes.Unavailable {
		t.Fatalf("empty logs = %v", err)
	}
	if _, err := empty.IngestMetrics(ctx, &pb.IngestMetricsRequest{}); status.Code(err) != codes.Unavailable {
		t.Fatalf("empty metrics = %v", err)
	}
	if _, err := empty.IngestTraces(ctx, &pb.IngestTracesRequest{}); status.Code(err) != codes.Unavailable {
		t.Fatalf("empty traces = %v", err)
	}
}

func TestMetricMatcherConversionTierA(t *testing.T) {
	t.Parallel()

	if got := protoMetricMatchers(nil); got != nil {
		t.Fatalf("nil matchers = %+v", got)
	}
	got := protoMetricMatchers([]*pb.MetricLabelMatcher{
		nil,
		{Name: "a", Type: pb.MetricLabelMatcherType_METRIC_LABEL_MATCHER_TYPE_NOT_EQUAL, Value: "1"},
		{Name: "b", Type: pb.MetricLabelMatcherType_METRIC_LABEL_MATCHER_TYPE_REGEXP, Value: "2"},
		{Name: "c", Type: pb.MetricLabelMatcherType_METRIC_LABEL_MATCHER_TYPE_NOT_REGEXP, Value: "3"},
		{Name: "d", Type: pb.MetricLabelMatcherType_METRIC_LABEL_MATCHER_TYPE_EQUAL, Value: "4"},
	})
	if len(got) != 4 {
		t.Fatalf("matchers = %+v", got)
	}
	want := []logengine.MetricMatchType{
		logengine.MetricMatchNotEqual,
		logengine.MetricMatchRegexp,
		logengine.MetricMatchNotRegexp,
		logengine.MetricMatchEqual,
	}
	for i, matcher := range got {
		if matcher.Type != want[i] {
			t.Fatalf("matcher %d type = %v", i, matcher.Type)
		}
	}
	// Unknown enum defaults to equality.
	if got := protoMetricMatcherType(pb.MetricLabelMatcherType(99)); got != logengine.MetricMatchEqual {
		t.Fatalf("unknown type = %v", got)
	}

	// streamQueryResult marshal errors surface as Internal.
	err := streamQueryResult(make(chan int), func(*pb.QueryResultItem) error { return nil }, "test")
	if status.Code(err) != codes.Internal {
		t.Fatalf("marshal error = %v", err)
	}
}

func TestQueryResultBatcherTierA(t *testing.T) {
	t.Parallel()

	// Clamp helpers.
	b := newQueryResultBatcher(func(*pb.QueryResultItem) error { return nil }, 0)
	if b.batchSize != 1 {
		t.Fatalf("batch size = %d", b.batchSize)
	}
	b = newQueryResultBatcher(func(*pb.QueryResultItem) error { return nil }, maxQueryResultBatchItems+10)
	if b.batchSize != maxQueryResultBatchItems {
		t.Fatalf("clamped batch size = %d", b.batchSize)
	}
	if err := b.add(make(chan int)); err == nil {
		t.Fatal("expected marshal error")
	}
	// An empty flush is a no-op.
	if err := b.flush(); err != nil {
		t.Fatal(err)
	}
}
