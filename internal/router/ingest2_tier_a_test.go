package router

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/storage"
	"github.com/radryc/monofs/internal/transport"
	"github.com/radryc/tlsx"
)

func TestTierAIngestDialsClientlessNodes(t *testing.T) {
	cfg := DefaultRouterConfig()
	cfg.ReplicationFactor = 0 // clamped to 1
	nodes := startTierANodes(t, "node-a", "node-b")
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()

	// A syncing node is excluded from the ingest node-client pool.
	r.mu.Lock()
	r.nodes["node-syncing"] = &nodeState{
		info:   &pb.NodeInfo{NodeId: "node-syncing", Address: nodes[1].addr, Healthy: true, Weight: 1},
		status: NodeSyncing,
	}
	// A clientless node is dialed during registration.
	r.nodes["node-b"].client = nil
	r.nodes["node-b"].conn = nil
	r.mu.Unlock()

	installTierAIngestRegistry(t, map[storage.IngestionType]func() storage.IngestionBackend{
		storage.IngestionTypeFile: func() storage.IngestionBackend {
			return &tierAIngestBackend{ingestionType: storage.IngestionTypeFile,
				files: []storage.FileMetadata{tierAFile("a.txt", "a"), tierAFile("b.txt", "b")}}
		},
	})

	stream := &recordingIngestStream{mockIngestStream: mockIngestStream{ctx: context.Background()}}
	if err := r.IngestRepository(&pb.IngestRequest{
		Source: "local:/tmp/x", SourceId: "acme/dial", IngestionType: pb.IngestionType_INGESTION_FILE,
	}, stream); err != nil {
		t.Fatalf("ingest with clientless node: %v", err)
	}
	if !stream.sawStage(pb.IngestProgress_COMPLETED) {
		t.Fatalf("stages = %v", stream.stages())
	}

	// Replication factor larger than the node count is clamped.
	cfgBig := DefaultRouterConfig()
	cfgBig.ReplicationFactor = 10
	nodes2 := startTierANodes(t, "a", "b")
	r2, _, cleanup2 := newTierANodeRouter(t, cfgBig, nodes2...)
	defer cleanup2()
	installTierAIngestRegistry(t, map[storage.IngestionType]func() storage.IngestionBackend{
		storage.IngestionTypeFile: func() storage.IngestionBackend {
			return &tierAIngestBackend{ingestionType: storage.IngestionTypeFile,
				files: []storage.FileMetadata{tierAFile("a.txt", "a"), tierAFile("b.txt", "b"), tierAFile("c.txt", "c")}}
		},
	})
	if err := r2.IngestRepository(&pb.IngestRequest{
		Source: "local:/tmp/x", SourceId: "acme/clamp", IngestionType: pb.IngestionType_INGESTION_FILE,
	}, &recordingIngestStream{mockIngestStream: mockIngestStream{ctx: context.Background()}}); err != nil {
		t.Fatalf("clamped replication ingest: %v", err)
	}
}

func TestTierAIngestNoDialableNodes(t *testing.T) {
	cfg := DefaultRouterConfig()
	cfg.Transport = transport.FromEnv(tlsx.EnvConfig{Mode: tlsx.ModeRequired})
	nodes := startTierANodes(t, "node-a")
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()
	r.mu.Lock()
	r.nodes["node-a"].client = nil
	r.nodes["node-a"].conn = nil
	r.mu.Unlock()

	installTierAIngestRegistry(t, map[storage.IngestionType]func() storage.IngestionBackend{
		storage.IngestionTypeFile: func() storage.IngestionBackend {
			return &tierAIngestBackend{ingestionType: storage.IngestionTypeFile, files: []storage.FileMetadata{tierAFile("a.txt", "a")}}
		},
	})
	stream := &recordingIngestStream{mockIngestStream: mockIngestStream{ctx: context.Background()}}
	if err := r.IngestRepository(&pb.IngestRequest{
		Source: "local:/tmp/x", SourceId: "acme/nodial", IngestionType: pb.IngestionType_INGESTION_FILE,
	}, stream); err == nil {
		t.Fatal("expected no-dialable-nodes error")
	}
	if !stream.sawStage(pb.IngestProgress_FAILED) {
		t.Fatalf("expected FAILED progress, got %v", stream.stages())
	}
}

func TestTierAIngestRegistrationFailureTolerated(t *testing.T) {
	nodes := startTierANodes(t, "node-a", "node-b")
	nodes[0].failWith("RegisterRepository", errors.New("registration denied"))
	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	installTierAIngestRegistry(t, map[storage.IngestionType]func() storage.IngestionBackend{
		storage.IngestionTypeFile: func() storage.IngestionBackend {
			return &tierAIngestBackend{ingestionType: storage.IngestionTypeFile, files: []storage.FileMetadata{tierAFile("a.txt", "a")}}
		},
	})
	if err := r.IngestRepository(&pb.IngestRequest{
		Source: "local:/tmp/x", SourceId: "acme/regfail", IngestionType: pb.IngestionType_INGESTION_FILE,
	}, &recordingIngestStream{mockIngestStream: mockIngestStream{ctx: context.Background()}}); err != nil {
		t.Fatalf("registration failure should not fail ingest: %v", err)
	}
}

func TestTierAIngestS3AndGuardianBaseURL(t *testing.T) {
	nodes := startTierANodes(t, "node-a")
	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	// S3 ingestion keeps the ref optional and uses the S3 backend.
	installTierAIngestRegistry(t, map[storage.IngestionType]func() storage.IngestionBackend{
		storage.IngestionTypeS3: func() storage.IngestionBackend {
			return &tierAIngestBackend{ingestionType: storage.IngestionTypeS3, files: []storage.FileMetadata{tierAFile("obj", "x")}}
		},
	})
	if err := r.IngestRepository(&pb.IngestRequest{
		Source: "s3://bucket/prefix", SourceId: "acme/s3", IngestionType: pb.IngestionType_INGESTION_S3,
	}, &recordingIngestStream{mockIngestStream: mockIngestStream{ctx: context.Background()}}); err != nil {
		t.Fatalf("s3 ingest: %v", err)
	}

	// A guardian client whose client id equals its principal id supplies the
	// guardian base URL recorded on the repository.
	if _, err := r.RegisterClient(guardianAdminContext(), &pb.RegisterClientRequest{
		ClientId:       "guardian-genomics",
		GuardianConfig: &pb.GuardianConfig{BaseUrl: "http://guardian.local", AuthToken: "gtoken", PrincipalId: "guardian-genomics"},
	}); err != nil {
		t.Fatalf("register guardian: %v", err)
	}
	installTierAIngestRegistry(t, map[storage.IngestionType]func() storage.IngestionBackend{
		storage.IngestionTypeGit: func() storage.IngestionBackend {
			return &tierAIngestBackend{ingestionType: storage.IngestionTypeGit, files: []storage.FileMetadata{tierAFile("partition.yaml", "x")}}
		},
	})
	if err := r.IngestRepository(&pb.IngestRequest{
		Source:          "guardian://genomics",
		SourceId:        "genomics",
		IngestionType:   pb.IngestionType_INGESTION_GUARDIAN,
		IngestionConfig: map[string]string{"guardian_token": "gtoken"},
	}, &recordingIngestStream{mockIngestStream: mockIngestStream{ctx: context.Background()}}); err != nil {
		t.Fatalf("guardian ingest: %v", err)
	}
	storageID := tierAStorageID("guardian/genomics")
	r.mu.RLock()
	repo := r.ingestedRepos[storageID]
	r.mu.RUnlock()
	if repo == nil || repo.guardianURL != "http://guardian.local" {
		t.Fatalf("guardian repo = %+v", repo)
	}
}

func TestTierAWorkspaceStoreClosedErrors(t *testing.T) {
	cfg := DefaultRouterConfig()
	cfg.WorkspaceStateDir = t.TempDir()
	r := NewRouter(cfg, nil)
	defer r.Close()
	r.workspaceJobStore.Close()

	publishEntry := &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{JobId: "p", WorkspaceId: "ws", Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_PUBLISH}}
	bundle := &stagedWorkspaceBundle{bundleID: "b", workspaceID: "ws", data: []byte("d"), bundle: tierATestBundle()}
	if err := r.runWorkspacePublishJob(context.Background(), publishEntry, &pb.PublishWorkspaceRequest{BundleId: "b"}, bundle, func(*pb.WorkspaceSyncEvent) error { return nil }); err == nil {
		t.Fatal("expected publish persistence error")
	}

	pushEntry := &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{JobId: "c", WorkspaceId: "ws", Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_SOURCE_PUSH}}
	commitBundle := &stagedWorkspaceBundle{bundleID: "c", workspaceID: "ws", data: []byte("d"), commitBundle: tierATestCommitBundle()}
	if err := r.runWorkspaceCommitPushJob(context.Background(), pushEntry, &pb.PushWorkspaceCommitsRequest{BundleId: "c"}, "feature/x", commitBundle, func(*pb.WorkspaceSyncEvent) error { return nil }); err == nil {
		t.Fatal("expected push persistence error")
	}

	refreshEntry := &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{JobId: "r", WorkspaceId: "ws", Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_REFRESH}}
	if err := r.runWorkspaceRefreshJob(context.Background(), refreshEntry, &pb.RefreshWorkspaceRequest{}, func(*pb.WorkspaceSyncEvent) error { return nil }); err == nil {
		t.Fatal("expected refresh persistence error")
	}
}

func TestTierAFanoutQueryBudgetDefaults(t *testing.T) {
	nodes := startTierANodes(t, "node-a", "node-b")
	cfg := DefaultRouterConfig()
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()
	// Zero values fall back to defaults inside the fan-out.
	r.config.QueryNodeStartTimeout = 0
	r.config.QueryNodeStragglerGrace = 0
	r.config.QueryNodeIdleTimeout = 0

	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()

	var (
		mu  sync.Mutex
		idx int
	)
	streams := []*tierAMockItemStream{{block: true}, {block: true}}
	query := func(nodeCtx context.Context, _ pb.MonoFSClient) (grpcServerStreamingItem, error) {
		mu.Lock()
		stream := streams[idx%len(streams)]
		idx++
		mu.Unlock()
		stream.ctx = nodeCtx
		return stream, nil
	}
	// Two blocked nodes with a budget-limited start timeout: the fan-out
	// times out and reports that nothing responded.
	if err := r.fanoutQueryItems(ctx, 1, "budget limited", query, func(*pb.QueryResultItem) error { return nil }); err == nil {
		t.Fatal("expected budget-limited fan-out error")
	}
}

func TestTierAFanoutQueryOpenErrors(t *testing.T) {
	nodes := startTierANodes(t, "node-a", "node-b")
	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	var (
		mu  sync.Mutex
		idx int
	)
	query := func(ctx context.Context, _ pb.MonoFSClient) (grpcServerStreamingItem, error) {
		mu.Lock()
		idx++
		n := idx
		mu.Unlock()
		if n == 1 {
			return nil, errors.New("open failed")
		}
		return &tierAMockItemStream{ctx: ctx, items: []*pb.QueryResultItem{tierAItem("2026-01-05T00:00:00Z")}}, nil
	}
	if err := r.fanoutQueryItems(context.Background(), 1, "open error", query, func(*pb.QueryResultItem) error { return nil }); err != nil {
		t.Fatalf("open error fan-out: %v", err)
	}

	// Nil items and empty records are skipped.
	var (
		handledMu sync.Mutex
		handled   int
	)
	idx = 0
	query = func(ctx context.Context, _ pb.MonoFSClient) (grpcServerStreamingItem, error) {
		mu.Lock()
		idx++
		n := idx
		mu.Unlock()
		if n == 1 {
			return &tierAMockItemStream{ctx: ctx}, nil
		}
		return &tierAMockItemStream{ctx: ctx, items: []*pb.QueryResultItem{{}, tierAItem("2026-01-06T00:00:00Z")}}, nil
	}
	if err := r.fanoutQueryItems(context.Background(), 0, "empty items", query, func(*pb.QueryResultItem) error {
		handledMu.Lock()
		handled++
		handledMu.Unlock()
		return nil
	}); err != nil {
		t.Fatalf("empty item fan-out: %v", err)
	}
}
