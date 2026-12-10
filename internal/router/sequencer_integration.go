package router

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/commitstore"
	"github.com/radryc/monofs/internal/packer"
	"github.com/radryc/monofs/internal/pqcrypto"
	"github.com/radryc/monofs/internal/sequencer"
	"github.com/radryc/monofs/internal/sharding"
	"github.com/radryc/monofs/internal/workspacebundle"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// initSequencer wires the durable sequencer (and, when configured, the
// namespace packer) into the router. Initialization failures disable the
// feature rather than taking down the router; the error is logged loudly.
func (r *Router) initSequencer(logger *slog.Logger) {
	stateDir := strings.TrimSpace(r.config.SequencerStateDir)
	if stateDir == "" && strings.TrimSpace(r.config.WorkspaceStateDir) != "" {
		stateDir = strings.TrimSpace(r.config.WorkspaceStateDir) + "/sequencer"
	}
	if stateDir == "" {
		logger.Error("sequencer enabled but no state directory is configured; disabling")
		return
	}
	store, err := commitstore.Open(stateDir, commitstore.Options{})
	if err != nil {
		logger.Error("failed to open commit store; sequencer disabled", "state_dir", stateDir, "error", err)
		return
	}

	var p *packer.Packer
	if r.config.SequencerApplyNamespace {
		p, err = packer.New(packer.Config{
			Locator: &routerShardLocator{r: r},
			Applier: &routerNamespaceApplier{r: r},
			OnMaterialize: func(repoID, branch string, generation uint64, paths []string) {
				logger.Debug("sequencer namespace materialized",
					"repo", repoID, "branch", branch, "generation", generation, "paths", len(paths))
			},
			OnDirty: func(repoID, branch, reason string) {
				logger.Warn("sequencer namespace behind; replay required",
					"repo", repoID, "branch", branch, "reason", reason)
			},
			OnApplyError: func(repoID, branch, nodeID string, generation uint64, applyErr error) {
				logger.Warn("sequencer namespace apply failed",
					"repo", repoID, "branch", branch, "node", nodeID,
					"generation", generation, "error", applyErr)
			},
		})
		if err != nil {
			_ = store.Close()
			logger.Error("failed to create namespace packer; sequencer disabled", "error", err)
			return
		}
	}

	seq, err := sequencer.New(sequencer.Config{
		WAL:                  store,
		MaxTrackedPaths:      r.config.SequencerMaxTrackedPaths,
		MaxTrackedPathsTotal: r.config.SequencerMaxTrackedPathsTotal,
		GroupCommitLinger:    r.config.SequencerGroupCommitLinger,
		RequireRequestID:     true,
		OnCommit: func(event sequencer.CommitEvent) {
			if p == nil {
				return
			}
			if !p.Enqueue(&sequencer.CommitRecord{
				RepoID:      event.RepoID,
				Branch:      event.Branch,
				Generation:  event.Generation,
				Fence:       event.Fence,
				RequestID:   event.RequestID,
				TimestampNS: event.TimestampNS,
				Deltas:      event.Deltas,
			}) {
				logger.Warn("sequencer commit dropped by packer; namespace will lag",
					"repo", event.RepoID, "branch", event.Branch, "generation", event.Generation)
			}
		},
	})
	if err != nil {
		if p != nil {
			_ = p.Close()
		}
		_ = store.Close()
		logger.Error("failed to create sequencer; disabled", "error", err)
		return
	}

	r.sequencer = seq
	r.packer = p
	r.sequencerStore = store
	logger.Info("commit sequencer enabled",
		"state_dir", stateDir,
		"apply_namespace", r.config.SequencerApplyNamespace,
		"max_tracked_paths", r.config.SequencerMaxTrackedPaths)
}

func (r *Router) closeSequencer() {
	r.sequencerClose.Do(func() {
		if r.packer != nil {
			_ = r.packer.Close()
		}
		if r.sequencer != nil {
			_ = r.sequencer.Close()
		}
		if r.sequencerStore != nil {
			_ = r.sequencerStore.Close()
		}
	})
}

// sequenceSourceCommitBundle assigns durable generations to a verified source
// push and detects OCC conflicts. It mutates each repository's Generation so
// the later push stage can persist the assigned generation.
//
// BaseGeneration is optional for backward compatibility: zero means "use the
// current head", which still catches concurrent in-flight reservations but not
// stale client bases. Clients that want full OCC set it explicitly.
func (r *Router) sequenceSourceCommitBundle(ctx context.Context, bundle *workspacebundle.SourceCommitBundle) error {
	if r.sequencer == nil || bundle == nil {
		return nil
	}
	for commitIdx := range bundle.Commits {
		commit := &bundle.Commits[commitIdx]
		for repoIdx := range commit.Repositories {
			repo := &commit.Repositories[repoIdx]
			deltas, err := deltasFromOperations(repo.Operations)
			if err != nil {
				return status.Errorf(codes.InvalidArgument, "sequencer: %v", err)
			}
			if len(deltas) == 0 {
				// mkdir/symlink/chmod/rename-only commits are handled by the
				// existing pipeline and do not participate in file OCC.
				continue
			}
			base := repo.BaseGeneration
			if base == 0 {
				if head, ok := r.sequencer.Head(repo.StorageID, repo.Branch); ok {
					base = head
				}
			}
			timestamp := commit.CreatedAtUnix * int64(time.Second)
			if timestamp == 0 {
				timestamp = time.Now().UnixNano()
			}
			intent := &sequencer.PushIntent{
				RequestID:      sourceCommitRequestID(commit.ID, repo),
				RepoID:         repo.StorageID,
				Branch:         repo.Branch,
				BaseGeneration: base,
				Author:         commit.AuthorName,
				PrincipalID:    commit.PrincipalID,
				TimestampNS:    timestamp,
				Deltas:         deltas,
			}
			res, err := r.sequencer.Push(ctx, intent)
			if err != nil {
				switch {
				case errors.Is(err, sequencer.ErrConflict):
					return status.Errorf(codes.Aborted,
						"sequencer conflict in %s/%s on %s (head %d)",
						repo.DisplayPath, repo.Branch, strings.Join(res.ConflictingPaths, ", "), res.HeadGeneration)
				case errors.Is(err, sequencer.ErrBaseTooOld):
					return status.Errorf(codes.Aborted,
						"sequencer base generation is too old for %s/%s; refresh and retry",
						repo.DisplayPath, repo.Branch)
				default:
					return status.Errorf(codes.Unavailable, "sequencer: %v", err)
				}
			}
			repo.Generation = res.CommittedGeneration
		}
	}
	return nil
}

// sourceCommitRequestID binds the idempotency key to the exact content of the
// repository commit. A re-upload with the same commit id but different
// operations is a new request, not a replay.
func sourceCommitRequestID(commitID string, repo *workspacebundle.SourceCommitRepository) string {
	t := pqcrypto.NewTranscript("router.source-commit-intent")
	t.WriteString(commitID)
	t.WriteString(repo.StorageID)
	t.WriteString(repo.Branch)
	t.WriteString(repo.BaseCommit)
	t.WriteUint64(repo.BaseGeneration)
	t.WriteUint64(uint64(len(repo.Operations)))
	for _, op := range repo.Operations {
		t.WriteString(op.Kind)
		t.WriteString(op.Path)
		t.WriteUint64(uint64(op.Mode))
		t.WriteString(op.Target)
		t.WriteString(op.BlobDigest)
		t.WriteUint64(op.Size)
		t.WriteBytes(op.Content)
	}
	return repo.StorageID + ":" + hex.EncodeToString(t.Sum())
}

// deltasFromOperations converts workspace operations into sequencer deltas.
func deltasFromOperations(ops []workspacebundle.Operation) ([]sequencer.PathDelta, error) {
	deltas := make([]sequencer.PathDelta, 0, len(ops))
	for _, op := range ops {
		switch op.Kind {
		case workspacebundle.OperationUpsert:
			digest := strings.TrimSpace(op.BlobDigest)
			size := op.Size
			if digest == "" {
				if op.Content == nil {
					if op.Size > 0 {
						return nil, fmt.Errorf("upsert %q has size %d but neither inline content nor blob_digest", op.Path, op.Size)
					}
					// An omitted content field with size 0 is an empty file.
					digest = pqcrypto.ContentAddress(nil)
				} else {
					digest = pqcrypto.ContentAddress(op.Content)
					size = uint64(len(op.Content))
				}
			} else if size == 0 && op.Content != nil {
				size = uint64(len(op.Content))
			}
			mode := op.Mode
			if mode < 0 || mode > 0o7777 {
				return nil, fmt.Errorf("upsert %q has invalid mode %d", op.Path, mode)
			}
			deltas = append(deltas, sequencer.PathDelta{
				CanonicalPath: op.Path,
				Op:            sequencer.DeltaModify,
				BlobDigest:    digest,
				Mode:          uint32(mode),
				Size:          size,
			})
		case workspacebundle.OperationDelete:
			deltas = append(deltas, sequencer.PathDelta{
				CanonicalPath: op.Path,
				Op:            sequencer.DeltaDelete,
			})
		default:
			// Directory/symlink/rename/chmod operations do not carry a file
			// blob and are applied by the existing source-push pipeline.
		}
	}
	return deltas, nil
}

// routerShardLocator maps a path to the active server node using the same HRW
// key as the read path (storageID:path).
type routerShardLocator struct {
	r *Router
}

func (l *routerShardLocator) NodeForPath(repoID, _, canonicalPath string) string {
	nodes := l.r.activeShardingNodes()
	if len(nodes) == 0 {
		return ""
	}
	ranked := sharding.NewHRW(nodes).GetNodes(repoID+":"+canonicalPath, 1)
	if len(ranked) == 0 {
		return ""
	}
	return ranked[0].ID
}

func (r *Router) activeShardingNodes() []sharding.Node {
	r.mu.RLock()
	defer r.mu.RUnlock()
	nodes := make([]sharding.Node, 0, len(r.nodes))
	for _, state := range r.nodes {
		if state == nil || state.info == nil || !state.info.Healthy || state.status != NodeActive {
			continue
		}
		nodes = append(nodes, sharding.Node{
			ID:      state.info.NodeId,
			Address: state.info.Address,
			Weight:  state.info.Weight,
			Healthy: true,
		})
	}
	return nodes
}

// routerNamespaceApplier materializes coalesced deltas on a server node. It is
// deliberately idempotent: re-applying a batch rewrites the same metadata and
// ignores already-deleted paths.
type routerNamespaceApplier struct {
	r *Router
}

func (a *routerNamespaceApplier) BatchApply(ctx context.Context, nodeID, repoID, branch string, fromGen, toGen uint64, deltas []sequencer.PathDelta) error {
	r := a.r
	r.mu.RLock()
	state := r.nodes[nodeID]
	var client pb.MonoFSClient
	if state != nil {
		client = state.client
	}
	repo := r.ingestedRepos[repoID]
	displayPath := repoID
	source := ""
	ref := branch
	if repo != nil {
		if repo.repoID != "" {
			displayPath = repo.repoID
		}
		source = repo.repoURL
		if repo.branch != "" {
			ref = repo.branch
		}
	}
	r.mu.RUnlock()
	if client == nil {
		return fmt.Errorf("packer: node %q has no active client", nodeID)
	}

	files := make([]*pb.FileMetadata, 0, len(deltas))
	var deletes []string
	for _, delta := range deltas {
		switch delta.Op {
		case sequencer.DeltaAdd, sequencer.DeltaModify:
			files = append(files, &pb.FileMetadata{
				Path:        delta.CanonicalPath,
				Ref:         ref,
				Size:        delta.Size,
				Mode:        delta.Mode,
				BlobHash:    delta.BlobDigest,
				Source:      source,
				StorageId:   repoID,
				DisplayPath: displayPath,
			})
		case sequencer.DeltaDelete:
			deletes = append(deletes, delta.CanonicalPath)
		}
	}

	if len(files) > 0 {
		resp, err := client.IngestFileBatch(ctx, &pb.IngestFileBatchRequest{
			Files:       files,
			StorageId:   repoID,
			DisplayPath: displayPath,
			Source:      source,
			Ref:         ref,
		})
		if err != nil {
			return fmt.Errorf("packer: ingest %d..%d on %s: %w", fromGen, toGen, nodeID, err)
		}
		if resp == nil || !resp.Success {
			msg := "unknown error"
			if resp != nil {
				msg = resp.ErrorMessage
			}
			return fmt.Errorf("packer: ingest %d..%d on %s: %s", fromGen, toGen, nodeID, msg)
		}
	}
	for _, path := range deletes {
		resp, err := client.DeleteFile(ctx, &pb.DeleteFileRequest{StorageId: repoID, FilePath: path})
		if err != nil {
			return fmt.Errorf("packer: delete %q on %s: %w", path, nodeID, err)
		}
		if resp != nil && !resp.Success && !strings.Contains(strings.ToLower(resp.Message), "not found") {
			return fmt.Errorf("packer: delete %q on %s: %s", path, nodeID, resp.Message)
		}
	}
	return nil
}
