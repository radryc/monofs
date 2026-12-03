package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/storage/logengine"
	"github.com/radryc/monofs/internal/transport"
	"github.com/radryc/monofs/pkg/audit"
	"github.com/radryc/monofs/pkg/authz"
	"github.com/radryc/monofs/pkg/authz/policy"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type statsBackend struct {
	doctorStreamBackendStub
	stats      logengine.LogEngineStats
	statsErr   error
	duck       logengine.DuckDBStats
	compaction logengine.CompactionStats
	click      logengine.ClickHouseStats
}

func (s *statsBackend) Stats(context.Context) (logengine.LogEngineStats, error) {
	return s.stats, s.statsErr
}
func (s *statsBackend) DuckDBStats() logengine.DuckDBStats { return s.duck }
func (s *statsBackend) CompactionStats() logengine.CompactionStats {
	return s.compaction
}
func (s *statsBackend) ClickHouseStats(context.Context) logengine.ClickHouseStats {
	return s.click
}

func TestDoctorProtoStatsTierA(t *testing.T) {
	t.Parallel()

	// No backend.
	server := &Server{}
	stats := server.logEngineProtoStats(context.Background())
	if stats.Enabled {
		t.Fatalf("nil backend stats = %+v", stats)
	}

	// Backend error reports enabled with zero counters.
	server = &Server{logEngine: &statsBackend{statsErr: errors.New("stats down")}}
	stats = server.logEngineProtoStats(context.Background())
	if !stats.Enabled || stats.LogChunks != 0 {
		t.Fatalf("error backend stats = %+v", stats)
	}

	// Full optional interface set.
	measured := time.Unix(123, 0)
	server = &Server{logEngine: &statsBackend{
		stats: logengine.LogEngineStats{
			LogChunks: 1, MetricChunks: 2, TraceChunks: 3,
			LogBuckets: 4, MetricBuckets: 5, TraceBuckets: 6,
			LogCompactedBuckets: 7, MetricCompactedBuckets: 8, TraceCompactedBuckets: 9,
		},
		duck: logengine.DuckDBStats{Enabled: true, Memory: "2GB", Threads: 4, Queries: 5, Errors: 6, TempDir: "/tmp", Fallbacks: 7},
		compaction: logengine.CompactionStats{
			Runs: 1, InputChunks: 2, OutputChunks: 3, DeletedChunks: 4, Records: 5, Running: true,
			TargetBytes: 6, RetentionRuns: 7, RetentionDeletedChunks: 8, RetentionRewrittenChunks: 9,
			RetentionDroppedRows: 10, LastRetentionDeleted: 11, LastRetentionRewritten: 12,
			LastRetentionDroppedRows: 13, LastRun: measured, LastRetentionRun: measured,
		},
		click: logengine.ClickHouseStats{Enabled: true, Healthy: true, Version: "1", URL: "http://ch", Database: "db", Tenant: "t", Measured: measured},
	}}
	stats = server.logEngineProtoStats(context.Background())
	if stats.LogChunks != 1 || stats.TraceBuckets != 6 || !stats.DuckdbEnabled || stats.DuckdbThreads != 4 {
		t.Fatalf("stats = %+v", stats)
	}
	if stats.CompactionRuns != 1 || stats.RetentionDroppedRows != 10 || stats.LastCompactionUnixNano != measured.UnixNano() {
		t.Fatalf("compaction stats = %+v", stats)
	}
	if stats.Clickhouse == nil || stats.Clickhouse.Database != "db" || stats.Clickhouse.MeasuredUnixNano != measured.UnixNano() {
		t.Fatalf("clickhouse stats = %+v", stats.Clickhouse)
	}

	// A configured sidecar forces DuckDB enabled.
	server.logQuerySidecar = &fakeMonoFSClient{}
	stats = server.logEngineProtoStats(context.Background())
	if !stats.DuckdbEnabled {
		t.Fatal("sidecar should mark duckdb enabled")
	}
}

func TestClickHouseProtoStatsTierA(t *testing.T) {
	t.Parallel()

	if got := clickHouseProtoStats(logengine.ClickHouseStats{}); got != nil {
		t.Fatalf("disabled clickhouse = %+v", got)
	}
	stats := clickHouseProtoStats(logengine.ClickHouseStats{Enabled: true, DiskTotalBytes: 1, TotalRows: 2})
	if stats == nil || stats.DiskTotalBytes != 1 || stats.TotalRows != 2 || stats.MeasuredUnixNano != 0 {
		t.Fatalf("clickhouse = %+v", stats)
	}
}

func TestDoctorBackendWiringTierA(t *testing.T) {
	t.Parallel()
	server := &Server{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}

	if _, err := server.doctorBackendOrErr(); err == nil {
		t.Fatal("expected missing backend error")
	}
	backend := &doctorStreamBackendStub{}
	server.SetDoctorBackend(backend)
	got, err := server.doctorBackendOrErr()
	if err != nil || got != backend {
		t.Fatalf("doctorBackendOrErr = %+v, %v", got, err)
	}
	client := &fakeMonoFSClient{}
	server.SetLogQuerySidecar(client, true, true)
	got, err = server.doctorBackendOrErr()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got.(*sidecarBackend); !ok {
		t.Fatalf("expected sidecar backend, got %T", got)
	}
}

func TestDoctorProtoConversionsTierA(t *testing.T) {
	t.Parallel()

	logs := protoToLogRecords([]*pb.LogEntry{{
		TimestampUnixNano: 10, Level: "info", Service: "svc", TraceId: "t", SpanId: "s", RawMessage: "body",
		Labels: map[string]string{"env": "prod"},
	}})
	if len(logs) != 1 || logs[0].Service != "svc" || logs[0].Labels["env"] != "prod" {
		t.Fatalf("logs = %+v", logs)
	}

	metrics := protoToMetricRecords([]*pb.MetricEntry{{
		TimestampUnixNano: 10, StartTimeUnixNano: 5, Service: "svc", MetricName: "cpu", Value: 1,
		MetricType: "gauge", Temporality: "cumulative", Unit: "ms", Description: "d", Labels: map[string]string{"env": "prod"},
	}})
	if len(metrics) != 1 || metrics[0].StartTime.UnixNano() != 5 || metrics[0].MetricName != "cpu" {
		t.Fatalf("metrics = %+v", metrics)
	}
	noStart := protoToMetricRecords([]*pb.MetricEntry{{TimestampUnixNano: 10}})
	if !noStart[0].StartTime.IsZero() {
		t.Fatalf("zero start time = %v", noStart[0].StartTime)
	}

	spans := protoToSpanRecords([]*pb.SpanEntry{{
		StartUnixNano: 10, EndUnixNano: 20, TraceId: "t", SpanId: "s", ParentSpanId: "p",
		Service: "svc", Name: "op", StatusCode: "OK", Attributes: map[string]string{"k": "v"},
	}})
	if len(spans) != 1 || spans[0].EndTime.UnixNano() != 20 || spans[0].ParentSpanID != "p" {
		t.Fatalf("spans = %+v", spans)
	}

	if _, err := marshalJSON(map[string]string{"a": "b"}); err != nil {
		t.Fatal(err)
	}
	if scope := requestQueryScope([]string{"p1"}, false); scope.Restricted {
		t.Fatalf("unrestricted scope = %+v", scope)
	}
	if scope := requestQueryScope([]string{"p1"}, true); !scope.Restricted || len(scope.Partitions) != 1 {
		t.Fatalf("restricted scope = %+v", scope)
	}

	cases := []struct {
		err  error
		code codes.Code
	}{
		{logengine.ErrQueryTooBroad, codes.ResourceExhausted},
		{logengine.ErrMetricSeriesLimit, codes.ResourceExhausted},
		{logengine.ErrDuckDBUnavailable, codes.FailedPrecondition},
		{errors.New("other"), codes.Internal},
	}
	for _, tc := range cases {
		if got := status.Code(telemetryQueryStatus("prefix", tc.err)); got != tc.code {
			t.Fatalf("status code for %v = %v", tc.err, got)
		}
	}

	server := &Server{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if got := status.Code(server.telemetryQueryError(context.Background(), "query", context.Canceled)); got != codes.Internal {
		t.Fatalf("cancel error code = %v", got)
	}
	if got := status.Code(server.telemetryQueryError(context.Background(), "query", errors.New("warn"))); got != codes.Internal {
		t.Fatalf("plain error code = %v", got)
	}
}

type traceStoreStub struct {
	services []string
	tags     []string
	values   []string
	err      error
	duckSQL  bool
	partial  bool
	rows     loRows
}

type loRows struct{}

func (s *traceStoreStub) IngestTraces(context.Context, string, []logengine.SpanRecord) error {
	return s.err
}
func (s *traceStoreStub) QueryTraces(context.Context, string, string, time.Time, time.Time, int) ([]logengine.SpanRecord, error) {
	return []logengine.SpanRecord{{TraceID: "trace"}}, s.err
}
func (s *traceStoreStub) StreamTraces(_ context.Context, _ string, _ string, _ time.Time, _ time.Time, _ int, yield func(logengine.SpanRecord) error) error {
	return yield(logengine.SpanRecord{TraceID: "trace"})
}
func (s *traceStoreStub) DiscoverTraceServices(context.Context, time.Time, time.Time) ([]string, error) {
	return s.services, s.err
}
func (s *traceStoreStub) DiscoverTraceTags(context.Context, time.Time, time.Time) ([]string, error) {
	return s.tags, s.err
}
func (s *traceStoreStub) DiscoverTraceTagValues(context.Context, time.Time, time.Time, string) ([]string, error) {
	return s.values, s.err
}
func (s *traceStoreStub) QueryDuckDBSQL(context.Context, string, string, time.Time, time.Time, int, logengine.QueryScope) (logengine.DuckDBSQLResult, error) {
	if !s.duckSQL {
		return logengine.DuckDBSQLResult{}, errors.New("no sql")
	}
	return logengine.DuckDBSQLResult{Dataset: "traces"}, s.err
}
func (s *traceStoreStub) QueryPartial(context.Context, string, string, time.Time, time.Time, int, logengine.QueryScope) (logengine.DuckDBSQLResult, error) {
	if !s.partial {
		return logengine.DuckDBSQLResult{}, errors.New("no partial")
	}
	return logengine.DuckDBSQLResult{Dataset: "traces"}, s.err
}
func (s *traceStoreStub) ClickHouseStats(context.Context) logengine.ClickHouseStats {
	return logengine.ClickHouseStats{Enabled: true}
}

func TestHybridBackendTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	if _, err := ParseSpanEngine("  LOGENGINE "); err != nil {
		t.Fatalf("logengine parse: %v", err)
	}
	if engine, err := ParseSpanEngine("clickhouse"); err != nil || engine != SpanEngineClickHouse {
		t.Fatalf("clickhouse parse = %q, %v", engine, err)
	}
	if _, err := ParseSpanEngine("bogus"); err == nil {
		t.Fatal("expected unsupported engine error")
	}

	// A traces-only backend fails explicitly for logs and metrics.
	hybrid := NewHybridBackend(nil, &traceStoreStub{services: []string{"svc"}})
	if err := hybrid.IngestLogs(ctx, "c", nil); err == nil {
		t.Fatal("expected missing base backend error")
	}
	if err := hybrid.IngestMetrics(ctx, "c", nil); err == nil {
		t.Fatal("expected missing base backend error")
	}
	if err := hybrid.StreamLogs(ctx, "{}", "", time.Time{}, time.Time{}, 0, func(logengine.LogRecord) error { return nil }); err == nil {
		t.Fatal("expected missing base backend error")
	}
	if err := hybrid.StreamMetrics(ctx, logengine.MetricQuery{}, time.Time{}, time.Time{}, func(logengine.MetricRecord) error { return nil }); err == nil {
		t.Fatal("expected missing base backend error")
	}
	if err := hybrid.StreamMetricSeries(ctx, logengine.MetricQuery{}, time.Time{}, time.Time{}, func(logengine.MetricSeriesMeta) error { return nil }); err == nil {
		t.Fatal("expected missing base backend error")
	}
	if _, err := hybrid.QueryLogs(ctx, "{}", "", time.Time{}, time.Time{}, 0); err == nil {
		t.Fatal("expected missing base backend error")
	}
	if _, err := hybrid.QueryMetrics(ctx, logengine.MetricQuery{}, time.Time{}, time.Time{}); err == nil {
		t.Fatal("expected missing base backend error")
	}
	if _, err := hybrid.Aggregate(ctx, logengine.AggregateQuery{Signal: logengine.SignalLogs}); err == nil {
		t.Fatal("expected missing base backend error")
	}
	if _, err := hybrid.QueryDuckDBSQL(ctx, "logs", "select 1", time.Time{}, time.Time{}, 0, logengine.QueryScope{}); err == nil {
		t.Fatal("expected missing base backend error")
	}
	if _, err := hybrid.QueryPartial(ctx, "logs", "select 1", time.Time{}, time.Time{}, 0, logengine.QueryScope{}); err == nil {
		t.Fatal("expected missing base backend error")
	}
	if stats, err := hybrid.Stats(ctx); err != nil || stats.LogChunks != 0 {
		t.Fatalf("nil base stats = %+v, %v", stats, err)
	}

	// Trace operations route to the trace store.
	if err := hybrid.IngestTraces(ctx, "c", nil); err != nil {
		t.Fatal(err)
	}
	if err := hybrid.StreamTraces(ctx, "", "", time.Time{}, time.Time{}, 0, func(logengine.SpanRecord) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if records, err := hybrid.QueryTraces(ctx, "", "", time.Time{}, time.Time{}, 0); err != nil || len(records) != 1 {
		t.Fatalf("traces = %+v, %v", records, err)
	}
	if _, err := hybrid.Aggregate(ctx, logengine.AggregateQuery{Signal: logengine.SignalTraces}); err == nil {
		t.Fatal("expected trace aggregation error")
	}
	if _, err := hybrid.QueryDuckDBSQL(ctx, "traces", "select 1", time.Time{}, time.Time{}, 0, logengine.QueryScope{}); err == nil {
		t.Fatal("expected trace SQL unsupported error")
	}
	if _, err := hybrid.QueryPartial(ctx, "traces", "select 1", time.Time{}, time.Time{}, 0, logengine.QueryScope{}); err == nil {
		t.Fatal("expected trace partial unsupported error")
	}
	if services, err := hybrid.DiscoverTraceServices(ctx, time.Time{}, time.Time{}); err != nil || len(services) != 1 {
		t.Fatalf("discovery services = %v, %v", services, err)
	}
	if _, err := hybrid.DiscoverTraceTags(ctx, time.Time{}, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := hybrid.DiscoverTraceTagValues(ctx, time.Time{}, time.Time{}, "tag"); err != nil {
		t.Fatal(err)
	}
	if stats := hybrid.ClickHouseStats(ctx); !stats.Enabled {
		t.Fatalf("clickhouse stats = %+v", stats)
	}
	if stats := hybrid.DuckDBStats(); stats.Enabled {
		t.Fatalf("duck stats = %+v", stats)
	}
	if stats := hybrid.CompactionStats(); stats.Runs != 0 {
		t.Fatalf("compaction stats = %+v", stats)
	}

	// With a base backend, log/metric operations delegate.
	base := &statsBackend{stats: logengine.LogEngineStats{LogChunks: 2}, duck: logengine.DuckDBStats{Enabled: true}, compaction: logengine.CompactionStats{Runs: 3}}
	hybrid = NewHybridBackend(base, &traceStoreStub{duckSQL: true, partial: true})
	if err := hybrid.IngestLogs(ctx, "c", nil); err != nil {
		t.Fatal(err)
	}
	if err := hybrid.IngestMetrics(ctx, "c", nil); err != nil {
		t.Fatal(err)
	}
	if err := hybrid.StreamLogs(ctx, "{}", "", time.Time{}, time.Time{}, 0, func(logengine.LogRecord) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := hybrid.StreamMetrics(ctx, logengine.MetricQuery{}, time.Time{}, time.Time{}, func(logengine.MetricRecord) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := hybrid.StreamMetricSeries(ctx, logengine.MetricQuery{}, time.Time{}, time.Time{}, func(logengine.MetricSeriesMeta) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := hybrid.QueryLogs(ctx, "{}", "", time.Time{}, time.Time{}, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := hybrid.QueryMetrics(ctx, logengine.MetricQuery{}, time.Time{}, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := hybrid.Aggregate(ctx, logengine.AggregateQuery{Signal: logengine.SignalLogs}); err != nil {
		t.Fatal(err)
	}
	if _, err := hybrid.QueryDuckDBSQL(ctx, "logs", "select 1", time.Time{}, time.Time{}, 0, logengine.QueryScope{}); err != nil {
		t.Fatal(err)
	}
	if _, err := hybrid.QueryPartial(ctx, "logs", "select 1", time.Time{}, time.Time{}, 0, logengine.QueryScope{}); err != nil {
		t.Fatal(err)
	}
	if result, err := hybrid.QueryDuckDBSQL(ctx, "traces", "select 1", time.Time{}, time.Time{}, 0, logengine.QueryScope{}); err != nil || result.Dataset != "traces" {
		t.Fatalf("trace sql = %+v, %v", result, err)
	}
	if result, err := hybrid.QueryPartial(ctx, "traces", "select 1", time.Time{}, time.Time{}, 0, logengine.QueryScope{}); err != nil || result.Dataset != "traces" {
		t.Fatalf("trace partial = %+v, %v", result, err)
	}
	if stats, err := hybrid.Stats(ctx); err != nil || stats.LogChunks != 2 {
		t.Fatalf("stats = %+v, %v", stats, err)
	}
	if stats := hybrid.DuckDBStats(); !stats.Enabled {
		t.Fatalf("duck stats = %+v", stats)
	}
	if stats := hybrid.CompactionStats(); stats.Runs != 3 {
		t.Fatalf("compaction stats = %+v", stats)
	}
}

type failingEmitter struct{}

func (failingEmitter) Emit(context.Context, audit.Event) error        { return errors.New("emit down") }
func (failingEmitter) EmitDurable(context.Context, audit.Event) error { return errors.New("emit down") }

type fakeVerifier struct {
	identity authz.Identity
	err      error
}

func (v fakeVerifier) Verify(context.Context, string) (authz.Identity, error) {
	return v.identity, v.err
}

func TestAccessControlLifecycleTierA(t *testing.T) {
	t.Parallel()

	var nilAC *AccessControl
	if nilAC.Enabled() {
		t.Fatal("nil access control enabled")
	}
	nilAC.Run(context.Background())
	if nilAC.Policy() != nil {
		t.Fatal("nil policy")
	}
	if err := nilAC.AuthorizeRead(context.Background(), "path"); err != nil {
		t.Fatal(err)
	}
	nilAC.SetAuditEmitter(failingEmitter{})
	if err := nilAC.emitAudit(context.Background(), authz.Identity{}, audit.ActionRead, "path", audit.DecisionAllow); err != nil {
		t.Fatal(err)
	}

	ac := NewAccessControl(AccessControlOptions{PolicyFile: "/missing/policy.json", Enforce: true})
	if ac == nil || !ac.Enabled() {
		t.Fatal("expected enabled access control")
	}
	if ac.Policy() != nil {
		t.Fatal("unexpected loaded policy")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ac.Run(ctx)

	server := &Server{}
	server.SetAccessControl(ac)
	if server.access != ac {
		t.Fatal("SetAccessControl did not install")
	}
	server.SetTransport(transport.Config{})
}

func TestAccessControlAuthenticateTierA(t *testing.T) {
	t.Parallel()

	verifier := fakeVerifier{identity: authz.Identity{Subject: "verified"}}
	ac := NewAccessControl(AccessControlOptions{
		Verifier:      verifier,
		InternalToken: "secret",
		PolicyFile:    "/missing/policy.json",
	})

	// Internal header token.
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("x-monofs-internal", "secret"))
	authCtx := ac.authenticate(ctx)
	if !isInternalCall(authCtx) {
		t.Fatal("header token not marked internal")
	}
	if id, _ := authz.IdentityFromContext(authCtx); id.ClientID != "monofs-internal" {
		t.Fatalf("internal identity = %+v", id)
	}

	// Matching bearer token is treated as internal too.
	ctx = metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer secret"))
	authCtx = ac.authenticate(ctx)
	if !isInternalCall(authCtx) {
		t.Fatal("bearer token not marked internal")
	}

	// A normal bearer token is verified.
	ctx = metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer user-token"))
	authCtx = ac.authenticate(ctx)
	if id, _ := authz.IdentityFromContext(authCtx); id.Subject != "verified" {
		t.Fatalf("verified identity = %+v", id)
	}

	// Verification failures fall back to anonymous.
	failing := NewAccessControl(AccessControlOptions{Verifier: fakeVerifier{err: errors.New("bad")}, PolicyFile: "/missing"})
	authCtx = failing.authenticate(ctx)
	if id, _ := authz.IdentityFromContext(authCtx); !id.IsAnonymous() {
		t.Fatalf("failed verification identity = %+v", id)
	}
	// Missing authorization header and nil verifier are anonymous.
	if id, _ := authz.IdentityFromContext(failing.authenticate(context.Background())); !id.IsAnonymous() {
		t.Fatalf("anonymous = %+v", id)
	}
	noVerifier := NewAccessControl(AccessControlOptions{PolicyFile: "/missing"})
	if id, _ := authz.IdentityFromContext(noVerifier.authenticate(ctx)); !id.IsAnonymous() {
		t.Fatalf("no verifier identity = %+v", id)
	}
	// A non-bearer authorization header is ignored.
	basic := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Basic abc"))
	if id, _ := authz.IdentityFromContext(ac.authenticate(basic)); !id.IsAnonymous() {
		t.Fatalf("basic auth identity = %+v", id)
	}
}

type fakeServerStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *fakeServerStream) Context() context.Context { return s.ctx }

func TestAccessControlInterceptorsTierA(t *testing.T) {
	t.Parallel()

	ac := NewAccessControl(AccessControlOptions{
		Verifier:      fakeVerifier{identity: authz.Identity{Subject: "verified"}},
		InternalToken: "secret",
		PolicyFile:    "/missing/policy.json",
	})

	// Unary interceptor with a nil info and handler error.
	unary := ac.UnaryInterceptor()
	if _, err := unary(context.Background(), nil, nil, func(ctx context.Context, _ any) (any, error) {
		return "ok", nil
	}); err != nil {
		t.Fatal(err)
	}
	wantErr := status.Error(codes.PermissionDenied, "denied")
	if _, err := unary(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: "/svc/Method"}, func(context.Context, any) (any, error) {
		return nil, wantErr
	}); !errors.Is(err, wantErr) {
		t.Fatalf("unary error = %v", err)
	}

	// Stream interceptor propagates the authenticated context.
	stream := ac.StreamInterceptor()
	var seen context.Context
	handler := func(_ any, ss grpc.ServerStream) error {
		seen = ss.Context()
		return nil
	}
	if err := stream(nil, &fakeServerStream{ctx: context.Background()}, &grpc.StreamServerInfo{FullMethod: "/svc/Stream"}, handler); err != nil {
		t.Fatal(err)
	}
	if seen == nil {
		t.Fatal("handler did not see a context")
	}
	if err := stream(nil, &fakeServerStream{ctx: context.Background()}, nil, func(any, grpc.ServerStream) error {
		return wantErr
	}); !errors.Is(err, wantErr) {
		t.Fatalf("stream error = %v", err)
	}

	ass := &accessServerStream{ctx: context.Background()}
	if ass.Context() == nil {
		t.Fatal("accessServerStream context")
	}

	// Audit emission on interceptor decisions.
	walPath := t.TempDir() + "/audit.wal"
	emitter, err := audit.NewWALSpoolEmitter(walPath, audit.WithFailClosed(true))
	if err != nil {
		t.Fatal(err)
	}
	defer emitter.Close()
	ac.SetAuditEmitter(emitter)
	if _, err := unary(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: "/svc/Method"}, func(context.Context, any) (any, error) {
		return nil, status.Error(codes.Unauthenticated, "no token")
	}); err == nil {
		t.Fatal("expected unauthenticated error")
	}
	if err := stream(nil, &fakeServerStream{ctx: context.Background()}, &grpc.StreamServerInfo{FullMethod: "/svc/Stream"}, handler); err != nil {
		t.Fatal(err)
	}
}

func TestAccessControlAuthorizeReadAuditFailureTierA(t *testing.T) {
	t.Parallel()

	file, err := policy.ParseFile([]byte(accessTestPolicyYAML))
	if err != nil {
		t.Fatal(err)
	}
	bundle, _, err := policy.Compile(file, nil, time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	data, err := policy.MarshalBundle(*bundle)
	if err != nil {
		t.Fatal(err)
	}
	policyPath := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(policyPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	ac := NewAccessControl(AccessControlOptions{PolicyFile: policyPath, Enforce: true})
	if err := ac.loader.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	ac.SetAuditEmitter(failingEmitter{})

	fooCtx := authz.ContextWithIdentity(context.Background(), authz.Identity{Subject: "foo", Email: "foo@example.com"})
	if err := ac.AuthorizeRead(fooCtx, "github.com/acme/payments-api/x.go"); status.Code(err) != codes.Internal {
		t.Fatalf("allowed read with failing audit = %v", err)
	}
	// Internal calls also surface audit failures.
	internal := contextWithInternalCall(fooCtx)
	if err := ac.AuthorizeRead(internal, "github.com/acme/orders-api/x.go"); status.Code(err) != codes.Internal {
		t.Fatalf("internal read with failing audit = %v", err)
	}
	// Unavailable policy fails closed but audit failures are ignored there.
	missing := NewAccessControl(AccessControlOptions{PolicyFile: "/missing", Enforce: true})
	missing.SetAuditEmitter(failingEmitter{})
	if err := missing.AuthorizeRead(fooCtx, "path"); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("missing policy = %v", err)
	}
}
