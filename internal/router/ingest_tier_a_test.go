package router

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/storage"
)

// tierAIngestBackend is a configurable storage.IngestionBackend used to drive
// IngestRepository through its success and failure paths.
type tierAIngestBackend struct {
	ingestionType storage.IngestionType
	files         []storage.FileMetadata
	validateErr   error
	initErr       error
	walkErr       error

	mu          sync.Mutex
	validated   int
	initialized int
	cleaned     int
}

func (b *tierAIngestBackend) Type() storage.IngestionType { return b.ingestionType }

func (b *tierAIngestBackend) Validate(context.Context, string, map[string]string) error {
	b.mu.Lock()
	b.validated++
	b.mu.Unlock()
	return b.validateErr
}

func (b *tierAIngestBackend) Initialize(context.Context, string, map[string]string) error {
	b.mu.Lock()
	b.initialized++
	b.mu.Unlock()
	return b.initErr
}

func (b *tierAIngestBackend) WalkFiles(ctx context.Context, fn func(storage.FileMetadata) error) error {
	if b.walkErr != nil {
		return b.walkErr
	}
	for _, file := range b.files {
		if err := fn(file); err != nil {
			return err
		}
	}
	return nil
}

func (b *tierAIngestBackend) GetMetadata(context.Context, string) (*storage.FileMetadata, error) {
	return nil, errors.New("not found")
}

func (b *tierAIngestBackend) Cleanup() error {
	b.mu.Lock()
	b.cleaned++
	b.mu.Unlock()
	return nil
}

type recordingIngestStream struct {
	mockIngestStream
	mu       sync.Mutex
	progress []*pb.IngestProgress
}

func (s *recordingIngestStream) Send(progress *pb.IngestProgress) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.progress = append(s.progress, progress)
	return nil
}

func (s *recordingIngestStream) stages() []pb.IngestProgress_Stage {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]pb.IngestProgress_Stage, 0, len(s.progress))
	for _, p := range s.progress {
		out = append(out, p.GetStage())
	}
	return out
}

func (s *recordingIngestStream) sawStage(stage pb.IngestProgress_Stage) bool {
	for _, got := range s.stages() {
		if got == stage {
			return true
		}
	}
	return false
}

// installTierAIngestRegistry registers backends for the duration of the test.
func installTierAIngestRegistry(t *testing.T, factories map[storage.IngestionType]func() storage.IngestionBackend) {
	t.Helper()
	original := storage.DefaultRegistry
	registry := storage.NewBackendRegistry()
	for ingestionType, factory := range factories {
		registry.RegisterIngestionBackend(ingestionType, factory)
	}
	storage.DefaultRegistry = registry
	t.Cleanup(func() { storage.DefaultRegistry = original })
}

func tierAFile(path, content string) storage.FileMetadata {
	return storage.FileMetadata{
		Path:        path,
		Size:        uint64(len(content)),
		Mode:        0o644,
		Content:     []byte(content),
		ContentHash: fmt.Sprintf("hash-%s", path),
	}
}

func TestTierAIngestRepositorySuccess(t *testing.T) {
	cfg := DefaultRouterConfig()
	cfg.ReplicationFactor = 2
	nodes := startTierANodes(t, "node-a", "node-b")
	r, byID, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()

	backend := &tierAIngestBackend{
		ingestionType: storage.IngestionTypeFile,
		files: []storage.FileMetadata{
			tierAFile("README.md", "hello"),
			tierAFile("src/main.go", "package main"),
			tierAFile("src/util.go", "package main"),
		},
	}
	installTierAIngestRegistry(t, map[storage.IngestionType]func() storage.IngestionBackend{
		storage.IngestionTypeFile: func() storage.IngestionBackend { return backend },
	})

	stream := &recordingIngestStream{mockIngestStream: mockIngestStream{ctx: context.Background()}}
	err := r.IngestRepository(&pb.IngestRequest{
		Source:        "local:/tmp/example",
		SourceId:      "acme/example",
		IngestionType: pb.IngestionType_INGESTION_FILE,
	}, stream)
	if err != nil {
		t.Fatalf("IngestRepository: %v", err)
	}
	if !stream.sawStage(pb.IngestProgress_CLONING) || !stream.sawStage(pb.IngestProgress_INGESTING) || !stream.sawStage(pb.IngestProgress_COMPLETED) {
		t.Fatalf("missing progress stages: %v", stream.stages())
	}

	storageID := tierAStorageID("acme/example")
	r.mu.RLock()
	repo, ok := r.ingestedRepos[storageID]
	r.mu.RUnlock()
	if !ok {
		t.Fatalf("repository %s was not tracked", storageID)
	}
	if repo.filesCount != 3 {
		t.Fatalf("filesCount = %d, want 3", repo.filesCount)
	}

	registered := 0
	ingested := 0
	for _, node := range byID {
		if len(node.registerRequests) > 0 {
			registered++
		}
		if len(node.ingestBatches) > 0 {
			ingested++
			for _, batch := range node.ingestBatches {
				if batch.GetStorageId() != storageID {
					t.Fatalf("batch storage id = %q", batch.GetStorageId())
				}
				if batch.GetDisplayPath() != "acme/example" {
					t.Fatalf("batch display path = %q", batch.GetDisplayPath())
				}
			}
		}
	}
	if registered != 2 {
		t.Fatalf("registered on %d nodes, want 2", registered)
	}
	if ingested == 0 {
		t.Fatal("no node received a primary ingest batch")
	}
	if backend.validated != 1 || backend.initialized != 1 || backend.cleaned != 1 {
		t.Fatalf("backend calls: validate=%d init=%d cleanup=%d", backend.validated, backend.initialized, backend.cleaned)
	}
}

func TestTierAIngestRepositoryValidationErrors(t *testing.T) {
	cfg := DefaultRouterConfig()
	nodes := startTierANodes(t, "node-a")
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()

	newStream := func() *recordingIngestStream {
		return &recordingIngestStream{mockIngestStream: mockIngestStream{ctx: context.Background()}}
	}

	// Missing source.
	if err := r.IngestRepository(&pb.IngestRequest{}, newStream()); err == nil {
		t.Fatal("expected missing-source error")
	}

	// Guardian requires a partition name.
	if err := r.IngestRepository(&pb.IngestRequest{Source: "guardian://x", IngestionType: pb.IngestionType_INGESTION_GUARDIAN}, newStream()); err == nil {
		t.Fatal("expected guardian source_id error")
	}

	// Guardian partition names may not contain '/'.
	if err := r.IngestRepository(&pb.IngestRequest{Source: "guardian://x", SourceId: "a/b", IngestionType: pb.IngestionType_INGESTION_GUARDIAN}, newStream()); err == nil {
		t.Fatal("expected guardian slash error")
	}

	// Guardian requires a token.
	if err := r.IngestRepository(&pb.IngestRequest{Source: "guardian://x", SourceId: "genomics", IngestionType: pb.IngestionType_INGESTION_GUARDIAN}, newStream()); err == nil {
		t.Fatal("expected guardian token error")
	}

	// Guardian token must match a connected guardian client.
	if err := r.IngestRepository(&pb.IngestRequest{
		Source:          "guardian://x",
		SourceId:        "genomics",
		IngestionType:   pb.IngestionType_INGESTION_GUARDIAN,
		IngestionConfig: map[string]string{"guardian_token": "nope"},
	}, newStream()); err == nil {
		t.Fatal("expected invalid guardian token error")
	}

	// Reserved managed display paths are rejected for non-guardian ingestion.
	if err := r.IngestRepository(&pb.IngestRequest{Source: "https://example.com/x", SourceId: "guardian", IngestionType: pb.IngestionType_INGESTION_GIT}, newStream()); err == nil {
		t.Fatal("expected reserved display path error")
	}
	if err := r.IngestRepository(&pb.IngestRequest{Source: "https://example.com/x", SourceId: "doctor/clinic", IngestionType: pb.IngestionType_INGESTION_GIT}, newStream()); err == nil {
		t.Fatal("expected reserved doctor path error")
	}

	// Invalid git ref.
	if err := r.IngestRepository(&pb.IngestRequest{Source: "https://example.com/x", SourceId: "acme/x", IngestionType: pb.IngestionType_INGESTION_GIT, Ref: "bad ref"}, newStream()); err == nil {
		t.Fatal("expected invalid ref error")
	}

	// Local ingestion can be disabled.
	cfgNoLocal := DefaultRouterConfig()
	cfgNoLocal.AllowLocalIngest = false
	rNoLocal := NewRouter(cfgNoLocal, nil)
	defer rNoLocal.Close()
	rNoLocal.nodes["node-a"] = r.nodes["node-a"]
	if err := rNoLocal.IngestRepository(&pb.IngestRequest{Source: "local:/tmp/x", SourceId: "acme/x", IngestionType: pb.IngestionType_INGESTION_FILE}, newStream()); err == nil {
		t.Fatal("expected local ingestion disabled error")
	}
	rNoLocal.nodes = map[string]*nodeState{}
}

func TestTierAIngestRepositoryWhitelist(t *testing.T) {
	nodes := startTierANodes(t, "node-a")
	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	r.whitelist.SetEnabled(true)
	stream := &recordingIngestStream{mockIngestStream: mockIngestStream{ctx: context.Background()}}
	err := r.IngestRepository(&pb.IngestRequest{Source: "local:/tmp/x", SourceId: "acme/x", IngestionType: pb.IngestionType_INGESTION_FILE}, stream)
	if err == nil {
		t.Fatal("expected whitelist rejection")
	}
}

func TestTierAIngestRepositoryBackendFailures(t *testing.T) {
	newStream := func() *recordingIngestStream {
		return &recordingIngestStream{mockIngestStream: mockIngestStream{ctx: context.Background()}}
	}
	fileReq := func() *pb.IngestRequest {
		return &pb.IngestRequest{Source: "local:/tmp/x", SourceId: "acme/x", IngestionType: pb.IngestionType_INGESTION_FILE}
	}

	t.Run("unknown backend", func(t *testing.T) {
		nodes := startTierANodes(t, "node-a")
		r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
		defer cleanup()
		installTierAIngestRegistry(t, nil)
		stream := newStream()
		if err := r.IngestRepository(fileReq(), stream); err == nil {
			t.Fatal("expected unsupported backend error")
		}
		if !stream.sawStage(pb.IngestProgress_FAILED) {
			t.Fatalf("expected FAILED progress, got %v", stream.stages())
		}
	})

	t.Run("validate failure", func(t *testing.T) {
		nodes := startTierANodes(t, "node-a")
		r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
		defer cleanup()
		installTierAIngestRegistry(t, map[storage.IngestionType]func() storage.IngestionBackend{
			storage.IngestionTypeFile: func() storage.IngestionBackend {
				return &tierAIngestBackend{ingestionType: storage.IngestionTypeFile, validateErr: errors.New("bad source")}
			},
		})
		if err := r.IngestRepository(fileReq(), newStream()); err == nil {
			t.Fatal("expected validation error")
		}
	})

	t.Run("initialize failure", func(t *testing.T) {
		nodes := startTierANodes(t, "node-a")
		r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
		defer cleanup()
		installTierAIngestRegistry(t, map[storage.IngestionType]func() storage.IngestionBackend{
			storage.IngestionTypeFile: func() storage.IngestionBackend {
				return &tierAIngestBackend{ingestionType: storage.IngestionTypeFile, initErr: errors.New("clone failed")}
			},
		})
		if err := r.IngestRepository(fileReq(), newStream()); err == nil {
			t.Fatal("expected initialize error")
		}
	})

	t.Run("walk failure", func(t *testing.T) {
		nodes := startTierANodes(t, "node-a")
		r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
		defer cleanup()
		installTierAIngestRegistry(t, map[storage.IngestionType]func() storage.IngestionBackend{
			storage.IngestionTypeFile: func() storage.IngestionBackend {
				return &tierAIngestBackend{ingestionType: storage.IngestionTypeFile, walkErr: errors.New("walk failed")}
			},
		})
		if err := r.IngestRepository(fileReq(), newStream()); err == nil {
			t.Fatal("expected walk error")
		}
	})

	t.Run("no healthy nodes", func(t *testing.T) {
		r := NewRouter(DefaultRouterConfig(), nil)
		defer r.Close()
		installTierAIngestRegistry(t, map[storage.IngestionType]func() storage.IngestionBackend{
			storage.IngestionTypeFile: func() storage.IngestionBackend {
				return &tierAIngestBackend{ingestionType: storage.IngestionTypeFile}
			},
		})
		if err := r.IngestRepository(fileReq(), newStream()); err == nil {
			t.Fatal("expected no healthy nodes error")
		}
	})

	t.Run("all batches fail", func(t *testing.T) {
		nodes := startTierANodes(t, "node-a")
		nodes[0].failWith("IngestFileBatch", errors.New("disk full"))
		r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
		defer cleanup()
		installTierAIngestRegistry(t, map[storage.IngestionType]func() storage.IngestionBackend{
			storage.IngestionTypeFile: func() storage.IngestionBackend {
				return &tierAIngestBackend{
					ingestionType: storage.IngestionTypeFile,
					files:         []storage.FileMetadata{tierAFile("a.txt", "a")},
				}
			},
		})
		if err := r.IngestRepository(fileReq(), newStream()); err == nil {
			t.Fatal("expected all-batches-failed error")
		}
	})

	t.Run("partial batch failure is tolerated", func(t *testing.T) {
		nodes := startTierANodes(t, "node-a", "node-b")
		nodes[0].failWith("IngestFileBatch", errors.New("transient"))
		r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
		defer cleanup()
		installTierAIngestRegistry(t, map[storage.IngestionType]func() storage.IngestionBackend{
			storage.IngestionTypeFile: func() storage.IngestionBackend {
				return &tierAIngestBackend{
					ingestionType: storage.IngestionTypeFile,
					files: []storage.FileMetadata{
						tierAFile("a.txt", "a"), tierAFile("b.txt", "b"), tierAFile("c.txt", "c"),
						tierAFile("d.txt", "d"), tierAFile("e.txt", "e"),
					},
				}
			},
		})
		// Pin replication off so only primary batches are sent.
		r.config.ReplicationFactor = 1
		if err := r.IngestRepository(fileReq(), newStream()); err != nil {
			t.Fatalf("partial failure should succeed: %v", err)
		}
	})

	t.Run("replica batch failure is tolerated", func(t *testing.T) {
		cfg := DefaultRouterConfig()
		cfg.ReplicationFactor = 2
		nodes := startTierANodes(t, "node-a", "node-b")
		nodes[0].failWith("IngestReplicaBatch", errors.New("replica down"))
		nodes[1].failWith("IngestReplicaBatch", errors.New("replica down"))
		r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
		defer cleanup()
		installTierAIngestRegistry(t, map[storage.IngestionType]func() storage.IngestionBackend{
			storage.IngestionTypeFile: func() storage.IngestionBackend {
				return &tierAIngestBackend{
					ingestionType: storage.IngestionTypeFile,
					files: []storage.FileMetadata{
						tierAFile("a.txt", "a"), tierAFile("b.txt", "b"),
					},
				}
			},
		})
		if err := r.IngestRepository(fileReq(), newStream()); err != nil {
			t.Fatalf("replica failure should be tolerated: %v", err)
		}
	})
}

func TestTierAIngestRepositoryGoModuleAndGuardian(t *testing.T) {
	// Go-module @version convenience: the version suffix becomes the ref and
	// the source is the bare module path.
	nodes := startTierANodes(t, "node-a")
	r, byID, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	backend := &tierAIngestBackend{
		ingestionType: storage.IngestionTypeGit,
		files:         []storage.FileMetadata{tierAFile("go.mod", "module example.com/mod")},
	}
	installTierAIngestRegistry(t, map[storage.IngestionType]func() storage.IngestionBackend{
		storage.IngestionTypeGit: func() storage.IngestionBackend { return backend },
	})

	stream := &recordingIngestStream{mockIngestStream: mockIngestStream{ctx: context.Background()}}
	if err := r.IngestRepository(&pb.IngestRequest{
		Source:        "example.com/mod@v1.2.3",
		IngestionType: pb.IngestionType_INGESTION_GIT,
	}, stream); err != nil {
		t.Fatalf("go-module ingest: %v", err)
	}
	batch := byID["node-a"].ingestBatches[0]
	if batch.GetRef() != "v1.2.3" {
		t.Fatalf("ref = %q, want v1.2.3", batch.GetRef())
	}
	if batch.GetSource() != "example.com/mod" {
		t.Fatalf("source = %q, want example.com/mod", batch.GetSource())
	}

	// Guardian ingestion uses the connected guardian client's base URL.
	r2cfg := DefaultRouterConfig()
	r2 := NewRouter(r2cfg, nil)
	defer r2.Close()
	client, conn := nodes[0].dial(t)
	defer conn.Close()
	r2.nodes["node-a"] = &nodeState{
		info:   &pb.NodeInfo{NodeId: "node-a", Address: nodes[0].addr, Healthy: true, Weight: 1},
		client: client, status: NodeActive,
	}
	if _, err := r2.RegisterClient(guardianAdminContext(), &pb.RegisterClientRequest{
		ClientId:       "guardian-cli",
		GuardianConfig: &pb.GuardianConfig{BaseUrl: "http://guardian.local", AuthToken: "secret"},
	}); err != nil {
		t.Fatalf("RegisterClient: %v", err)
	}
	guardianBackend := &tierAIngestBackend{
		ingestionType: storage.IngestionTypeGit,
		files:         []storage.FileMetadata{tierAFile("partition.yaml", "name: genomics")},
	}
	installTierAIngestRegistry(t, map[storage.IngestionType]func() storage.IngestionBackend{
		storage.IngestionTypeGit: func() storage.IngestionBackend { return guardianBackend },
	})
	stream = &recordingIngestStream{mockIngestStream: mockIngestStream{ctx: context.Background()}}
	err := r2.IngestRepository(&pb.IngestRequest{
		Source:          "guardian://genomics",
		SourceId:        "genomics",
		IngestionType:   pb.IngestionType_INGESTION_GUARDIAN,
		IngestionConfig: map[string]string{"guardian_token": "secret"},
	}, stream)
	if err != nil {
		t.Fatalf("guardian ingest: %v", err)
	}
	guardianStorageID := tierAStorageID("guardian/genomics")
	r2.mu.RLock()
	repo := r2.ingestedRepos[guardianStorageID]
	r2.mu.RUnlock()
	if repo == nil || repo.repoID != "guardian/genomics" {
		t.Fatalf("guardian repo = %+v", repo)
	}
}

func TestTierAIngestRepositoryReingestionTriggersRebalance(t *testing.T) {
	nodes := startTierANodes(t, "node-a")
	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	// The fake node registers the repo on the first ingest; a second ingest
	// for the same storage ID is a re-ingestion. Keep the tracked repo on the
	// current topology so the async rebalance exits immediately.
	storageID := tierAStorageID("acme/reingest")
	r.mu.Lock()
	r.ingestedRepos[storageID] = &ingestedRepo{
		repoID:          "acme/reingest",
		topologyVersion: r.version.Load(),
		rebalanceState:  RebalanceStateStable,
	}
	r.mu.Unlock()

	installTierAIngestRegistry(t, map[storage.IngestionType]func() storage.IngestionBackend{
		storage.IngestionTypeFile: func() storage.IngestionBackend {
			return &tierAIngestBackend{
				ingestionType: storage.IngestionTypeFile,
				files:         []storage.FileMetadata{tierAFile("a.txt", "a")},
			}
		},
	})

	stream := &recordingIngestStream{mockIngestStream: mockIngestStream{ctx: context.Background()}}
	if err := r.IngestRepository(&pb.IngestRequest{
		Source: "local:/tmp/x", SourceId: "acme/reingest", IngestionType: pb.IngestionType_INGESTION_FILE,
	}, stream); err != nil {
		t.Fatalf("re-ingest: %v", err)
	}
}

func TestTierAIngestRepositoryArchiveBuilding(t *testing.T) {
	cfg := DefaultRouterConfig()
	cfg.EncryptionKey = make([]byte, 32) // valid packager key
	nodes := startTierANodes(t, "node-a")
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()

	fake := newTierAFakeFetcher(t)
	defer fake.close()
	attachTierAFetcher(t, r, fake)

	installTierAIngestRegistry(t, map[storage.IngestionType]func() storage.IngestionBackend{
		storage.IngestionTypeFile: func() storage.IngestionBackend {
			return &tierAIngestBackend{
				ingestionType: storage.IngestionTypeFile,
				files: []storage.FileMetadata{
					tierAFile("a.txt", "alpha"),
					tierAFile("b.txt", "beta"),
					// Duplicate content hash must be deduplicated.
					tierAFile("a-copy.txt", "alpha"),
					// Missing hash is skipped.
					{Path: "no-hash.txt", Size: 1},
				},
			}
		},
	})

	stream := &recordingIngestStream{mockIngestStream: mockIngestStream{ctx: context.Background()}}
	if err := r.IngestRepository(&pb.IngestRequest{
		Source: "local:/tmp/x", SourceId: "acme/archives", IngestionType: pb.IngestionType_INGESTION_FILE,
	}, stream); err != nil {
		t.Fatalf("archive ingest: %v", err)
	}
	fake.mu.Lock()
	archiveCount := len(fake.archives)
	fake.mu.Unlock()
	if archiveCount != 1 {
		t.Fatalf("stored %d archives, want 1", archiveCount)
	}
	if !stream.sawStage(pb.IngestProgress_COMPLETED) {
		t.Fatalf("expected COMPLETED, got %v", stream.stages())
	}
}

func TestTierAIngestRepositoryArchiveErrors(t *testing.T) {
	newRouter := func(t *testing.T, key []byte) (*Router, *tierAFakeFetcher, func()) {
		cfg := DefaultRouterConfig()
		cfg.EncryptionKey = key
		nodes := startTierANodes(t, "node-a")
		r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
		fake := newTierAFakeFetcher(t)
		attachTierAFetcher(t, r, fake)
		return r, fake, func() { cleanup(); fake.close() }
	}
	backend := func() storage.IngestionBackend {
		return &tierAIngestBackend{
			ingestionType: storage.IngestionTypeFile,
			files:         []storage.FileMetadata{tierAFile("a.txt", "alpha")},
		}
	}
	installTierAIngestRegistry(t, map[storage.IngestionType]func() storage.IngestionBackend{
		storage.IngestionTypeFile: backend,
	})

	t.Run("invalid encryption key", func(t *testing.T) {
		r, _, cleanup := newRouter(t, []byte("short"))
		defer cleanup()
		err := r.IngestRepository(&pb.IngestRequest{
			Source: "local:/tmp/x", SourceId: "acme/badkey", IngestionType: pb.IngestionType_INGESTION_FILE,
		}, &recordingIngestStream{mockIngestStream: mockIngestStream{ctx: context.Background()}})
		if err == nil {
			t.Fatal("expected invalid encryption key error")
		}
	})

	t.Run("store archive failure", func(t *testing.T) {
		r, fake, cleanup := newRouter(t, make([]byte, 32))
		defer cleanup()
		fake.archiveErr = errors.New("archive store failed")
		err := r.IngestRepository(&pb.IngestRequest{
			Source: "local:/tmp/x", SourceId: "acme/archfail", IngestionType: pb.IngestionType_INGESTION_FILE,
		}, &recordingIngestStream{mockIngestStream: mockIngestStream{ctx: context.Background()}})
		if err == nil {
			t.Fatal("expected archive store error")
		}
	})
}
