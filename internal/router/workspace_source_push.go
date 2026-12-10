package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/pqcrypto"
	"github.com/radryc/monofs/internal/router/workspacepolicy"
	"github.com/radryc/monofs/internal/workspacebundle"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (r *Router) UploadWorkspaceCommitBundle(stream grpc.ClientStreamingServer[pb.WorkspaceBundleChunk, pb.UploadWorkspaceBundleResponse]) error {
	var buf bytes.Buffer
	workspaceID := ""
	for {
		chunk, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if chunk.GetWorkspaceId() != "" {
			if workspaceID != "" && workspaceID != chunk.GetWorkspaceId() {
				return fmt.Errorf("workspace_id changed within commit bundle upload")
			}
			workspaceID = chunk.GetWorkspaceId()
		}
		if len(chunk.GetData()) > 0 {
			if _, err := buf.Write(chunk.GetData()); err != nil {
				return fmt.Errorf("buffer source commit bundle: %w", err)
			}
		}
	}
	if buf.Len() == 0 {
		return fmt.Errorf("source commit bundle is empty")
	}
	bundle, err := workspacebundle.ParseSourceCommitBundle(buf.Bytes())
	if err != nil {
		return err
	}
	if err := r.verifySourceCommitBundle(bundle); err != nil {
		return err
	}
	if err := r.sequenceSourceCommitBundle(stream.Context(), bundle); err != nil {
		return err
	}
	// Re-marshal so the fetcher and later push stages receive the assigned
	// generations. The bundle signature covers the structured transcript, not
	// the JSON byte layout, so re-encoding is safe.
	sequenced, err := json.Marshal(bundle)
	if err != nil {
		return status.Errorf(codes.Internal, "encode sequenced source commit bundle: %v", err)
	}
	buf.Reset()
	if _, err := buf.Write(sequenced); err != nil {
		return status.Errorf(codes.Internal, "buffer sequenced source commit bundle: %v", err)
	}
	if workspaceID == "" {
		workspaceID = bundle.WorkspaceID
	}
	if workspaceID != bundle.WorkspaceID {
		return fmt.Errorf("uploaded workspace_id %q does not match bundle workspace_id %q", workspaceID, bundle.WorkspaceID)
	}

	bundleID := fmt.Sprintf("wcommit-%d", time.Now().UnixNano())
	entry := &stagedWorkspaceBundle{
		bundleID:     bundleID,
		workspaceID:  workspaceID,
		data:         append([]byte(nil), buf.Bytes()...),
		commitBundle: bundle,
		createdAt:    time.Now(),
		expiresAt:    time.Now().Add(workspaceBundleTTL),
	}
	if err := r.storeWorkspaceBundle(entry); err != nil {
		return err
	}
	routerWorkspaceSyncBundleBytesTotal.Add(float64(len(entry.data)))

	return stream.SendAndClose(&pb.UploadWorkspaceBundleResponse{
		BundleId:        bundleID,
		WorkspaceId:     workspaceID,
		BytesReceived:   int64(len(entry.data)),
		RepositoryCount: int32(len(bundle.RepositoryRefs())),
		ExpiresAtUnix:   entry.expiresAt.Unix(),
	})
}

// verifySourceCommitBundle enforces the hybrid Ed25519 + ML-DSA-65 signature
// on a source push. Deployments migrate in two steps: configure a verifier key
// set first (unsigned pushes are logged and accepted), then set
// PQRequireCommitSignature=true to reject them.
func (r *Router) verifySourceCommitBundle(bundle *workspacebundle.SourceCommitBundle) error {
	if r.config.PQVerifier == nil {
		if r.config.PQRequireCommitSignature {
			return status.Error(codes.FailedPrecondition, "source push signature required but no PQ verifier is configured")
		}
		return nil
	}
	err := bundle.VerifySignature(r.config.PQVerifier)
	if err == nil {
		return nil
	}
	if errors.Is(err, pqcrypto.ErrMissingSignature) {
		if r.config.PQRequireCommitSignature {
			return status.Error(codes.Unauthenticated, "source push is missing a hybrid signature")
		}
		r.logger.Warn("accepting unsigned source push in migration mode",
			"workspace_id", bundle.WorkspaceID,
			"principal_id", bundle.PrincipalID,
			"commits", len(bundle.Commits))
		return nil
	}
	return status.Errorf(codes.Unauthenticated, "source push signature rejected: %v", err)
}

func (r *Router) PushWorkspaceCommits(req *pb.PushWorkspaceCommitsRequest, stream pb.MonoFSRouter_PushWorkspaceCommitsServer) error {
	start := time.Now()
	actionLabel := workspaceSyncActionMetricLabel(pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_SOURCE_PUSH)
	bundleEntry := r.getWorkspaceBundle(req.GetBundleId())
	if bundleEntry == nil || bundleEntry.commitBundle == nil {
		return fmt.Errorf("source commit bundle not found: %s", req.GetBundleId())
	}
	if req.GetWorkspaceId() != "" && req.GetWorkspaceId() != bundleEntry.workspaceID {
		return fmt.Errorf("source push workspace_id %q does not match bundle workspace_id %q", req.GetWorkspaceId(), bundleEntry.workspaceID)
	}
	logicalBranch, err := resolveSourcePushLogicalBranch(req.GetLogicalBranch(), bundleEntry.commitBundle)
	if err != nil {
		return err
	}

	job := r.newWorkspaceCommitPushJob(req, bundleEntry.commitBundle, logicalBranch, extractClientID(stream.Context()))

	pushMode := resolveSourcePushMode(req.GetSourcePushMode(), r.config.SourcePushMode)
	policyResult, err := r.evalPolicy(&workspacepolicy.EvaluationRequest{
		PrincipalID:   job.GetRequestedByClientId(),
		WorkspaceID:   job.GetWorkspaceId(),
		LogicalBranch: logicalBranch,
		RepositoryIDs: storageIDsFromSourceBundle(bundleEntry.commitBundle),
		Action:        workspacepolicy.ActionSourcePush,
		PushMode:      pushMode,
	})
	if err != nil {
		return err
	}
	if policyResult.Effect != workspacepolicy.EffectAllow {
		job.State = pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_FAILED
		job.FinishedAtUnix = time.Now().Unix()
		job.ErrorMessage = fmt.Sprintf("policy denied: %s", policyResult.Reason)
		entry := &workspaceSyncJobEntry{job: job}
		if err := r.storeWorkspaceSyncJob(entry); err != nil {
			return err
		}
		routerWorkspaceSyncJobsTotal.WithLabelValues(actionLabel, "denied").Inc()
		return stream.Send(&pb.WorkspaceSyncEvent{
			EventType: pb.WorkspaceSyncEventType_WORKSPACE_SYNC_EVENT_JOB_COMPLETED,
			Job:       job,
			Message:   fmt.Sprintf("push denied by policy: %s", policyResult.Reason),
		})
	}

	// Subtree-ownership review gate (Phase 3 VCS governance). Only enforced
	// when configured; denies direct pushes into subtrees the principal does
	// not maintain.
	if err := r.enforceOwnershipGate(stream.Context(), logicalBranch, bundleEntry.commitBundle); err != nil {
		job.State = pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_FAILED
		job.FinishedAtUnix = time.Now().Unix()
		job.ErrorMessage = err.Error()
		entry := &workspaceSyncJobEntry{job: job}
		if err := r.storeWorkspaceSyncJob(entry); err != nil {
			return err
		}
		routerWorkspaceSyncJobsTotal.WithLabelValues(actionLabel, "denied").Inc()
		return stream.Send(&pb.WorkspaceSyncEvent{
			EventType: pb.WorkspaceSyncEventType_WORKSPACE_SYNC_EVENT_JOB_COMPLETED,
			Job:       job,
			Message:   fmt.Sprintf("push denied by ownership gate: %s", err.Error()),
		})
	}

	entry := &workspaceSyncJobEntry{job: job}
	if err := r.storeWorkspaceSyncJob(entry); err != nil {
		return err
	}
	routerWorkspaceSyncJobsTotal.WithLabelValues(actionLabel, "started").Inc()
	routerWorkspaceSyncActiveJobs.WithLabelValues(actionLabel).Inc()
	defer routerWorkspaceSyncActiveJobs.WithLabelValues(actionLabel).Dec()
	defer func() {
		resultLabel := workspaceSyncResultLabel(entry.snapshot().GetState())
		routerWorkspaceSyncDurationSeconds.WithLabelValues(actionLabel, resultLabel).Observe(time.Since(start).Seconds())
	}()

	if err := stream.Send(&pb.WorkspaceSyncEvent{
		EventType: pb.WorkspaceSyncEventType_WORKSPACE_SYNC_EVENT_JOB_ACCEPTED,
		Job:       entry.snapshot(),
		Message:   "workspace source push job accepted",
	}); err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(stream.Context())
	entry.mu.Lock()
	entry.cancel = cancel
	entry.mu.Unlock()
	defer cancel()

	if err := r.runWorkspaceCommitPushJob(ctx, entry, req, logicalBranch, bundleEntry, func(event *pb.WorkspaceSyncEvent) error {
		return stream.Send(event)
	}); err != nil {
		return err
	}
	return nil
}

func (r *Router) runWorkspaceCommitPushJob(ctx context.Context, entry *workspaceSyncJobEntry, req *pb.PushWorkspaceCommitsRequest, logicalBranch string, bundleEntry *stagedWorkspaceBundle, send func(*pb.WorkspaceSyncEvent) error) error {
	actionLabel := workspaceSyncActionMetricLabel(pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_SOURCE_PUSH)
	if err := r.updateWorkspaceSyncJob(entry, func(job *pb.WorkspaceSyncJob) {
		job.State = pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_RUNNING
		job.StartedAtUnix = time.Now().Unix()
	}); err != nil {
		return err
	}
	if err := send(&pb.WorkspaceSyncEvent{
		EventType: pb.WorkspaceSyncEventType_WORKSPACE_SYNC_EVENT_JOB_STARTED,
		Job:       entry.snapshot(),
		Message:   "workspace source push job started",
	}); err != nil {
		return err
	}

	fetcherClient := r.getFetcherClient()
	if fetcherClient == nil {
		if err := r.failWorkspaceSyncJob(entry, workspaceSyncActionMetricLabel(pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_SOURCE_PUSH), "fetcher cluster not configured"); err != nil {
			return err
		}
		return sendWorkspaceSyncTerminalEvent(send, entry, "workspace source push job failed")
	}
	defer func() {
		_ = fetcherClient.DiscardWorkspaceBundle(context.Background(), bundleEntry.workspaceID, req.GetBundleId())
	}()

	if _, err := fetcherClient.StageWorkspaceCommitBundle(ctx, req.GetBundleId(), bundleEntry.workspaceID, bundleEntry.data); err != nil {
		if err2 := r.failWorkspaceSyncJob(entry, workspaceSyncActionMetricLabel(pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_SOURCE_PUSH), err.Error()); err2 != nil {
			return err2
		}
		return sendWorkspaceSyncTerminalEvent(send, entry, "workspace source push job failed")
	}

	pushMode := resolveSourcePushMode(req.GetSourcePushMode(), r.config.SourcePushMode)
	pushResults, err := fetcherClient.StartWorkspaceCommitPush(ctx, &pb.StartWorkspaceCommitPushRequest{
		JobId:          entry.snapshot().GetJobId(),
		WorkspaceId:    bundleEntry.workspaceID,
		BundleId:       req.GetBundleId(),
		LogicalBranch:  logicalBranch,
		SourcePushMode: pushMode,
	})
	if err != nil {
		if err2 := r.failWorkspaceSyncJob(entry, workspaceSyncActionMetricLabel(pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_SOURCE_PUSH), err.Error()); err2 != nil {
			return err2
		}
		return sendWorkspaceSyncTerminalEvent(send, entry, "workspace source push job failed")
	}

	for _, progress := range pushResults {
		select {
		case <-ctx.Done():
			if err := r.cancelWorkspaceSyncJob(entry); err != nil {
				return err
			}
			return sendWorkspaceSyncTerminalEvent(send, entry, "workspace source push job cancelled")
		default:
		}

		repoResult := workspaceRepositoryResultFromPublish(progress, actionLabel)
		if generation := generationForSourceRepo(bundleEntry.commitBundle, repoResult.GetStorageId(), repoResult.GetBranch()); generation > 0 {
			repoResult.Generation = generation
		}

		// Non-direct branch strategies push to review branches; open a
		// pull request for each such repository automatically.
		r.attachPullRequest(ctx, repoResult, bundleEntry.commitBundle, entry.snapshot().GetJobId())

		// The cluster content for a PUBLISHED repository reflects the pushed
		// overlay state; re-index search so it tracks the push.
		if repoResult.GetStatus() == pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_PUBLISHED {
			r.triggerSearchReindex(repoResult.GetStorageId(), repoResult.GetDisplayPath(), repoResult.GetRepoUrl(), repoResult.GetBranch(), "source_push")
		}

		if err := r.updateWorkspaceSyncRepository(entry, repoResult); err != nil {
			return err
		}

		if err := r.appendPushOutcome(ctx, &pb.PushOutcome{
			PushOutcomeId:      fmt.Sprintf("%s:%s", entry.job.GetJobId(), repoResult.GetStorageId()),
			JobId:              entry.job.GetJobId(),
			WorkspaceId:        entry.job.GetWorkspaceId(),
			RepoStorageId:      repoResult.GetStorageId(),
			Branch:             repoResult.GetBranch(),
			PushMode:           pushMode,
			UpstreamCommitHash: repoResult.GetPushedCommit(),
			LocalCommitIds:     entry.job.GetLocalCommitIds(),
			Status:             pushStatusFromRepositoryResult(repoResult),
		}); err != nil {
			if err2 := r.failWorkspaceSyncJob(entry, workspaceSyncActionMetricLabel(pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_SOURCE_PUSH), "failed to persist push outcome: "+err.Error()); err2 != nil {
				return err2
			}
			return sendWorkspaceSyncTerminalEvent(send, entry, "workspace source push job failed")
		}
		if err := send(&pb.WorkspaceSyncEvent{
			EventType:  workspaceEventTypeForRepository(repoResult),
			Job:        entry.snapshot(),
			Repository: cloneWorkspaceSyncRepositoryResult(repoResult),
			Message:    repoResult.GetMessage(),
		}); err != nil {
			return err
		}
	}

	if err := r.finalizeWorkspaceSyncJob(entry); err != nil {
		return err
	}
	routerWorkspaceSyncJobsTotal.WithLabelValues(workspaceSyncActionMetricLabel(pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_SOURCE_PUSH), workspaceSyncResultLabel(entry.snapshot().GetState())).Inc()
	return sendWorkspaceSyncTerminalEvent(send, entry, "workspace source push job completed")
}

func (r *Router) newWorkspaceCommitPushJob(req *pb.PushWorkspaceCommitsRequest, bundle *workspacebundle.SourceCommitBundle, logicalBranch, clientID string) *pb.WorkspaceSyncJob {
	jobID := fmt.Sprintf("wsync-%d", time.Now().UnixNano())
	repositoriesTotal := 0
	workspaceID := req.GetWorkspaceId()
	localCommitIDs := []string(nil)
	if bundle != nil {
		repositoriesTotal = len(bundle.RepositoryRefs())
		localCommitIDs = bundle.LocalCommitIDs()
		if workspaceID == "" {
			workspaceID = bundle.WorkspaceID
		}
	}
	return &pb.WorkspaceSyncJob{
		JobId:               jobID,
		WorkspaceId:         workspaceID,
		Action:              pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_SOURCE_PUSH,
		State:               pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_QUEUED,
		RequestedByClientId: clientID,
		CreatedAtUnix:       time.Now().Unix(),
		Summary:             &pb.WorkspaceSyncSummary{RepositoriesTotal: int32(repositoriesTotal)},
		BundleId:            req.GetBundleId(),
		LogicalBranch:       logicalBranch,
		LocalCommitIds:      localCommitIDs,
	}
}

func resolveSourcePushLogicalBranch(requested string, bundle *workspacebundle.SourceCommitBundle) (string, error) {
	bundleBranch := ""
	if bundle != nil {
		bundleBranch = strings.TrimSpace(bundle.LogicalBranch)
	}
	requested = strings.TrimSpace(requested)
	if requested != "" && bundleBranch != "" && requested != bundleBranch {
		return "", fmt.Errorf("source push logical_branch %q does not match bundle logical_branch %q", requested, bundleBranch)
	}
	if requested != "" {
		return requested, nil
	}
	return bundleBranch, nil
}

const (
	sourcePushModeSquash   = "squash"
	sourcePushModePreserve = "preserve"
)

func resolveSourcePushMode(requested pb.SourcePushMode, configDefault string) string {
	if requested == pb.SourcePushMode_SOURCE_PUSH_MODE_PRESERVE {
		return sourcePushModePreserve
	}
	if requested == pb.SourcePushMode_SOURCE_PUSH_MODE_SQUASH {
		return sourcePushModeSquash
	}
	requestedStr := strings.TrimSpace(strings.ToLower(configDefault))
	if requestedStr == sourcePushModePreserve {
		return sourcePushModePreserve
	}
	return sourcePushModeSquash
}

// generationForSourceRepo returns the highest generation assigned to a
// repository (optionally on a specific branch) in the uploaded bundle.
func generationForSourceRepo(bundle *workspacebundle.SourceCommitBundle, storageID, branch string) uint64 {
	if bundle == nil {
		return 0
	}
	storageID = strings.TrimSpace(storageID)
	branch = strings.TrimSpace(branch)
	var generation uint64
	for _, commit := range bundle.Commits {
		for _, repo := range commit.Repositories {
			if strings.TrimSpace(repo.StorageID) != storageID {
				continue
			}
			if branch != "" && strings.TrimSpace(repo.Branch) != branch {
				continue
			}
			if repo.Generation > generation {
				generation = repo.Generation
			}
		}
	}
	return generation
}

func storageIDsFromSourceBundle(bundle *workspacebundle.SourceCommitBundle) []string {
	if bundle == nil {
		return nil
	}
	seen := make(map[string]bool)
	var ids []string
	for _, c := range bundle.Commits {
		for _, r := range c.Repositories {
			if r.StorageID != "" && !seen[r.StorageID] {
				seen[r.StorageID] = true
				ids = append(ids, r.StorageID)
			}
		}
	}
	return ids
}

func pushStatusFromRepositoryResult(repo *pb.WorkspaceSyncRepositoryResult) string {
	switch repo.GetStatus() {
	case pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_PUBLISHED:
		return "pushed"
	case pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_CONFLICT:
		return "conflict"
	default:
		return "failed"
	}
}
