package router

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	kvsv1 "github.com/radryc/kvs/api/proto/kvs/v1"
	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/router/guardian"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type tierAKVSFile struct {
	content []byte
	version string
}

type tierAKVS struct {
	kvsv1.UnimplementedKVStoreServer

	mu       sync.Mutex
	files    map[string]tierAKVSFile
	seq      int
	aborts   int
	failDown bool

	server   *grpc.Server
	listener net.Listener
	addr     string
}

func newTierAKVS(t *testing.T) *tierAKVS {
	t.Helper()
	fake := &tierAKVS{files: make(map[string]tierAKVSFile)}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen KVS: %v", err)
	}
	server := grpc.NewServer()
	kvsv1.RegisterKVStoreServer(server, fake)
	go func() { _ = server.Serve(listener) }()
	fake.server = server
	fake.listener = listener
	fake.addr = listener.Addr().String()
	return fake
}

func (f *tierAKVS) close() {
	if f.server != nil {
		f.server.Stop()
	}
}

func (f *tierAKVS) ReadFile(_ context.Context, req *kvsv1.ReadFileRequest) (*kvsv1.ReadFileResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	file, ok := f.files[req.GetLogicalPath()]
	if !ok {
		return nil, status.Error(codes.NotFound, "not found")
	}
	return &kvsv1.ReadFileResponse{
		Content: file.content,
		Version: &kvsv1.FileVersion{LogicalPath: req.GetLogicalPath(), VersionId: file.version},
	}, nil
}

func (f *tierAKVS) UpsertFiles(_ context.Context, req *kvsv1.UpsertFilesRequest) (*kvsv1.BatchRevision, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failDown {
		return nil, status.Error(codes.Unavailable, "node down")
	}
	if f.aborts > 0 {
		f.aborts--
		return nil, status.Error(codes.Aborted, "version conflict")
	}
	revision := &kvsv1.BatchRevision{BatchRevisionId: fmt.Sprintf("rev-%d", f.seq)}
	for _, write := range req.GetWrites() {
		f.seq++
		version := fmt.Sprintf("v-%d", f.seq)
		f.files[write.GetLogicalPath()] = tierAKVSFile{content: append([]byte(nil), write.GetContent()...), version: version}
		revision.Files = append(revision.Files, &kvsv1.FileVersion{
			LogicalPath: write.GetLogicalPath(),
			VersionId:   version,
		})
	}
	return revision, nil
}

func newTierAKVSRouter(t *testing.T, files ...*tierAKVS) (*Router, *kvsGuardianVersionBackend, func()) {
	t.Helper()
	r := NewRouter(DefaultRouterConfig(), nil)
	ids := []string{"node-a", "node-b", "node-c"}
	for i, fake := range files {
		id := ids[i]
		r.nodes[id] = &nodeState{
			info:      &pb.NodeInfo{NodeId: id, Address: fake.addr, Healthy: true, Weight: 1},
			status:    NodeActive,
			kvsStatus: &pb.KVSNodeStatus{Enabled: true, Healthy: true, Mode: "raft", Role: "follower", LeaderId: ids[0]},
		}
	}
	if len(files) > 0 {
		r.nodes[ids[0]].kvsStatus.Role = "leader"
	}
	store, err := guardian.NewStore("")
	if err != nil {
		t.Fatalf("guardian.NewStore: %v", err)
	}
	backend := newKVSGuardianVersionBackend(r, store)
	cleanup := func() {
		_ = backend.Close()
		store.Close()
		_ = r.Close()
		for _, fake := range files {
			fake.close()
		}
	}
	return r, backend, cleanup
}

func TestTierAKVSCandidates(t *testing.T) {
	working := newTierAKVS(t)
	_, backend, cleanup := newTierAKVSRouter(t, working)
	defer cleanup()

	candidates := backend.candidates()
	if len(candidates) != 1 || candidates[0].nodeID != "node-a" {
		t.Fatalf("candidates = %+v", candidates)
	}

	// A cooling-down node is excluded.
	r := backend.router
	r.mu.Lock()
	r.nodes["node-a"].guardianFailedUntil = time.Now().Add(time.Hour)
	r.mu.Unlock()
	if got := backend.candidates(); len(got) != 0 {
		t.Fatalf("cooldown candidates = %+v", got)
	}

	// Without KVS status any healthy node is a fallback candidate.
	r.mu.Lock()
	r.nodes["node-a"].guardianFailedUntil = time.Time{}
	r.nodes["node-a"].kvsStatus = nil
	r.nodes["node-b"] = &nodeState{info: &pb.NodeInfo{NodeId: "node-b", Address: "addr-b", Healthy: true}, status: NodeActive}
	r.nodes["node-c"] = &nodeState{info: &pb.NodeInfo{NodeId: "node-c", Address: "addr-c", Healthy: true}, status: NodeActive}
	r.mu.Unlock()
	got := backend.candidates()
	if len(got) != 3 || got[0].nodeID != "node-a" || got[1].nodeID != "node-b" || got[2].nodeID != "node-c" {
		t.Fatalf("fallback candidates = %+v", got)
	}

	// No nodes.
	emptyStore, _ := guardian.NewStore("")
	empty := newKVSGuardianVersionBackend(NewRouter(DefaultRouterConfig(), nil), emptyStore)
	if got := empty.candidates(); got != nil {
		t.Fatalf("empty candidates = %+v", got)
	}
}

func TestTierAKVSWithClient(t *testing.T) {
	working := newTierAKVS(t)
	_, backend, cleanup := newTierAKVSRouter(t, working)
	defer cleanup()

	if err := backend.withClient(context.Background(), func(_ context.Context, client kvsv1.KVStoreClient) error {
		_, err := client.ReadFile(context.Background(), &kvsv1.ReadFileRequest{LogicalPath: "/missing"})
		return err
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("non-transport error = %v", err)
	}

	// No candidates.
	emptyStore, _ := guardian.NewStore("")
	empty := newKVSGuardianVersionBackend(NewRouter(DefaultRouterConfig(), nil), emptyStore)
	if err := empty.withClient(context.Background(), func(context.Context, kvsv1.KVStoreClient) error { return nil }); err == nil {
		t.Fatal("expected no candidates error")
	}

	// Transport failure rotates to the next candidate.
	down := newTierAKVS(t)
	down.failDown = true
	fallback := newTierAKVS(t)
	r2, backend2, cleanup2 := newTierAKVSRouter(t, down, fallback)
	defer cleanup2()
	// Make the working node the fallback: node-a is the leader (down).
	r2.mu.Lock()
	r2.nodes["node-b"].kvsStatus.Role = "follower"
	r2.mu.Unlock()
	if err := backend2.withClient(context.Background(), func(_ context.Context, client kvsv1.KVStoreClient) error {
		_, err := client.UpsertFiles(context.Background(), &kvsv1.UpsertFilesRequest{})
		return err
	}); err != nil {
		t.Fatalf("failover client: %v", err)
	}
	backend2.dropClient("missing")
}

func TestTierAKVSCommitBatch(t *testing.T) {
	fake := newTierAKVS(t)
	_, backend, cleanup := newTierAKVSRouter(t, fake)
	defer cleanup()
	ctx := context.Background()

	// First write to a new path.
	versions, err := backend.CommitBatch(ctx, []guardian.Commit{
		{LogicalPath: "/partitions/a/one.yaml", DisplayPath: "guardian/a", StorageID: "s1",
			Content: []byte("one"), ExpectedVersionID: "absent", PrincipalID: "p", CommittedAt: time.Now().Unix()},
		{LogicalPath: "/partitions/a/two.yaml", DisplayPath: "guardian/a", StorageID: "s1",
			Content: []byte("two"), ExpectedVersionID: "absent", PrincipalID: "p", CommittedAt: time.Now().Unix()},
		// Duplicate path in one batch collapses to the same version.
		{LogicalPath: "/partitions/a/one.yaml", DisplayPath: "guardian/a", StorageID: "s1",
			Content: []byte("one-updated"), ExpectedVersionID: "absent", PrincipalID: "p", CommittedAt: time.Now().Unix()},
	})
	if err != nil {
		t.Fatalf("CommitBatch: %v", err)
	}
	if len(versions) != 3 || versions[0].GetVersionId() == "" || versions[0].GetVersionId() != versions[2].GetVersionId() {
		t.Fatalf("versions = %+v", versions)
	}

	// Expected version conflict.
	if _, err := backend.CommitBatch(ctx, []guardian.Commit{
		{LogicalPath: "/partitions/a/one.yaml", ExpectedVersionID: "bogus", CommittedAt: time.Now().Unix()},
	}); !errors.Is(err, guardian.ErrConflict) {
		t.Fatalf("expected conflict, got %v", err)
	}

	// Expected absent on an existing path.
	if _, err := backend.CommitBatch(ctx, []guardian.Commit{
		{LogicalPath: "/partitions/a/one.yaml", ExpectedVersionID: "absent", CommittedAt: time.Now().Unix()},
	}); !errors.Is(err, guardian.ErrExists) {
		t.Fatalf("expected exists, got %v", err)
	}

	// CAS retry on an aborted KVS write.
	fake.aborts = 1
	if _, err := backend.CommitBatch(ctx, []guardian.Commit{
		{LogicalPath: "/partitions/a/three.yaml", Content: []byte("x"), ExpectedVersionID: "absent", CommittedAt: time.Now().Unix()},
	}); err != nil {
		t.Fatalf("retry commit: %v", err)
	}

	// Retries exhausted.
	fake.aborts = 5
	if _, err := backend.CommitBatch(ctx, []guardian.Commit{
		{LogicalPath: "/partitions/a/four.yaml", Content: []byte("x"), ExpectedVersionID: "absent", CommittedAt: time.Now().Unix()},
	}); err == nil {
		t.Fatal("expected retry exhaustion")
	}
	fake.aborts = 0

	// Current and Get observe the committed record.
	current, exists, err := backend.Current(ctx, "/partitions/a/one.yaml")
	if err != nil || !exists || current.Tombstone {
		t.Fatalf("Current = %+v %v %v", current, exists, err)
	}
	version, _, _, found, err := backend.Get(ctx, "/partitions/a/one.yaml", versions[0].GetVersionId())
	if err != nil || !found || version == nil {
		t.Fatalf("Get = %+v %v %v", version, found, err)
	}
	if _, _, _, found, _ := backend.Get(ctx, "/partitions/a/one.yaml", "missing"); found {
		t.Fatal("unexpected version found")
	}
	if _, exists, _ := backend.Current(ctx, "/partitions/a/missing.yaml"); exists {
		t.Fatal("unexpected record for missing path")
	}

	// Tombstone commits are visible through Get.
	tomb, err := backend.CommitBatch(ctx, []guardian.Commit{
		{LogicalPath: "/partitions/a/one.yaml", ExpectedVersionID: current.VersionID, Tombstone: true, CommittedAt: time.Now().Unix()},
	})
	if err != nil {
		t.Fatalf("tombstone: %v", err)
	}
	_, content, available, found, err := backend.Get(ctx, "/partitions/a/one.yaml", tomb[0].GetVersionId())
	if err != nil || !found || available || len(content) != 0 {
		t.Fatalf("tombstone Get = found=%v available=%v %v", found, available, err)
	}

	// Corrupt KVS content is reported.
	fake.mu.Lock()
	fake.files[guardianKVSRecordPath("/partitions/a/broken.yaml")] = tierAKVSFile{content: []byte("{bad"), version: "v"}
	fake.mu.Unlock()
	if _, _, err := backend.Current(ctx, "/partitions/a/broken.yaml"); err == nil {
		t.Fatal("expected decode error")
	}
}

func TestTierAKVSListAndClose(t *testing.T) {
	fake := newTierAKVS(t)
	_, backend, cleanup := newTierAKVSRouter(t, fake)
	defer cleanup()
	ctx := context.Background()

	// Missing path.
	if versions, next, err := backend.List(ctx, "/partitions/a/missing.yaml", 10, ""); err != nil || versions != nil || next != "" {
		t.Fatalf("missing List = %+v %q %v", versions, next, err)
	}

	// Commit three versions of one path.
	for i := 0; i < 3; i++ {
		if _, err := backend.CommitBatch(ctx, []guardian.Commit{{
			LogicalPath: "/partitions/a/history.yaml", DisplayPath: "guardian/a",
			Content: []byte(fmt.Sprintf("v%d", i)), CommittedAt: time.Now().Unix(),
		}}); err != nil {
			t.Fatalf("commit %d: %v", i, err)
		}
	}
	page, next, err := backend.List(ctx, "/partitions/a/history.yaml", 2, "")
	if err != nil || len(page) != 2 || next == "" {
		t.Fatalf("first page = %d %q %v", len(page), next, err)
	}
	page2, next2, err := backend.List(ctx, "/partitions/a/history.yaml", 2, next)
	if err != nil || len(page2) != 1 || next2 != "" {
		t.Fatalf("second page = %d %q %v", len(page2), next2, err)
	}
	if _, _, err := backend.List(ctx, "/partitions/a/history.yaml", 2, "bogus"); err == nil {
		t.Fatal("expected invalid page token error")
	}
	// Default page size and out-of-range offset.
	if page, _, err := backend.List(ctx, "/partitions/a/history.yaml", 0, ""); err != nil || len(page) != 3 {
		t.Fatalf("default page = %d %v", len(page), err)
	}
	if page, _, err := backend.List(ctx, "/partitions/a/history.yaml", 2, "99"); err != nil || page != nil {
		t.Fatalf("out-of-range page = %+v %v", page, err)
	}

	// Close is idempotent and dropClient tolerates unknown addresses.
	if err := backend.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	backend.dropClient("unknown")
}
