package router

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"path"
	"strings"
	"sync"
	"syscall"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/router/guardian"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type guardianLogicalChangeSubscriber struct {
	id                 uint64
	logicalPrefixes    []string
	includeInlineBytes bool
	events             chan *pb.GuardianChangeEvent
}

type guardianUpsertGroup struct {
	displayPath string
	storageID   string
	files       []*pb.FileMetadata
}

type guardianUpsertPlan struct {
	write      *pb.GuardianPathWrite
	mapped     guardianPhysicalPath
	changeType pb.ChangeType
}

type guardianDeletePlan struct {
	deleteReq    *pb.GuardianPathDelete
	mapped       guardianPhysicalPath
	existing     *guardian.Record
	content      []byte
	changeType   pb.ChangeType
	physicalPath string
	isDir        bool
	deleteRepo   bool
	needsDelete  bool
}

func guardianRepoStorageBackend(displayPath string) string {
	if displayPath == "guardian-system" || displayPath == "atlas" {
		return "kvs"
	}
	return ""
}

func applyGuardianRepoStorageBackend(req *pb.RegisterRepositoryRequest) *pb.RegisterRepositoryRequest {
	if req == nil {
		return nil
	}
	storageBackend := guardianRepoStorageBackend(req.GetDisplayPath())
	if storageBackend == "" {
		return req
	}
	if req.FetchConfig == nil {
		req.FetchConfig = make(map[string]string, 1)
	}
	req.FetchConfig["storage_backend"] = storageBackend
	if req.IngestionConfig == nil {
		req.IngestionConfig = make(map[string]string, 1)
	}
	req.IngestionConfig["storage_backend"] = storageBackend
	return req
}

func (r *Router) UpsertGuardianPathsStream(stream grpc.ClientStreamingServer[pb.GuardianPathWriteChunk, pb.UpsertGuardianPathsResponse]) error {
	var allWrites []*pb.GuardianPathWrite
	var token string
	var mutationCtx *pb.GuardianMutationContext

	for {
		chunk, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return status.Errorf(codes.Internal, "recv chunk: %v", err)
		}
		if token == "" && chunk.GetGuardianToken() != "" {
			token = chunk.GetGuardianToken()
		}
		if mutationCtx == nil && chunk.GetContext() != nil {
			mutationCtx = chunk.GetContext()
		}
		allWrites = append(allWrites, chunk.GetWrites()...)
		if chunk.GetIsLast() {
			break
		}
	}

	if len(allWrites) == 0 {
		return status.Error(codes.InvalidArgument, "at least one write is required")
	}

	req := &pb.UpsertGuardianPathsRequest{
		GuardianToken: token,
		Writes:        allWrites,
		Context:       mutationCtx,
	}
	resp, err := r.processGuardianUpsert(stream.Context(), req)
	if err != nil {
		return err
	}
	return stream.SendAndClose(resp)
}

func (r *Router) UpsertGuardianPaths(ctx context.Context, req *pb.UpsertGuardianPathsRequest) (*pb.UpsertGuardianPathsResponse, error) {
	return r.processGuardianUpsert(ctx, req)
}

func guardianRetryable(err error) bool {
	if err == nil {
		return false
	}
	switch status.Code(err) {
	case codes.Unavailable, codes.Aborted, codes.Canceled, codes.DeadlineExceeded, codes.Internal:
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not the leader") ||
		strings.Contains(msg, "leadership") ||
		strings.Contains(msg, "context canceled") ||
		strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "unavailable")
}

// retryGuardianRPC retries transient node/leader failures with jittered
// exponential backoff. It returns the number of retries performed.
func retryGuardianRPC(ctx context.Context, attempts int, fn func(context.Context) error) (int, error) {
	if attempts <= 0 {
		attempts = 1
	}
	var last error
	for attempt := 0; attempt < attempts; attempt++ {
		last = fn(ctx)
		if last == nil || !guardianRetryable(last) {
			return attempt, last
		}
		guardianUpsertRetriesTotal.Inc()
		if attempt == attempts-1 {
			break
		}
		delay := time.Duration(100*(1<<attempt)) * time.Millisecond
		if delay > 2*time.Second {
			delay = 2 * time.Second
		}
		delay += time.Duration(rand.IntN(100)) * time.Millisecond
		select {
		case <-ctx.Done():
			return attempt, ctx.Err()
		case <-time.After(delay):
		}
	}
	return attempts - 1, last
}

func (r *Router) processGuardianUpsert(ctx context.Context, req *pb.UpsertGuardianPathsRequest) (*pb.UpsertGuardianPathsResponse, error) {
	principal, ok := r.authenticateGuardianMutation(req.GetGuardianToken(), req.GetContext())
	if !ok {
		return nil, status.Error(codes.PermissionDenied, "invalid guardian token")
	}
	if len(req.GetWrites()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "at least one write is required")
	}

	if err := r.requireGuardianCoordinator(); err != nil {
		return nil, err
	}

	type pendingWrite struct {
		write  *pb.GuardianPathWrite
		mapped guardianPhysicalPath
	}
	pending := make([]pendingWrite, 0, len(req.GetWrites()))
	displayPaths := make([]string, 0, len(req.GetWrites()))
	for _, write := range req.GetWrites() {
		mapped, err := mapGuardianLogicalPath(write.GetLogicalPath())
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid logical path %q: %v", write.GetLogicalPath(), err)
		}
		if mapped.RelativePath == "" {
			return nil, status.Errorf(codes.InvalidArgument, "logical path %q must target a file", write.GetLogicalPath())
		}
		if err := authorizeGuardianMutation(principal, mapped.LogicalPath, false); err != nil {
			return nil, status.Error(codes.PermissionDenied, err.Error())
		}
		pending = append(pending, pendingWrite{write: write, mapped: mapped})
		displayPaths = append(displayPaths, mapped.DisplayPath)
	}

	// Serialize check -> node apply -> version commit for the affected
	// display paths only. Cross-router serialization is handled by the
	// coordinator lease and the KVS-backed version store.
	unlockMutations := r.lockGuardianMutations(displayPaths...)
	defer unlockMutations()
	if err := r.requireGuardianCoordinator(); err != nil {
		return nil, err
	}

	now := time.Now()
	batchRevisionID := guardianBatchRevisionID(now)
	committedAt := now.Unix()
	correlationID := ""
	reason := ""
	if req.GetContext() != nil {
		correlationID = req.GetContext().GetCorrelationId()
		reason = req.GetContext().GetReason()
	}

	plans := make([]guardianUpsertPlan, 0, len(pending))
	groups := make(map[string]*guardianUpsertGroup)
	for _, item := range pending {
		write := item.write
		mapped := item.mapped

		current, exists, currentErr := r.guardianVersions.CurrentVersionWithError(mapped.LogicalPath)
		if currentErr != nil {
			return nil, status.Errorf(codes.Unavailable, "guardian version store unavailable: %v", currentErr)
		}
		exists = exists && current != nil && !current.Tombstone
		switch expected := strings.TrimSpace(write.GetExpectedVersionId()); expected {
		case "":
		case "absent":
			if exists {
				return nil, status.Errorf(codes.AlreadyExists, "logical path %q already exists", mapped.LogicalPath)
			}
		default:
			if !exists || current.VersionID != expected {
				return nil, status.Errorf(codes.FailedPrecondition, "logical path %q current version mismatch", mapped.LogicalPath)
			}
		}

		changeType := pb.ChangeType_ADDED
		if exists {
			changeType = pb.ChangeType_MODIFIED
		}
		group := groups[mapped.DisplayPath]
		if group == nil {
			group = &guardianUpsertGroup{
				displayPath: mapped.DisplayPath,
				storageID:   mapped.StorageID,
			}
			groups[mapped.DisplayPath] = group
		}
		groupSource := principal.BaseURL
		if strings.TrimSpace(groupSource) == "" {
			groupSource = "guardian-path-api"
		}
		var backendMetadata map[string]string
		if storageBackend := guardianRepoStorageBackend(mapped.DisplayPath); storageBackend != "" {
			backendMetadata = map[string]string{"storage_backend": storageBackend}
		}
		group.files = append(group.files, &pb.FileMetadata{
			Path:            mapped.RelativePath,
			StorageId:       mapped.StorageID,
			DisplayPath:     mapped.DisplayPath,
			Size:            uint64(len(write.GetContent())),
			Mtime:           committedAt,
			Mode:            0o644,
			BlobHash:        guardianContentHash(write.GetContent()),
			Source:          groupSource,
			InlineContent:   append([]byte(nil), write.GetContent()...),
			SourceType:      pb.IngestionType_INGESTION_GUARDIAN,
			FetchType:       pb.SourceType_SOURCE_TYPE_BLOB,
			BackendMetadata: backendMetadata,
		})
		plans = append(plans, guardianUpsertPlan{
			write:      write,
			mapped:     mapped,
			changeType: changeType,
		})
	}

	if err := r.applyGuardianUpsertGroups(ctx, groups, principal); err != nil {
		return nil, guardianUpsertStatus(err)
	}

	// Re-index search for affected guardian partitions, debounced per
	// storageID so bursts of writes coalesce into a single re-index. Off by
	// default: guardian partitions have no clonable upstream git remote, so
	// the indexer would fail cloning them.
	if r.config.SearchIndexGuardian {
		for _, group := range groups {
			r.requestSearchReindexDebounced(group.storageID, group.displayPath, "guardian://"+group.displayPath, "main", "guardian_upsert")
		}
	}

	changes := make([]guardian.Commit, 0, len(plans))
	for _, plan := range plans {
		changes = append(changes, guardian.Commit{
			LogicalPath:       plan.mapped.LogicalPath,
			DisplayPath:       plan.mapped.DisplayPath,
			StorageID:         plan.mapped.StorageID,
			BatchRevisionID:   batchRevisionID,
			PrincipalID:       principal.PrincipalID,
			Reason:            reason,
			CorrelationID:     correlationID,
			Content:           plan.write.GetContent(),
			ExpectedVersionID: plan.write.GetExpectedVersionId(),
			Tombstone:         false,
			CommittedAt:       committedAt,
		})
	}
	versions, err := r.guardianVersions.CommitBatch(changes)
	if err != nil {
		return nil, guardianVersionCommitStatus(err)
	}
	for i, plan := range plans {
		event := buildGuardianChangeEvent(versions[i], plan.mapped.LogicalPath, plan.changeType, correlationID, plan.write.GetContent())
		r.publishGuardianLogicalChange(event)
		r.publishLegacyGuardianChange(event)
	}

	var upsertBytes int
	for _, write := range req.GetWrites() {
		upsertBytes += len(write.GetContent())
	}
	routerGuardianUpsertBatchesTotal.Inc()
	routerGuardianUpsertFilesTotal.Add(float64(len(versions)))
	routerGuardianUpsertBytesTotal.Add(float64(upsertBytes))
	for _, write := range req.GetWrites() {
		partitionLabel, intentLabel, kindLabel := guardianFlowMetricLabels(write.GetLogicalPath())
		routerGuardianFlowWritesTotal.WithLabelValues(partitionLabel, intentLabel, kindLabel).Inc()
		routerGuardianFlowWriteBytesTotal.WithLabelValues(partitionLabel, intentLabel, kindLabel).Add(float64(len(write.GetContent())))
	}

	return &pb.UpsertGuardianPathsResponse{
		Success:         true,
		BatchRevisionId: batchRevisionID,
		Versions:        versions,
		Message:         fmt.Sprintf("upserted %d guardian path(s)", len(versions)),
	}, nil
}

func (r *Router) DeleteGuardianPaths(ctx context.Context, req *pb.DeleteGuardianPathsRequest) (*pb.DeleteGuardianPathsResponse, error) {
	principal, ok := r.authenticateGuardianMutation(req.GetGuardianToken(), req.GetContext())
	if !ok {
		return nil, status.Error(codes.PermissionDenied, "invalid guardian token")
	}
	if len(req.GetDeletes()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "at least one delete is required")
	}

	type pendingDelete struct {
		deleteReq *pb.GuardianPathDelete
		mapped    guardianPhysicalPath
	}
	pending := make([]pendingDelete, 0, len(req.GetDeletes()))
	displayPaths := make([]string, 0, len(req.GetDeletes()))
	for _, deleteReq := range req.GetDeletes() {
		mapped, err := mapGuardianLogicalPath(deleteReq.GetLogicalPath())
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid logical path %q: %v", deleteReq.GetLogicalPath(), err)
		}
		if err := authorizeGuardianMutation(principal, mapped.LogicalPath, true); err != nil {
			return nil, status.Error(codes.PermissionDenied, err.Error())
		}
		pending = append(pending, pendingDelete{deleteReq: deleteReq, mapped: mapped})
		displayPaths = append(displayPaths, mapped.DisplayPath)
	}

	unlockMutations := r.lockGuardianMutations(displayPaths...)
	defer unlockMutations()
	if err := r.requireGuardianCoordinator(); err != nil {
		return nil, err
	}

	now := time.Now()
	batchRevisionID := guardianBatchRevisionID(now)
	committedAt := now.Unix()
	correlationID := ""
	reason := ""
	if req.GetContext() != nil {
		correlationID = req.GetContext().GetCorrelationId()
		reason = req.GetContext().GetReason()
	}

	nodes := r.collectHealthyGuardianNodes()
	if len(nodes) == 0 {
		return nil, status.Error(codes.Unavailable, "no healthy nodes available")
	}
	defaultNodeClient, closeConn, err := r.guardianNodeClient(nodes[0])
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "guardian node client: %v", err)
	}
	defer closeConn()

	plans := make([]guardianDeletePlan, 0, len(pending))
	for _, item := range pending {
		deleteReq := item.deleteReq
		mapped := item.mapped

		current, exists, currentErr := r.guardianVersions.CurrentVersionWithError(mapped.LogicalPath)
		if currentErr != nil {
			return nil, status.Errorf(codes.Unavailable, "guardian version store unavailable: %v", currentErr)
		}
		exists = exists && current != nil
		if expected := strings.TrimSpace(deleteReq.GetExpectedVersionId()); expected != "" {
			switch expected {
			case "absent":
				if exists && !current.Tombstone {
					return nil, status.Errorf(codes.AlreadyExists, "logical path %q already exists", mapped.LogicalPath)
				}
			default:
				if !exists || current.VersionID != expected {
					return nil, status.Errorf(codes.FailedPrecondition, "logical path %q current version mismatch", mapped.LogicalPath)
				}
			}
		}

		plan := guardianDeletePlan{
			deleteReq:  deleteReq,
			mapped:     mapped,
			existing:   current,
			changeType: pb.ChangeType_DELETED,
		}

		switch {
		case mapped.RelativePath == "" && mapped.DisplayPath == "guardian-system":
			return nil, status.Error(codes.InvalidArgument, "guardian-system root cannot be deleted")
		case mapped.RelativePath == "":
			plan.deleteRepo = true
			plan.needsDelete = true
		default:
			plan.physicalPath = guardianDisplayPathJoin(mapped.DisplayPath, mapped.RelativePath)
			attrClient := defaultNodeClient
			attrClose := func() {}
			if target, ok := r.guardianKVSMutationTarget(mapped.DisplayPath); ok {
				attrClient, attrClose, err = r.guardianNodeClient(target)
				if err != nil {
					return nil, status.Errorf(codes.Unavailable, "guardian node client: %v", err)
				}
			}
			attrCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			attr, attrErr := attrClient.GetAttr(attrCtx, &pb.GetAttrRequest{Path: plan.physicalPath})
			cancel()
			if attrErr == nil && attr != nil && attr.Found {
				plan.needsDelete = true
				plan.isDir = attr.Mode&uint32(syscall.S_IFDIR) != 0
				if !plan.isDir && guardian.IsAssetPath(mapped.LogicalPath) && (plan.existing == nil || len(plan.existing.Content) == 0) {
					plan.content, _ = readGuardianFileContent(ctx, attrClient, plan.physicalPath)
				}
			}
			attrClose()
		}

		if plan.existing != nil && len(plan.existing.Content) > 0 {
			plan.content = append([]byte(nil), plan.existing.Content...)
		}
		plans = append(plans, plan)
	}

	for _, plan := range plans {
		if !plan.needsDelete {
			continue
		}
		switch {
		case plan.deleteRepo:
			r.evictGuardianRegisteredRepo(plan.mapped.StorageID)
			if _, err := r.deleteRepositoryInternal(ctx, plan.mapped.StorageID); err != nil {
				return nil, status.Errorf(codes.Internal, "delete guardian repository %q: %v", plan.mapped.LogicalPath, err)
			}
		case plan.isDir:
			if _, err := r.deleteGuardianDirFromAllNodes(plan.mapped.StorageID, plan.mapped.RelativePath); err != nil {
				return nil, status.Errorf(codes.Internal, "delete guardian directory %q: %v", plan.mapped.LogicalPath, err)
			}
		default:
			if _, err := r.deleteGuardianFileFromAllNodes(plan.mapped.StorageID, plan.mapped.RelativePath); err != nil {
				return nil, status.Errorf(codes.Internal, "delete guardian file %q: %v", plan.mapped.LogicalPath, err)
			}
		}
	}

	changes := make([]guardian.Commit, 0, len(plans))
	for _, plan := range plans {
		changes = append(changes, guardian.Commit{
			LogicalPath:       plan.mapped.LogicalPath,
			DisplayPath:       plan.mapped.DisplayPath,
			StorageID:         plan.mapped.StorageID,
			BatchRevisionID:   batchRevisionID,
			PrincipalID:       principal.PrincipalID,
			Reason:            reason,
			CorrelationID:     correlationID,
			Content:           plan.content,
			ExpectedVersionID: plan.deleteReq.GetExpectedVersionId(),
			Tombstone:         true,
			CommittedAt:       committedAt,
		})
	}
	tombstones, err := r.guardianVersions.CommitBatch(changes)
	if err != nil {
		return nil, guardianVersionCommitStatus(err)
	}
	for i, plan := range plans {
		event := buildGuardianChangeEvent(tombstones[i], plan.mapped.LogicalPath, plan.changeType, correlationID, nil)
		r.publishGuardianLogicalChange(event)
		r.publishLegacyGuardianChange(event)
	}

	routerGuardianDeleteBatchesTotal.Inc()
	routerGuardianDeleteFilesTotal.Add(float64(len(tombstones)))
	for _, plan := range plans {
		partitionLabel, intentLabel, kindLabel := guardianFlowMetricLabels(plan.deleteReq.GetLogicalPath())
		routerGuardianFlowDeletesTotal.WithLabelValues(partitionLabel, intentLabel, kindLabel).Inc()
		routerGuardianFlowDeleteBytesTotal.WithLabelValues(partitionLabel, intentLabel, kindLabel).Add(float64(len(plan.content)))
	}

	return &pb.DeleteGuardianPathsResponse{
		Success:         true,
		BatchRevisionId: batchRevisionID,
		Tombstones:      tombstones,
		Message:         fmt.Sprintf("deleted %d guardian path(s)", len(tombstones)),
	}, nil
}

func guardianFlowMetricLabels(logicalPath string) (partition, intent, pathKind string) {
	cleaned, err := normalizeGuardianLogicalPath(logicalPath)
	if err != nil {
		return "unknown", "none", "invalid"
	}
	trimmed := strings.TrimPrefix(cleaned, "/")
	parts := strings.Split(trimmed, "/")
	if len(parts) == 0 {
		return "unknown", "none", "invalid"
	}
	if parts[0] == "partitions" {
		if len(parts) < 2 {
			return "unknown", "none", "invalid"
		}
		partition = sanitizeGuardianMetricLabel(parts[1], "unknown")
		intent = "none"
		pathKind = "other"
		if len(parts) >= 3 {
			switch parts[2] {
			case "intents":
				pathKind = "intent_manifest"
				if len(parts) >= 4 {
					intent = sanitizeGuardianMetricLabel(strings.TrimSuffix(path.Base(parts[3]), path.Ext(parts[3])), "none")
				}
			case "catalog":
				pathKind = "catalog"
			case "partition.yaml", "partition.yml", "partition.json":
				pathKind = "partition_manifest"
			default:
				pathKind = "other"
			}
		}
		return partition, intent, pathKind
	}
	if parts[0] == ".queues" {
		return "system", "none", "queue"
	}
	if parts[0] == ".archive" {
		return "system", "none", "archive"
	}
	if parts[0] == ".registry" {
		return "system", "none", "registry"
	}
	if parts[0] == "doctor" {
		return "doctor", "none", "doctor"
	}
	return "unknown", "none", "other"
}

func sanitizeGuardianMetricLabel(raw, fallback string) string {
	value := strings.TrimSpace(strings.ToLower(raw))
	if value == "" {
		return fallback
	}
	var b strings.Builder
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(r)
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '_' || r == '-':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
		if b.Len() >= 63 {
			break
		}
	}
	out := strings.Trim(b.String(), "_-")
	if out == "" {
		return fallback
	}
	return out
}

func (r *Router) ListGuardianVersions(ctx context.Context, req *pb.ListGuardianVersionsRequest) (*pb.ListGuardianVersionsResponse, error) {
	if _, ok := r.authenticateGuardianToken(req.GetGuardianToken()); !ok {
		return nil, status.Error(codes.PermissionDenied, "invalid guardian token")
	}
	logicalPath, err := normalizeGuardianLogicalPath(req.GetLogicalPath())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid logical path %q: %v", req.GetLogicalPath(), err)
	}

	versions, nextToken, err := r.guardianVersions.List(logicalPath, req.GetPageSize(), req.GetPageToken())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return &pb.ListGuardianVersionsResponse{
		Versions:      versions,
		NextPageToken: nextToken,
	}, nil
}

func (r *Router) ListGuardianPaths(ctx context.Context, req *pb.ListGuardianPathsRequest) (*pb.ListGuardianPathsResponse, error) {
	if _, ok := r.authenticateGuardianToken(req.GetGuardianToken()); !ok {
		return nil, status.Error(codes.PermissionDenied, "invalid guardian token")
	}
	prefix, err := normalizeGuardianLogicalPath(req.GetLogicalPrefix())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid logical prefix %q: %v", req.GetLogicalPrefix(), err)
	}
	limit := req.GetLimit()
	if limit <= 0 {
		limit = 1000
	}
	versions := r.guardianVersions.ListCurrentUnderPrefix(prefix, limit)
	return &pb.ListGuardianPathsResponse{Versions: versions}, nil
}

func (r *Router) GetGuardianVersion(ctx context.Context, req *pb.GetGuardianVersionRequest) (*pb.GetGuardianVersionResponse, error) {
	if _, ok := r.authenticateGuardianToken(req.GetGuardianToken()); !ok {
		return nil, status.Error(codes.PermissionDenied, "invalid guardian token")
	}
	logicalPath, err := normalizeGuardianLogicalPath(req.GetLogicalPath())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid logical path %q: %v", req.GetLogicalPath(), err)
	}
	if strings.TrimSpace(req.GetVersionId()) == "" {
		return nil, status.Error(codes.InvalidArgument, "version_id is required")
	}

	version, content, contentAvailable, ok, versionErr := r.guardianVersions.Get(logicalPath, req.GetVersionId())
	if versionErr != nil {
		return nil, status.Errorf(codes.Unavailable, "guardian version store unavailable: %v", versionErr)
	}
	if !ok {
		return nil, status.Errorf(codes.NotFound, "version %q not found for %q", req.GetVersionId(), logicalPath)
	}
	return &pb.GetGuardianVersionResponse{
		Version:          version,
		Content:          content,
		ContentAvailable: contentAvailable,
	}, nil
}

// pipelineTaskReplayWindow bounds the reconnect snapshot to recently queued
// tasks. Claims/results are never replayed; completed work is skipped anyway.
const pipelineTaskReplayWindow = 24 * time.Hour

func isReplayablePipelineTask(logicalPath string) bool {
	if !strings.Contains(logicalPath, "/tasks/") {
		return false
	}
	return !strings.Contains(logicalPath, "/.claims/") && !strings.Contains(logicalPath, "/.results/")
}

func (r *Router) SubscribeGuardianChanges(req *pb.SubscribeGuardianChangesRequest, stream grpc.ServerStreamingServer[pb.GuardianChangeEvent]) error {
	if _, ok := r.authenticateGuardianToken(req.GetGuardianToken()); !ok {
		return status.Error(codes.PermissionDenied, "invalid guardian token")
	}
	prefixes, err := normalizeGuardianLogicalPrefixes(req.GetLogicalPrefixes())
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}

	sub := &guardianLogicalChangeSubscriber{
		id:                 r.guardianLogicalChangeSeq.Add(1),
		logicalPrefixes:    prefixes,
		includeInlineBytes: req.GetIncludeInlineContent(),
		events:             make(chan *pb.GuardianChangeEvent, guardianChangeBufferSize),
	}

	r.guardianLogicalChangeSubsMu.Lock()
	r.guardianLogicalChangeSubs[sub.id] = sub
	r.guardianLogicalChangeSubsMu.Unlock()
	defer func() {
		r.guardianLogicalChangeSubsMu.Lock()
		delete(r.guardianLogicalChangeSubs, sub.id)
		r.guardianLogicalChangeSubsMu.Unlock()
	}()

	// Catch-up snapshot: a worker that reconnects after a router restart or
	// backoff would otherwise miss tasks created while it was disconnected.
	// Replay only recent unclaimed tasks under the queue prefix; older results
	// and claims are dead weight. Config and worker snapshots are small.
	if req.GetIncludeInlineContent() && len(prefixes) > 0 {
		for _, prefix := range prefixes {
			queueReplay := strings.HasPrefix(prefix, "/.queues/pipeline")
			versions := r.guardianVersions.ListCurrentUnderPrefix(prefix, 1000)
			for _, version := range versions {
				if version == nil || version.GetTombstone() {
					continue
				}
				logicalPath := version.GetLogicalPath()
				if queueReplay {
					if !isReplayablePipelineTask(logicalPath) {
						continue
					}
					if committed := version.GetCommittedAt(); committed > 0 {
						if time.Since(time.Unix(committed, 0)) > pipelineTaskReplayWindow {
							continue
						}
					}
					claimPath := strings.Replace(logicalPath, "/tasks/", "/.claims/", 1)
					if claim, exists := r.guardianVersions.CurrentVersion(claimPath); exists && claim != nil && !claim.Tombstone {
						continue
					}
				}
				if strings.HasPrefix(prefix, "/.pipelines") && strings.Contains(logicalPath, "/.runs/") {
					continue
				}
				content, _, readErr := r.readPipelinePath(logicalPath)
				if readErr != nil {
					continue
				}
				event := buildGuardianChangeEvent(version, logicalPath, pb.ChangeType_ADDED, "", content)
				if err := stream.Send(event); err != nil {
					return err
				}
			}
		}
	}

	for {
		select {
		case <-stream.Context().Done():
			return nil
		case event := <-sub.events:
			if err := stream.Send(event); err != nil {
				return err
			}
		}
	}
}

const (
	guardianWriteMaxAttempts = 3
	// guardianWriteRetryBackoff is the delay before each retry attempt. It is
	// deliberately short: Guardian already retries with a longer budget, while
	// this loop is meant to catch a same-request peer failover (KVS) or a
	// transient dial error.
	guardianWriteRetryBackoff = 250 * time.Millisecond
)

// guardianNodeFailure records which node rejected a Guardian mutation so the
// retry loop can quarantine it and pick a different target.
type guardianNodeFailure struct {
	nodeID string
	err    error
}

type guardianWriteError struct {
	failures []guardianNodeFailure
}

func (e *guardianWriteError) Error() string {
	if len(e.failures) == 0 {
		return "guardian write failed"
	}
	return e.failures[0].err.Error()
}

func (e *guardianWriteError) Unwrap() []error {
	out := make([]error, 0, len(e.failures))
	for _, failure := range e.failures {
		out = append(out, failure.err)
	}
	return out
}

// isGuardianTransportError reports whether err is a node-level transport
// failure (dial/refused/stream reset) rather than a data or validation error.
func isGuardianTransportError(err error) bool {
	if err == nil {
		return false
	}
	switch grpcCode(err) {
	case codes.Unavailable, codes.DeadlineExceeded:
		return true
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "connection refused") ||
		strings.Contains(message, "transport is closing") ||
		strings.Contains(message, "error reading server preface") ||
		strings.Contains(message, "unexpected eof") ||
		strings.Contains(message, "connection reset by peer")
}

func isRetryableGuardianWriteError(err error) bool {
	return isRetryableKVSError(err) || isGuardianTransportError(err)
}

// guardianUpsertStatus keeps infra failures retryable for clients. Previously
// any node dial error was wrapped as Internal, which Guardian does not retry.
func guardianUpsertStatus(err error) error {
	if err == nil {
		return nil
	}
	if isGuardianTransportError(err) || isRetryableKVSError(err) {
		return status.Errorf(codes.Unavailable, "upsert guardian paths: %v", err)
	}
	return status.Errorf(codes.Internal, "upsert guardian paths: %v", err)
}

func (r *Router) applyGuardianUpsertGroups(ctx context.Context, groups map[string]*guardianUpsertGroup, principal *guardianPrincipal) error {
	if len(groups) == 0 {
		return nil
	}
	if len(r.collectGuardianNodes()) == 0 {
		return status.Error(codes.Unavailable, "no healthy monofs nodes available")
	}

	for _, group := range groups {
		if err := r.applyGuardianUpsertGroup(ctx, group, principal); err != nil {
			return err
		}
	}
	return nil
}

func (r *Router) applyGuardianUpsertGroup(ctx context.Context, group *guardianUpsertGroup, principal *guardianPrincipal) error {
	isKVS := guardianRepoStorageBackend(group.displayPath) == "kvs"
	baseTargets := r.guardianMutationTargets(r.collectGuardianNodes(), group.displayPath)

	var lastErr error
	for attempt := 0; attempt < guardianWriteMaxAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(guardianWriteRetryBackoff * time.Duration(attempt)):
			}
		}

		targets := baseTargets
		if isKVS && attempt > 0 {
			// Any healthy KVS node forwards to the current leader. After a
			// failure, re-read topology and roles so the retry targets a peer
			// instead of the dead address that was cached a moment ago.
			r.refreshGuardianKVSStatuses(ctx)
			targets = r.guardianMutationTargets(r.collectGuardianNodes(), group.displayPath)
		}
		if len(targets) == 0 {
			lastErr = status.Errorf(codes.Unavailable, "no healthy guardian node available for %s", group.displayPath)
			continue
		}

		failures, err := r.applyGuardianUpsertGroupOnce(ctx, targets, group, principal)
		if err == nil {
			for _, target := range targets {
				r.clearGuardianNodeFailure(target.id)
			}
			return nil
		}
		lastErr = err
		for _, failure := range failures {
			if isGuardianTransportError(failure.err) {
				r.markGuardianNodeUnhealthy(failure.nodeID, failure.err.Error())
			}
		}
		if !isRetryableGuardianWriteError(err) {
			return err
		}
	}
	return lastErr
}

func (r *Router) applyGuardianUpsertGroupOnce(ctx context.Context, targets []guardianNodeTarget, group *guardianUpsertGroup, principal *guardianPrincipal) ([]guardianNodeFailure, error) {
	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		failures []guardianNodeFailure
		repoURL  string
	)
	if principal != nil && strings.TrimSpace(principal.BaseURL) != "" {
		repoURL = strings.TrimRight(strings.TrimSpace(principal.BaseURL), "/")
	}
	batchFiles := appendGuardianDirHints(group.files)
	// Node writes are idempotent and content-addressed. Finish them even if the
	// caller's stream is canceled (a guardian retry must not redo partial work).
	writeCtx, writeCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer writeCancel()
	targetNodes := targets
	if len(targetNodes) == 0 {
		if guardianRepoStorageBackend(group.displayPath) == "kvs" {
			return nil, fmt.Errorf("no healthy kvs node available for %s", group.displayPath)
		}
		return nil, fmt.Errorf("no healthy guardian node available for %s", group.displayPath)
	}

	for _, node := range targetNodes {
		node := node
		wg.Add(1)
		go func() {
			defer wg.Done()

			nodeClient, closeConn, err := r.guardianNodeClient(node)
			if err != nil {
				errMu.Lock()
				failures = append(failures, guardianNodeFailure{nodeID: node.id, err: fmt.Errorf("node %s connect: %w", node.id, err)})
				errMu.Unlock()
				return
			}
			defer closeConn()

			regSource := repoURL
			if regSource == "" {
				regSource = "guardian-path-api"
			}
			regKey := node.id + "|" + node.address + "|" + group.storageID + "|" + group.displayPath + "|" + regSource
			if _, alreadyRegistered := r.guardianRegisteredNodeRepos.Load(regKey); !alreadyRegistered {
				regErr := func() error {
					_, err := retryGuardianRPC(writeCtx, 3, func(callCtx context.Context) error {
						regCtx, regCancel := context.WithTimeout(callCtx, 10*time.Second)
						defer regCancel()
						regResp, regErr := nodeClient.RegisterRepository(regCtx, applyGuardianRepoStorageBackend(&pb.RegisterRepositoryRequest{
							StorageId:     group.storageID,
							DisplayPath:   group.displayPath,
							Source:        regSource,
							IngestionType: pb.IngestionType_INGESTION_GUARDIAN,
							FetchType:     pb.SourceType_SOURCE_TYPE_BLOB,
							GuardianUrl:   repoURL,
						}))
						if regErr != nil {
							return regErr
						}
						if regResp == nil || !regResp.GetSuccess() {
							return fmt.Errorf("registration rejected: %s", regResp.GetMessage())
						}
						return nil
					})
					return err
				}()
				if regErr != nil {
					r.logger.Warn("RegisterRepository failed for guardian upsert", "node", node.id, "display_path", group.displayPath, "error", regErr)
				} else {
					r.guardianRegisteredNodeRepos.Store(regKey, true)
				}
			}

			batchSource := repoURL
			if batchSource == "" {
				batchSource = "guardian-path-api"
			}
			ingestErr := func() error {
				_, err := retryGuardianRPC(writeCtx, 3, func(callCtx context.Context) error {
					batchCtx, batchCancel := context.WithTimeout(callCtx, r.config.GuardianIngestTimeout)
					defer batchCancel()
					resp, err := nodeClient.IngestFileBatch(batchCtx, &pb.IngestFileBatchRequest{
						Files:       batchFiles,
						StorageId:   group.storageID,
						DisplayPath: group.displayPath,
						Source:      batchSource,
					})
					if err != nil {
						return err
					}
					if resp == nil || !resp.GetSuccess() {
						message := ""
						if resp != nil {
							message = resp.GetErrorMessage()
						}
						return fmt.Errorf("ingest rejected: %s", message)
					}
					return nil
				})
				return err
			}()
			if ingestErr != nil {
				r.guardianRegisteredNodeRepos.Delete(regKey)
				errMu.Lock()
				failures = append(failures, guardianNodeFailure{nodeID: node.id, err: fmt.Errorf("node %s ingest %s: %w", node.id, group.displayPath, ingestErr)})
				errMu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(failures) > 0 {
		return failures, &guardianWriteError{failures: failures}
	}

	r.mu.Lock()
	repoURLValue := repoURL
	if repoURLValue == "" {
		repoURLValue = group.displayPath
	}
	r.ingestedRepos[group.storageID] = &ingestedRepo{
		repoID:      group.displayPath,
		repoURL:     repoURLValue,
		guardianURL: repoURL,
		filesCount:  int64(len(group.files)),
		ingestedAt:  time.Now(),
	}
	r.mu.Unlock()
	r.bumpNativeNamespaceGeneration("guardian upsert")
	r.invalidateGuardianPartitions()

	return nil, nil
}

// guardianVersionCommitStatus maps version-store conflicts to gRPC statuses
// that Guardian understands as CAS conflicts.
func guardianVersionCommitStatus(err error) error {
	switch {
	case errors.Is(err, guardian.ErrExists):
		guardianVersionStoreCASConflictsTotal.Inc()
		return status.Errorf(codes.AlreadyExists, "guardian version: %v", err)
	case errors.Is(err, guardian.ErrConflict):
		guardianVersionStoreCASConflictsTotal.Inc()
		return status.Errorf(codes.FailedPrecondition, "guardian version: %v", err)
	default:
		return status.Errorf(codes.Internal, "record guardian version: %v", err)
	}
}

func grpcCode(err error) codes.Code {
	type grpcStatus interface {
		GRPCStatus() *status.Status
	}
	var gs grpcStatus
	if errors.As(err, &gs) {
		return gs.GRPCStatus().Code()
	}
	return status.Code(err)
}

func isRetryableKVSError(err error) bool {
	switch grpcCode(err) {
	case codes.Aborted, codes.Unavailable:
		return true
	case codes.Internal:
		// Mixed-version clusters may still wrap raft.ErrNotLeader in Internal.
		return strings.Contains(err.Error(), "not the leader") ||
			strings.Contains(err.Error(), "leader unknown")
	}
	return false
}

func (r *Router) evictGuardianRegisteredRepo(storageID string) {
	if storageID == "" {
		return
	}
	needle := "|" + storageID + "|"
	r.guardianRegisteredNodeRepos.Range(func(key, _ any) bool {
		if k, ok := key.(string); ok && strings.Contains(k, needle) {
			r.guardianRegisteredNodeRepos.Delete(key)
		}
		return true
	})
}

func appendGuardianDirHints(files []*pb.FileMetadata) []*pb.FileMetadata {
	out := make([]*pb.FileMetadata, 0, len(files)*2)
	for _, file := range files {
		if file == nil {
			continue
		}
		out = append(out, file)
		hint := proto.Clone(file).(*pb.FileMetadata)
		hint.InlineContent = nil
		hint.BlobHash = ""
		if len(file.GetBackendMetadata()) > 0 {
			hint.BackendMetadata = make(map[string]string, len(file.GetBackendMetadata())+1)
			for key, value := range file.GetBackendMetadata() {
				hint.BackendMetadata[key] = value
			}
		} else {
			hint.BackendMetadata = make(map[string]string, 1)
		}
		hint.BackendMetadata["dir_hint"] = "true"
		if _, ok := hint.BackendMetadata["file_type"]; !ok && file.GetMode()&uint32(syscall.S_IFDIR) != 0 {
			hint.BackendMetadata["file_type"] = "1"
		}
		out = append(out, hint)
	}
	return out
}

func readGuardianFileContent(ctx context.Context, client pb.MonoFSClient, fullPath string) ([]byte, error) {
	readCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	stream, err := client.Read(readCtx, &pb.ReadRequest{
		Path:   fullPath,
		Offset: 0,
		Size:   0,
	})
	if err != nil {
		return nil, err
	}

	var buf bytes.Buffer
	for {
		chunk, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		buf.Write(chunk.GetData())
	}
	return buf.Bytes(), nil
}

func buildGuardianChangeEvent(version *pb.GuardianFileVersion, logicalPath string, changeType pb.ChangeType, correlationID string, content []byte) *pb.GuardianChangeEvent {
	event := &pb.GuardianChangeEvent{
		LogicalPath:     logicalPath,
		DisplayPath:     version.GetDisplayPath(),
		StorageId:       version.GetStorageId(),
		Type:            changeType,
		VersionId:       version.GetVersionId(),
		BatchRevisionId: version.GetBatchRevisionId(),
		ContentSha256:   version.GetContentSha256(),
		PrincipalId:     version.GetPrincipalId(),
		CorrelationId:   correlationID,
		CommittedAt:     version.GetCommittedAt(),
	}
	if len(content) > 0 && len(content) < 64*1024 {
		event.InlineContent = append([]byte(nil), content...)
	}
	return event
}

func (r *Router) publishGuardianLogicalChange(event *pb.GuardianChangeEvent) {
	if event == nil {
		return
	}

	r.guardianLogicalChangeSubsMu.RLock()
	defer r.guardianLogicalChangeSubsMu.RUnlock()

	for _, sub := range r.guardianLogicalChangeSubs {
		if !matchesGuardianLogicalPrefixes(event.GetLogicalPath(), sub.logicalPrefixes) {
			continue
		}
		cloned := cloneGuardianLogicalChangeEvent(event)
		if !sub.includeInlineBytes {
			cloned.InlineContent = nil
		}
		select {
		case sub.events <- cloned:
		default:
			r.logger.Warn("dropping guardian logical change event for slow subscriber",
				"subscriber_id", sub.id,
				"logical_path", event.GetLogicalPath())
		}
	}
}

func (r *Router) publishLegacyGuardianChange(event *pb.GuardianChangeEvent) {
	if event == nil {
		return
	}
	mapped, err := mapGuardianLogicalPath(event.GetLogicalPath())
	if err != nil {
		r.logger.Warn("failed to map logical path for legacy event", "logical_path", event.GetLogicalPath(), "error", err)
		return
	}
	r.publishGuardianChange(&pb.ChangeEvent{
		StorageId:     event.GetStorageId(),
		FilePath:      mapped.RelativePath,
		Type:          event.GetType(),
		NewBlobHash:   event.GetContentSha256(),
		InlineContent: append([]byte(nil), event.GetInlineContent()...),
	})
}

func normalizeGuardianLogicalPrefixes(prefixes []string) ([]string, error) {
	if len(prefixes) == 0 {
		return nil, nil
	}
	normalized := make([]string, 0, len(prefixes))
	for _, prefix := range prefixes {
		cleaned := strings.TrimSpace(prefix)
		if cleaned == "" || cleaned == "/" {
			return nil, nil
		}
		logical, err := normalizeGuardianLogicalPath(cleaned)
		if err != nil {
			return nil, fmt.Errorf("invalid logical prefix %q: %w", prefix, err)
		}
		normalized = append(normalized, logical)
	}
	return normalized, nil
}

func matchesGuardianLogicalPrefixes(logicalPath string, prefixes []string) bool {
	if len(prefixes) == 0 {
		return true
	}
	for _, prefix := range prefixes {
		if prefix == logicalPath ||
			strings.HasPrefix(logicalPath, prefix+"/") ||
			strings.HasPrefix(prefix, logicalPath+"/") {
			return true
		}
	}
	return false
}

func cloneGuardianLogicalChangeEvent(event *pb.GuardianChangeEvent) *pb.GuardianChangeEvent {
	if event == nil {
		return nil
	}
	return proto.Clone(event).(*pb.GuardianChangeEvent)
}

func guardianBatchRevisionID(now time.Time) string {
	return fmt.Sprintf("batch_%d", now.UnixNano())
}

func authorizeGuardianMutation(principal *guardianPrincipal, logicalPath string, deleteOp bool) error {
	if principal == nil {
		return fmt.Errorf("guardian principal is required")
	}
	switch principal.Role {
	case "control-plane", "cli":
		return nil
	case "pipeline":
		// The pipeline orchestrator/worker machinery owns the ephemeral
		// pipeline config and queue namespaces. It has no access to
		// partition data, scans, or the doctor namespace.
		if logicalPath == "/.pipelines" || strings.HasPrefix(logicalPath, "/.pipelines/") ||
			logicalPath == "/.queues" || strings.HasPrefix(logicalPath, "/.queues/") {
			return nil
		}
		return fmt.Errorf("pipeline principal %q may only mutate pipeline machinery paths", principal.PrincipalID)
	case "doctor":
		if logicalPath == "/doctor" || strings.HasPrefix(logicalPath, "/doctor/") {
			return nil
		}
		if logicalPath == "/partitions/doctor-system" || strings.HasPrefix(logicalPath, "/partitions/doctor-system/") {
			return nil
		}
		return fmt.Errorf("doctor principal %q may only mutate Doctor namespace paths", principal.PrincipalID)
	case "pusher":
		if strings.Contains(logicalPath, "/.state/") {
			// State is writable only inside the pusher's own queue/scan
			// namespace, never anywhere the string happens to appear.
			trimmed := strings.TrimPrefix(logicalPath, "/.queues/")
			trimmed = strings.TrimPrefix(trimmed, "/.scans/")
			parts := strings.Split(trimmed, "/")
			pusherName, ok := strings.CutPrefix(principal.PrincipalID, "guardian-pusher-")
			if !ok || pusherName == "" || len(parts) < 2 || parts[0] != pusherName {
				return fmt.Errorf("pusher principal %q may only mutate its own state paths", principal.PrincipalID)
			}
			return nil
		}
		if strings.HasPrefix(logicalPath, "/.registry/probes/") {
			trimmed := strings.TrimPrefix(logicalPath, "/.registry/probes/")
			parts := strings.Split(trimmed, "/")
			pusherName, ok := strings.CutPrefix(principal.PrincipalID, "guardian-pusher-")
			if !ok || pusherName == "" || len(parts) < 2 || parts[0] != pusherName {
				return fmt.Errorf("pusher principal %q may only mutate its own probe snapshots", principal.PrincipalID)
			}
			return nil
		}
		if strings.HasPrefix(logicalPath, "/.scans/") {
			trimmed := strings.TrimPrefix(logicalPath, "/.scans/")
			parts := strings.Split(trimmed, "/")
			if len(parts) < 2 {
				return fmt.Errorf("pusher principal %q cannot mutate scan root %q", principal.PrincipalID, logicalPath)
			}
			pusherName, ok := strings.CutPrefix(principal.PrincipalID, "guardian-pusher-")
			if !ok || pusherName == "" {
				return fmt.Errorf("pusher principal %q has no namespace-qualified identity", principal.PrincipalID)
			}
			if parts[0] != pusherName {
				return fmt.Errorf("pusher principal %q may only mutate its own scan namespace", principal.PrincipalID)
			}
			if deleteOp {
				if parts[1] != ".claims" {
					return fmt.Errorf("pusher principal %q may not delete non-claim scan paths", principal.PrincipalID)
				}
				return nil
			}
			if parts[1] != ".claims" && parts[1] != ".results" {
				return fmt.Errorf("pusher principal %q may only write scan claim or result paths", principal.PrincipalID)
			}
			return nil
		}
		if !strings.HasPrefix(logicalPath, "/.queues/") {
			return fmt.Errorf("pusher principal %q may only mutate queue and state paths", principal.PrincipalID)
		}
		trimmed := strings.TrimPrefix(logicalPath, "/.queues/")
		parts := strings.Split(trimmed, "/")
		if len(parts) < 2 {
			return fmt.Errorf("pusher principal %q cannot mutate queue root %q", principal.PrincipalID, logicalPath)
		}
		pusherName, ok := strings.CutPrefix(principal.PrincipalID, "guardian-pusher-")
		if !ok || pusherName == "" {
			return fmt.Errorf("pusher principal %q has no namespace-qualified identity", principal.PrincipalID)
		}
		if parts[0] != pusherName {
			return fmt.Errorf("pusher principal %q may only mutate its own queue", principal.PrincipalID)
		}
		if deleteOp {
			// Pushers may only delete their own expired claim files, not results or task files.
			if parts[1] != ".claims" {
				return fmt.Errorf("pusher principal %q may not delete non-claim queue paths", principal.PrincipalID)
			}
			return nil
		}
		if parts[1] != ".claims" && parts[1] != ".results" {
			return fmt.Errorf("pusher principal %q may only write claim or result paths", principal.PrincipalID)
		}
		return nil
	default:
		return fmt.Errorf("guardian principal %q has unsupported role %q", principal.PrincipalID, principal.Role)
	}
}
