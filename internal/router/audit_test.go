package router

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/radryc/monofs/pkg/audit"
	"github.com/radryc/monofs/pkg/authz"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
)

type fakeEmitter struct {
	events []audit.Event
	err    error
}

func (f *fakeEmitter) Emit(_ context.Context, ev audit.Event) error {
	f.events = append(f.events, ev)
	return f.err
}

func (f *fakeEmitter) EmitDurable(_ context.Context, ev audit.Event) error {
	f.events = append(f.events, ev)
	return f.err
}

type pathRequest struct{ display string }

func (r pathRequest) GetDisplayPath() string { return r.display }
func (r pathRequest) GetLogicalPath() string { return r.display }
func (r pathRequest) GetStorageId() string   { return r.display }

func TestAuditActionForMethod(t *testing.T) {
	t.Parallel()

	tests := map[string]audit.Action{
		"/monofs.MonoFS/DeleteRepo":      audit.ActionDelete,
		"/monofs.MonoFS/RemoveNode":      audit.ActionDelete,
		"/monofs.MonoFS/DrainNode":       audit.ActionAdmin,
		"/monofs.MonoFS/RequestFailover": audit.ActionAdmin,
		"/monofs.MonoFS/UnregisterNode":  audit.ActionAdmin,
		"/monofs.MonoFS/WhitelistNode":   audit.ActionAdmin,
		"/monofs.MonoFS/Rebalance":       audit.ActionAdmin,
		"/monofs.MonoFS/PromoteNode":     audit.ActionAdmin,
		"/monofs.MonoFS/UpsertFiles":     audit.ActionWrite,
		"/monofs.MonoFS/IngestFileBatch": audit.ActionWrite,
		"/monofs.MonoFS/PublishRepo":     audit.ActionWrite,
		"/monofs.MonoFS/CreateWorkspace": audit.ActionWrite,
		"/monofs.MonoFS/WriteFile":       audit.ActionWrite,
		"/monofs.MonoFS/UpdateRepo":      audit.ActionWrite,
		"/monofs.MonoFS/PutBlob":         audit.ActionWrite,
		"/monofs.MonoFS/CommitWorkspace": audit.ActionWrite,
		"/monofs.MonoFS/PushWorkspace":   audit.ActionWrite,
		"/monofs.MonoFS/Lookup":          "",
		"no-slash":                       "",
	}
	for method, want := range tests {
		action, ok := auditActionForMethod(method)
		if action != want {
			t.Fatalf("auditActionForMethod(%q) = %q, want %q", method, action, want)
		}
		if (want != "") != ok {
			t.Fatalf("auditActionForMethod(%q) auditable = %v", method, ok)
		}
	}
}

func TestAuditRequestPath(t *testing.T) {
	t.Parallel()

	if got := auditRequestPath(nil); got != "" {
		t.Fatalf("nil request = %q", got)
	}
	if got := auditRequestPath(pathRequest{display: "/repo"}); got != "/repo" {
		t.Fatalf("path request = %q", got)
	}
	if got := auditRequestPath(struct{}{}); got != "" {
		t.Fatalf("unknown request = %q", got)
	}

	type logical struct{}
	if got := auditRequestPath(logicalGetter{}); got != "/logical" {
		t.Fatalf("logical = %q", got)
	}
	if got := auditRequestPath(storageGetter{}); got != "storage-1" {
		t.Fatalf("storage = %q", got)
	}
	_ = logical{}
}

type logicalGetter struct{}

func (logicalGetter) GetLogicalPath() string { return "/logical" }

type storageGetter struct{}

func (storageGetter) GetStorageId() string { return "storage-1" }

func TestRequestAndPeerMetadata(t *testing.T) {
	t.Parallel()

	if got := requestIDFromGRPC(context.Background()); got != "" {
		t.Fatalf("no metadata = %q", got)
	}
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("x-correlation-id", " corr-1 "))
	if got := requestIDFromGRPC(ctx); got != "corr-1" {
		t.Fatalf("correlation id = %q", got)
	}
	ctx = metadata.NewIncomingContext(context.Background(), metadata.Pairs("x-request-id", "req-1"))
	if got := requestIDFromGRPC(ctx); got != "req-1" {
		t.Fatalf("request id = %q", got)
	}

	if got := remoteAddrFromGRPC(context.Background()); got != "" {
		t.Fatalf("no peer = %q", got)
	}
	ctx = peer.NewContext(context.Background(), &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP("10.0.0.1"), Port: 1234}})
	if got := remoteAddrFromGRPC(ctx); got != "10.0.0.1:1234" {
		t.Fatalf("peer = %q", got)
	}
}

func TestEmitRouterAudit(t *testing.T) {
	t.Parallel()

	ctx := authz.ContextWithIdentity(context.Background(), authz.Identity{
		Subject: "alice", Email: "alice@example.com", ClientID: "ci", Groups: []string{"eng"},
	})
	ctx = metadata.NewIncomingContext(ctx, metadata.Pairs("x-request-id", "req-1"))
	ctx = peer.NewContext(ctx, &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP("10.0.0.1"), Port: 1234}})

	emitter := &fakeEmitter{}
	if err := emitRouterAudit(ctx, emitter, "/monofs.MonoFS/UpsertFiles", audit.ActionWrite, pathRequest{display: "/repo"}, nil); err != nil {
		t.Fatalf("emit: %v", err)
	}
	if len(emitter.events) != 1 {
		t.Fatalf("events = %d", len(emitter.events))
	}
	ev := emitter.events[0]
	if ev.Service != "monofs-router" || ev.Action != audit.ActionWrite || ev.Decision != audit.DecisionAllow {
		t.Fatalf("event = %+v", ev)
	}
	if ev.ActorSubject != "alice" || ev.ActorClientID != "ci" || ev.Email != "alice@example.com" {
		t.Fatalf("identity = %+v", ev)
	}
	if ev.Resource != "/monofs.MonoFS/UpsertFiles /repo" || ev.RequestID != "req-1" || ev.SourceIP != "10.0.0.1:1234" {
		t.Fatalf("event = %+v", ev)
	}

	errEmitter := &fakeEmitter{err: errors.New("wal down")}
	if err := emitRouterAudit(ctx, errEmitter, "m", audit.ActionWrite, nil, nil); err == nil {
		t.Fatal("emit error was swallowed")
	}
}

func TestAuditInterceptors(t *testing.T) {
	t.Parallel()

	emitter := &fakeEmitter{}
	unary := AuditUnaryInterceptor(emitter)
	info := &grpc.UnaryServerInfo{FullMethod: "/monofs.MonoFS/UpsertFiles"}
	resp, err := unary(context.Background(), pathRequest{display: "/repo"}, info, func(context.Context, any) (any, error) {
		return "ok", nil
	})
	if err != nil || resp != "ok" || len(emitter.events) != 1 {
		t.Fatalf("unary = %v, %v, events=%d", resp, err, len(emitter.events))
	}

	// Read-only RPCs are not audited.
	if _, err := unary(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: "/monofs.MonoFS/Lookup"}, func(context.Context, any) (any, error) {
		return "ok", nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(emitter.events) != 1 {
		t.Fatal("read RPC was audited")
	}

	// Handler errors are recorded as deny.
	if _, err := unary(context.Background(), nil, info, func(context.Context, any) (any, error) {
		return nil, errors.New("boom")
	}); err == nil {
		t.Fatal("handler error was swallowed")
	}
	if len(emitter.events) != 2 || emitter.events[1].Decision != audit.DecisionDeny {
		t.Fatalf("deny event = %+v", emitter.events)
	}

	// Audit failure fails closed.
	failing := AuditUnaryInterceptor(&fakeEmitter{err: errors.New("wal down")})
	if _, err := failing(context.Background(), nil, info, func(context.Context, any) (any, error) {
		return "ok", nil
	}); err == nil {
		t.Fatal("audit failure did not fail the RPC")
	}

	// Nil emitter and stream path.
	if _, err := AuditUnaryInterceptor(nil)(context.Background(), nil, info, func(context.Context, any) (any, error) {
		return "ok", nil
	}); err != nil {
		t.Fatalf("nil emitter: %v", err)
	}
	streamEmitter := &fakeEmitter{}
	stream := AuditStreamInterceptor(streamEmitter)
	if err := stream(nil, fakeServerStream{ctx: context.Background()}, &grpc.StreamServerInfo{FullMethod: "/monofs.MonoFS/UpsertFiles"}, func(any, grpc.ServerStream) error {
		return nil
	}); err != nil || len(streamEmitter.events) != 1 {
		t.Fatalf("stream = %v, events=%d", err, len(streamEmitter.events))
	}
	if err := stream(nil, fakeServerStream{ctx: context.Background()}, &grpc.StreamServerInfo{FullMethod: "/monofs.MonoFS/Lookup"}, func(any, grpc.ServerStream) error {
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

type fakeServerStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (f fakeServerStream) Context() context.Context { return f.ctx }
