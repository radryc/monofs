package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"syscall"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/fetcher"
	"github.com/radryc/monofs/internal/metastore"
	"github.com/radryc/monofs/internal/storage/logengine"
	"go.opentelemetry.io/otel/attribute"
	oteltrace "go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// Lookup implements the Lookup RPC.
func (s *Server) Lookup(ctx context.Context, req *pb.LookupRequest) (*pb.LookupResponse, error) {
	start := time.Now()
	defer observeServerOp("lookup", start)
	serverOpsTotal.WithLabelValues("lookup").Inc()
	path := req.ParentPath
	if path == "" && req.Name != "" {
		path = req.Name
	} else if path != "" && req.Name != "" {
		path = path + "/" + req.Name
	}

	s.logger.Debug("lookup",
		"parent_path", req.ParentPath,
		"name", req.Name,
		"resolved_path", path)

	if s.access != nil {
		if err := s.access.AuthorizeRead(ctx, path); err != nil {
			return nil, err
		}
	}

	// Handle root directory
	if path == "" {
		return &pb.LookupResponse{
			Ino:   1,
			Mode:  0755 | uint32(syscall.S_IFDIR),
			Size:  0,
			Mtime: time.Now().Unix(),
			Found: true,
		}, nil
	}

	if isManagedNamespaceDir(path) {
		return &pb.LookupResponse{
			Ino:   hashPath(path),
			Mode:  0755 | uint32(syscall.S_IFDIR),
			Size:  0,
			Mtime: time.Now().Unix(),
			Found: true,
		}, nil
	}

	if cached, ok := s.intermediateDirCache.Load(path); ok && cached.(bool) {
		return &pb.LookupResponse{
			Ino:   hashPath(path),
			Mode:  0755 | uint32(syscall.S_IFDIR),
			Size:  0,
			Mtime: time.Now().Unix(),
			Found: true,
		}, nil
	}

	// Resolve the longest repository prefix first. This avoids an extra
	// namespace-index lookup on every file lookup; only paths without a
	// matching repository need the intermediate-directory check.
	storageID, filePath, ok := s.resolvePathToStorage(path)
	if !ok {
		if s.isIntermediateDir(path) {
			return &pb.LookupResponse{
				Ino:   hashPath(path),
				Mode:  0755 | uint32(syscall.S_IFDIR),
				Size:  0,
				Mtime: time.Now().Unix(),
				Found: true,
			}, nil
		}
		return &pb.LookupResponse{Found: false}, nil
	}

	// If we matched a repo but have no file path, it's the repo directory itself
	if filePath == "" {
		return &pb.LookupResponse{
			Ino:   hashPath(path),
			Mode:  0755 | uint32(syscall.S_IFDIR),
			Size:  0,
			Mtime: time.Now().Unix(),
			Found: true,
		}, nil
	}

	if resolved, handled, err := s.resolveKVSPath(ctx, storageID, filePath); err != nil {
		return nil, err
	} else if handled {
		return kvsLookupResponse(path, resolved), nil
	}
	if resolved, handled, err := s.resolveCfgPath(ctx, storageID, filePath); err != nil {
		return nil, err
	} else if handled {
		return kvsLookupResponse(path, resolved), nil
	}
	key, cached := s.getHashFromPath(storageID, filePath)

	s.logger.Debug("lookup file in repo",
		"path", path,
		"storage_id", storageID,
		"file_path", filePath,
		"hash_key", string(key),
		"cached", cached)

	var found *pb.LookupResponse
	err := s.db.View(func(tx metastore.Tx) error {
		value, err := tx.Get(bucketMetadata, key)
		if err != nil {
			s.logger.Debug("lookup key not found in db",
				"key", string(key),
				"error", err)
			return err
		}

		var stored storedMetadata
		if err := json.Unmarshal(value, &stored); err != nil {
			return err
		}

		mode := stored.Mode
		if stored.IsDir {
			mode = mode | uint32(syscall.S_IFDIR)
		} else {
			mode = mode | uint32(syscall.S_IFREG)
		}

		found = &pb.LookupResponse{
			Ino:   hashPath(path),
			Mode:  mode,
			Size:  stored.Size,
			Mtime: stored.Mtime,
			Found: true,
		}
		s.logger.Debug("lookup found",
			"path", path,
			"key", string(key),
			"mode", fmt.Sprintf("0%o", mode),
			"size", stored.Size)
		return nil
	})

	if err == nil && found != nil {
		return found, nil
	}

	if canonicalDir := s.lookupCanonicalDirectory(storageID, filePath); canonicalDir != nil {
		return canonicalDir, nil
	}

	if summaryFile := s.lookupDirectorySummaryFile(storageID, filePath); summaryFile != nil {
		return summaryFile, nil
	}

	// NEW: Check if it's a virtual directory in the directory index
	// This handles directories that don't have explicit metadata entries
	if virtualDir := s.checkVirtualDirectory(storageID, filePath); virtualDir != nil {
		return virtualDir, nil
	}

	// NEW: Check if it's a virtual file in the directory index
	// This handles files that may not have explicit metadata entries but are
	// listed in their parent's directory index (e.g., after overlay cleanup)
	if virtualFile := s.checkVirtualFile(storageID, filePath); virtualFile != nil {
		return virtualFile, nil
	}

	// Check failover cache (for files from failed nodes)
	if failoverMeta, ok := s.checkFailoverCache(storageID, filePath); ok {
		s.logger.Debug("serving from failover cache",
			"path", path,
			"storage_id", storageID,
			"file_path", filePath)

		mode := failoverMeta.Mode
		if failoverMeta.IsDir {
			mode = mode | uint32(syscall.S_IFDIR)
		} else {
			mode = mode | uint32(syscall.S_IFREG)
		}

		return &pb.LookupResponse{
			Ino:   hashPath(path),
			Mode:  mode,
			Size:  failoverMeta.Size,
			Mtime: failoverMeta.Mtime,
			Found: true,
		}, nil
	}

	// NEW: Forward to correct node if not handling locally (and not already forwarded)
	if s.enableForwarding && !isAlreadyForwarded(ctx) {
		targetNode := s.getTargetNode(storageID, filePath)

		// Try primary node first if healthy
		if targetNode != nil && targetNode.ID != s.nodeID && s.isNodeHealthy(targetNode.ID) {
			s.logger.Debug("lookup forwarding to primary node",
				"path", path,
				"storage_id", storageID,
				"file_path", filePath,
				"target_node", targetNode.ID)
			return s.forwardLookup(ctx, req, targetNode)
		}

		// Primary is unhealthy, try backup nodes
		if targetNode != nil && !s.isNodeHealthy(targetNode.ID) {
			backupNodes := s.getBackupNodes(storageID, filePath)
			for _, backup := range backupNodes {
				if backup.ID == s.nodeID {
					// This node is a backup, handle locally
					break
				}
				s.logger.Debug("lookup forwarding to backup node",
					"path", path,
					"primary", targetNode.ID,
					"backup", backup.ID)
				resp, err := s.forwardLookup(ctx, req, backup)
				if err == nil && resp.Found {
					return resp, nil
				}
				// Try next backup
			}
		}
	}
	// Not found
	s.logger.Debug("lookup not found", "path", path)
	return &pb.LookupResponse{Found: false}, nil
}

// GetAttr implements the GetAttr RPC.
func (s *Server) GetAttr(ctx context.Context, req *pb.GetAttrRequest) (*pb.GetAttrResponse, error) {
	start := time.Now()
	defer observeServerOp("getattr", start)
	serverOpsTotal.WithLabelValues("getattr").Inc()
	path := req.Path
	s.logger.Debug("getattr request", "path", path)

	if s.access != nil {
		if err := s.access.AuthorizeRead(ctx, path); err != nil {
			return nil, err
		}
	}

	// Handle root directory
	if path == "" {
		return &pb.GetAttrResponse{
			Ino:   1,
			Mode:  0755 | uint32(syscall.S_IFDIR),
			Size:  0,
			Mtime: time.Now().Unix(),
			Atime: time.Now().Unix(),
			Ctime: time.Now().Unix(),
			Nlink: 2,
			Uid:   uint32(1000),
			Gid:   uint32(1000),
			Found: true,
		}, nil
	}

	if isManagedNamespaceDir(path) {
		return &pb.GetAttrResponse{
			Ino:   hashPath(path),
			Mode:  0755 | uint32(syscall.S_IFDIR),
			Size:  0,
			Mtime: time.Now().Unix(),
			Atime: time.Now().Unix(),
			Ctime: time.Now().Unix(),
			Nlink: 2,
			Uid:   uint32(1000),
			Gid:   uint32(1000),
			Found: true,
		}, nil
	}

	if cached, ok := s.intermediateDirCache.Load(path); ok && cached.(bool) {
		return &pb.GetAttrResponse{
			Ino:   hashPath(path),
			Mode:  0755 | uint32(syscall.S_IFDIR),
			Size:  0,
			Mtime: time.Now().Unix(),
			Atime: time.Now().Unix(),
			Ctime: time.Now().Unix(),
			Nlink: 2,
			Uid:   uint32(1000),
			Gid:   uint32(1000),
			Found: true,
		}, nil
	}

	// Resolve the longest repository prefix first. This avoids an extra
	// namespace-index lookup on every file lookup; only paths without a
	// matching repository need the intermediate-directory check.
	storageID, filePath, ok := s.resolvePathToStorage(path)

	s.logger.Debug("getattr path resolution",
		"path", path,
		"storage_id", storageID,
		"file_path", filePath,
		"resolved", ok)

	// If no repo matched, it may still be an intermediate directory.
	if !ok {
		if s.isIntermediateDir(path) {
			return &pb.GetAttrResponse{
				Ino:   hashPath(path),
				Mode:  0755 | uint32(syscall.S_IFDIR),
				Size:  0,
				Mtime: time.Now().Unix(),
				Atime: time.Now().Unix(),
				Ctime: time.Now().Unix(),
				Nlink: 2,
				Uid:   uint32(1000),
				Gid:   uint32(1000),
				Found: true,
			}, nil
		}
		s.logger.Debug("getattr no repo matched", "path", path)
		return &pb.GetAttrResponse{Found: false}, nil
	}

	// If we matched a repo but have no file path, it's the repo directory itself
	if filePath == "" {
		s.logger.Debug("getattr returning repo dir", "path", path, "storage_id", storageID)
		return &pb.GetAttrResponse{
			Ino:   hashPath(path),
			Mode:  0755 | uint32(syscall.S_IFDIR),
			Size:  0,
			Mtime: time.Now().Unix(),
			Atime: time.Now().Unix(),
			Ctime: time.Now().Unix(),
			Nlink: 2,
			Uid:   uint32(1000),
			Gid:   uint32(1000),
			Found: true,
		}, nil
	}

	if resolved, handled, err := s.resolveKVSPath(ctx, storageID, filePath); err != nil {
		return nil, err
	} else if handled {
		return kvsGetAttrResponse(path, resolved), nil
	}
	if resolved, handled, err := s.resolveCfgPath(ctx, storageID, filePath); err != nil {
		return nil, err
	} else if handled {
		return kvsGetAttrResponse(path, resolved), nil
	}

	// Get file attributes using path index
	key, cached := s.getHashFromPath(storageID, filePath)
	s.logger.Debug("getattr looking up key",
		"path", path,
		"storage_id", storageID,
		"file_path", filePath,
		"hash_key", string(key),
		"cached", cached)

	var found *pb.GetAttrResponse
	err := s.db.View(func(tx metastore.Tx) error {
		value, err := tx.Get(bucketMetadata, key)
		if err != nil {
			s.logger.Debug("getattr key not found", "key", string(key), "error", err)
			return err
		}

		var stored storedMetadata
		if err := json.Unmarshal(value, &stored); err != nil {
			return err
		}

		mode := stored.Mode
		nlink := uint32(1)
		if stored.IsDir {
			mode = mode | uint32(syscall.S_IFDIR)
			nlink = 2
		} else {
			mode = mode | uint32(syscall.S_IFREG)
		}

		found = &pb.GetAttrResponse{
			Ino:   hashPath(path),
			Mode:  mode,
			Size:  stored.Size,
			Mtime: stored.Mtime,
			Atime: stored.Mtime,
			Ctime: stored.Mtime,
			Nlink: nlink,
			Uid:   uint32(1000),
			Gid:   uint32(1000),
			Found: true,
		}
		s.logger.Debug("getattr found",
			"path", path,
			"key", string(key),
			"mode", fmt.Sprintf("0%o", mode),
			"size", stored.Size,
			"is_dir", stored.IsDir)
		return nil
	})

	if err == nil && found != nil {
		return found, nil
	}

	if canonicalDir := s.lookupCanonicalDirectory(storageID, filePath); canonicalDir != nil {
		return &pb.GetAttrResponse{
			Ino:   canonicalDir.Ino,
			Mode:  canonicalDir.Mode,
			Size:  canonicalDir.Size,
			Mtime: canonicalDir.Mtime,
			Atime: canonicalDir.Mtime,
			Ctime: canonicalDir.Mtime,
			Nlink: 2,
			Uid:   uint32(1000),
			Gid:   uint32(1000),
			Found: true,
		}, nil
	}

	if summaryFile := s.lookupDirectorySummaryFile(storageID, filePath); summaryFile != nil {
		return &pb.GetAttrResponse{
			Ino:   summaryFile.Ino,
			Mode:  summaryFile.Mode,
			Size:  summaryFile.Size,
			Mtime: summaryFile.Mtime,
			Atime: summaryFile.Mtime,
			Ctime: summaryFile.Mtime,
			Nlink: 1,
			Uid:   uint32(1000),
			Gid:   uint32(1000),
			Found: true,
		}, nil
	}

	// NEW: Check if it's a virtual directory in the directory index
	if virtualDir := s.checkVirtualDirectory(storageID, filePath); virtualDir != nil {
		return &pb.GetAttrResponse{
			Ino:   virtualDir.Ino,
			Mode:  virtualDir.Mode,
			Size:  virtualDir.Size,
			Mtime: virtualDir.Mtime,
			Atime: virtualDir.Mtime,
			Ctime: virtualDir.Mtime,
			Nlink: 2,
			Uid:   uint32(1000),
			Gid:   uint32(1000),
			Found: true,
		}, nil
	}

	// NEW: Check if it's a virtual file in the directory index
	if virtualFile := s.checkVirtualFile(storageID, filePath); virtualFile != nil {
		return &pb.GetAttrResponse{
			Ino:   virtualFile.Ino,
			Mode:  virtualFile.Mode,
			Size:  virtualFile.Size,
			Mtime: virtualFile.Mtime,
			Atime: virtualFile.Mtime,
			Ctime: virtualFile.Mtime,
			Nlink: 1,
			Uid:   uint32(1000),
			Gid:   uint32(1000),
			Found: true,
		}, nil
	}

	// Check the failover cache for files whose origin node is unavailable,
	// matching the fallback Lookup and Read already provide.
	if failoverMeta, ok := s.checkFailoverCache(storageID, filePath); ok {
		mode := failoverMeta.Mode
		nlink := uint32(1)
		if failoverMeta.IsDir {
			mode = mode | uint32(syscall.S_IFDIR)
			nlink = 2
		} else {
			mode = mode | uint32(syscall.S_IFREG)
		}
		return &pb.GetAttrResponse{
			Ino:   hashPath(path),
			Mode:  mode,
			Size:  failoverMeta.Size,
			Mtime: failoverMeta.Mtime,
			Atime: failoverMeta.Mtime,
			Ctime: failoverMeta.Mtime,
			Nlink: nlink,
			Uid:   uint32(1000),
			Gid:   uint32(1000),
			Found: true,
		}, nil
	}

	// NEW: Forward to correct node if not handling locally (and not already forwarded)
	if s.enableForwarding && !isAlreadyForwarded(ctx) {
		targetNode := s.getTargetNode(storageID, filePath)

		// Try primary node first if healthy
		if targetNode != nil && targetNode.ID != s.nodeID && s.isNodeHealthy(targetNode.ID) {
			s.logger.Debug("getattr forwarding to primary node",
				"path", path,
				"storage_id", storageID,
				"file_path", filePath,
				"target_node", targetNode.ID)
			return s.forwardGetAttr(ctx, req, targetNode)
		}

		// Primary is unhealthy, try backup nodes
		if targetNode != nil && !s.isNodeHealthy(targetNode.ID) {
			backupNodes := s.getBackupNodes(storageID, filePath)
			for _, backup := range backupNodes {
				if backup.ID == s.nodeID {
					break
				}
				s.logger.Debug("getattr forwarding to backup node",
					"path", path,
					"primary", targetNode.ID,
					"backup", backup.ID)
				resp, err := s.forwardGetAttr(ctx, req, backup)
				if err == nil && resp.Found {
					return resp, nil
				}
			}
		}
	}
	s.logger.Debug("getattr not found", "path", path, "key", string(key))
	return &pb.GetAttrResponse{Found: false}, nil
}

// Read implements the Read RPC - lazy loads from Git repo.
func (s *Server) Read(req *pb.ReadRequest, stream grpc.ServerStreamingServer[pb.DataChunk]) error {
	start := time.Now()
	defer observeServerOp("read", start)
	serverOpsTotal.WithLabelValues("read").Inc()
	ctx := stream.Context()
	path := req.Path
	if s.access != nil {
		if err := s.access.AuthorizeRead(ctx, path); err != nil {
			return err
		}
	}
	span := oteltrace.SpanFromContext(ctx)
	span.SetAttributes(attribute.String("monofs.read.path", path))
	// Resolve path to (storageID, filePath)
	storageID, filePath, ok := s.resolvePathToStorage(path)
	span.SetAttributes(
		attribute.String("monofs.read.storage_id", storageID),
		attribute.String("monofs.read.file_path", filePath),
	)

	if !ok || filePath == "" {
		// A path that matches no storage prefix is a normal negative lookup:
		// callers probe for optional files (e.g. .guardian/OWNERS) and the
		// router retries relative-path fallbacks. Log at debug so these do not
		// flood the error stream; the NotFound status still tells the caller.
		s.logger.DebugContext(ctx, "read: path resolution failed", "path", path, "ok", ok, "storage_id", storageID, "file_path", filePath)
		span.AddEvent("monofs.read.path_resolution_failed", oteltrace.WithAttributes(
			attribute.String("monofs.read.path", path),
			attribute.String("monofs.read.storage_id", storageID),
			attribute.String("monofs.read.file_path", filePath),
		))
		return status.Errorf(codes.NotFound, "path resolution failed: %s", path)
	}

	if resolved, handled, err := s.resolveKVSPath(ctx, storageID, filePath); err != nil {
		return err
	} else if handled {
		if resolved == nil {
			return status.Errorf(codes.NotFound, "file not found: %s", path)
		}
		if resolved.isDir {
			return status.Errorf(codes.FailedPrecondition, "path is a directory: %s", path)
		}
		content, err := s.kvsStore.ReadFile(ctx, resolved.logicalPath)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return status.Errorf(codes.NotFound, "file not found: %s", path)
			}
			return status.Errorf(codes.Internal, "kvs read failed: %v", err)
		}
		offset := req.Offset
		size := req.Size
		if offset >= int64(len(content)) {
			return nil
		}
		content = content[offset:]
		if size > 0 && size < int64(len(content)) {
			content = content[:size]
		}
		chunkSize := 64 * 1024
		currentOffset := offset
		for len(content) > 0 {
			chunk := content
			if len(chunk) > chunkSize {
				chunk = chunk[:chunkSize]
			}
			if err := stream.Send(&pb.DataChunk{Data: chunk, Offset: currentOffset}); err != nil {
				return err
			}
			serverReadBytesTotal.Add(float64(len(chunk)))
			serverKVSReadOpsTotal.WithLabelValues("read").Inc()
			content = content[len(chunk):]
			currentOffset += int64(len(chunk))
		}
		return nil
	}
	if resolved, handled, err := s.resolveCfgPath(ctx, storageID, filePath); err != nil {
		return err
	} else if handled {
		if resolved == nil {
			return status.Errorf(codes.NotFound, "file not found: %s", path)
		}
		if resolved.isDir {
			return status.Errorf(codes.FailedPrecondition, "path is a directory: %s", path)
		}
		content, err := s.cfgStore.ReadFile(ctx, resolved.logicalPath)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return status.Errorf(codes.NotFound, "file not found: %s", path)
			}
			return status.Errorf(codes.Internal, "cfg read failed: %v", err)
		}
		offset := req.Offset
		size := req.Size
		if offset >= int64(len(content)) {
			return nil
		}
		content = content[offset:]
		if size > 0 && size < int64(len(content)) {
			content = content[:size]
		}
		chunkSize := 64 * 1024
		currentOffset := offset
		for len(content) > 0 {
			chunk := content
			if len(chunk) > chunkSize {
				chunk = chunk[:chunkSize]
			}
			if err := stream.Send(&pb.DataChunk{Data: chunk, Offset: currentOffset}); err != nil {
				return err
			}
			serverReadBytesTotal.Add(float64(len(chunk)))
			content = content[len(chunk):]
			currentOffset += int64(len(chunk))
		}
		return nil
	}

	// Try local metadata first (covers both owned files AND replicas from IngestReplicaBatch)
	var blobHash, repoURL, branch, displayPath string
	key, cached := s.getHashFromPath(storageID, filePath)

	s.logger.DebugContext(ctx, "read file",
		"path", path,
		"storage_id", storageID,
		"file_path", filePath,
		"hash_key", string(key),
		"cached", cached)

	err := s.db.View(func(tx metastore.Tx) error {
		value, err := tx.Get(bucketMetadata, key)
		if err != nil {
			return err
		}

		var stored storedMetadata
		if err := json.Unmarshal(value, &stored); err != nil {
			return err
		}

		blobHash = stored.BlobHash
		branch = stored.Branch
		repoURL = stored.RepoURL
		displayPath = stored.DisplayPath
		return nil
	})

	// If not found in primary storage, try failover cache
	if err != nil {
		if failoverMeta, ok := s.checkFailoverCache(storageID, filePath); ok {
			s.logger.DebugContext(ctx, "read: serving from failover cache",
				"path", path,
				"storage_id", storageID,
				"file_path", filePath)
			blobHash = failoverMeta.BlobHash
			branch = failoverMeta.Branch
			repoURL = failoverMeta.RepoURL
			displayPath = failoverMeta.DisplayPath
			err = nil // Clear error since we found it in failover cache
		}
	}

	// If not found locally, try forwarding to the correct node
	if err != nil && s.enableForwarding && !isAlreadyForwarded(ctx) {
		targetNode := s.getTargetNode(storageID, filePath)

		// Try primary node first if healthy
		if targetNode != nil && targetNode.ID != s.nodeID && s.isNodeHealthy(targetNode.ID) {
			s.logger.DebugContext(ctx, "read forwarding to primary node",
				"path", path,
				"storage_id", storageID,
				"file_path", filePath,
				"target_node", targetNode.ID)
			return s.forwardRead(req, stream, targetNode)
		}

		// Primary is unhealthy, try backup nodes
		if targetNode != nil && !s.isNodeHealthy(targetNode.ID) {
			backupNodes := s.getBackupNodes(storageID, filePath)
			for _, backup := range backupNodes {
				if backup.ID == s.nodeID {
					break
				}
				s.logger.DebugContext(ctx, "read forwarding to backup node",
					"path", path,
					"primary", targetNode.ID,
					"backup", backup.ID)
				fwdErr := s.forwardRead(req, stream, backup)
				if fwdErr == nil {
					return nil
				}
			}
		}
	}

	// If not found anywhere, return error. A missing file is a normal client
	// outcome (callers probe optional paths), so this stays at debug level; the
	// NotFound status and span event already surface the miss where it matters.
	if err != nil {
		s.logger.DebugContext(ctx, "read: metadata not found",
			"path", path,
			"storage_id", storageID,
			"file_path", filePath,
			"metadata_lookup_error", err)
		span.AddEvent("monofs.read.metadata_not_found", oteltrace.WithAttributes(
			attribute.String("monofs.read.path", path),
			attribute.String("monofs.read.storage_id", storageID),
			attribute.String("monofs.read.file_path", filePath),
			attribute.String("monofs.read.lookup_error", err.Error()),
		))
		return status.Errorf(codes.NotFound, "file not found: %s", path)
	}

	if blobHash == "" {
		s.logger.WarnContext(ctx, "read: blob hash is empty", "path", path, "repo_url", repoURL, "branch", branch, "display_path", displayPath)
		return status.Errorf(codes.NotFound, "blob hash is empty for: %s", path)
	}

	// SHA-256 of empty content — no need to hit the fetcher for 0-byte files.
	const emptyBlobHash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	if blobHash == emptyBlobHash {
		// Empty file — nothing to stream
		return nil
	}

	// Read blob content via fetcher
	var content []byte
	var wasPrefetched bool

	s.logger.DebugContext(ctx, "read: reading blob via fetcher", "blob_hash", blobHash, "repo_url", repoURL, "display_path", displayPath, "branch", branch)

	// Fetcher client is required for all blob reads
	if s.blobFetcher == nil {
		s.logger.ErrorContext(ctx, "read: fetcher client not configured - cannot read blobs without fetchers")
		return status.Errorf(codes.FailedPrecondition, "storage node not configured: fetcher client required")
	}

	offset := req.Offset
	if offset < 0 {
		offset = 0
	}
	size := req.Size

	// Negative cache: a blob that the fetcher reported missing is remembered
	// briefly so repeated reads do not hammer the fetcher/S3 on every request.
	if s.blobIsNegative(blobHash) {
		return status.Errorf(codes.NotFound, "blob not found (cached): %s", blobHash)
	}

	// Coalesce concurrent reads of the same blob. Without this, N workers
	// reading a cold or missing blob each issue a fetcher RPC and an S3 lookup.
	type blobFetchResult struct {
		content    []byte
		prefetched bool
	}
	fetchKey := fmt.Sprintf("%s|%d|%d", blobHash, offset, size)
	fetchValue, fetchErr, _ := s.blobFlight.Do(fetchKey, func() (any, error) {
		content, prefetched, err := s.readViaFetcher(ctx, storageID, blobHash, repoURL, filePath, branch, offset, size)
		if err != nil {
			return nil, err
		}
		return blobFetchResult{content: content, prefetched: prefetched}, nil
	})
	if fetchErr != nil {
		if isBlobNotFoundError(fetchErr) {
			s.markBlobNegative(blobHash)
		}
		s.logger.ErrorContext(ctx, "read: fetcher request failed", "path", path, "blob_hash", blobHash, "error", fetchErr)
		code := codes.Unavailable
		if strings.Contains(fetchErr.Error(), "blob not found") || strings.Contains(fetchErr.Error(), "not found") {
			code = codes.NotFound
		}
		return status.Errorf(code, "failed to read blob via fetcher: %v", fetchErr)
	}
	result, _ := fetchValue.(blobFetchResult)
	content, wasPrefetched = result.content, result.prefetched

	// Track prefetch hit/miss metrics
	if wasPrefetched {
		s.prefetchHits.Add(1)
	} else {
		s.prefetchMisses.Add(1)
	}

	s.filesServed.Add(1)

	// Record access for predictor (asynchronously to not block response)
	if s.predictor != nil {
		go s.recordAccessForPredictor(ctx, storageID, filePath, blobHash, repoURL, branch)
	}

	// The fetcher was asked for [offset, offset+size), so content is already
	// the requested window. Stream it directly; the DataChunk offset still
	// carries the original file position for clients.
	chunkSize := 64 * 1024
	currentOffset := offset

	for len(content) > 0 {
		chunk := content
		if len(chunk) > chunkSize {
			chunk = chunk[:chunkSize]
		}

		if err := stream.Send(&pb.DataChunk{
			Data:   chunk,
			Offset: currentOffset,
		}); err != nil {
			return err
		}
		serverReadBytesTotal.Add(float64(len(chunk)))

		content = content[len(chunk):]
		currentOffset += int64(len(chunk))
	}

	return nil
}

// Create implements the Create RPC.
func (s *Server) Create(ctx context.Context, req *pb.CreateRequest) (*pb.CreateResponse, error) {
	s.logger.Debug("create not implemented", "path", req.ParentPath+"/"+req.Name)
	return &pb.CreateResponse{Success: false}, fmt.Errorf("create not implemented")
}

// Write implements the Write RPC (client streaming).
func (s *Server) Write(stream grpc.ClientStreamingServer[pb.WriteRequest, pb.WriteResponse]) error {
	return fmt.Errorf("write not implemented")
}

// DeleteFile removes a file's metadata after rebalancing (called by router).
// This is used to clean up old file copies after files have been moved to new nodes.
// Important: This is ONLY called during rebalancing cleanup, NOT during recovery.
func (s *Server) DeleteFile(ctx context.Context, req *pb.DeleteFileRequest) (*pb.DeleteFileResponse, error) {
	serverOpsTotal.WithLabelValues("delete").Inc()
	if handledBackend := s.repositoryStorageBackend(req.StorageId, ""); handledBackend == storageBackendKVS {
		if err := s.deleteKVSFile(ctx, req.StorageId, req.FilePath); err != nil {
			return &pb.DeleteFileResponse{Success: false, Message: err.Error()}, err
		}
		return &pb.DeleteFileResponse{Success: true, Message: "File deleted successfully"}, nil
	}

	key := makeStorageKey(req.StorageId, req.FilePath)

	// Track if file existed to properly update counter
	var fileExisted bool
	var deletedBytes int64

	err := s.db.Update(func(tx metastore.Tx) error {
		// Check if file exists in owned files bucket
		ownershipKey := []byte(req.StorageId + ":" + req.FilePath)
		_, err := tx.Get(bucketOwnedFiles, ownershipKey)
		fileExisted = (err == nil)
		if fileExisted {
			deletedBytes, err = loadStoredMetadataSize(tx, key)
			if err != nil {
				return fmt.Errorf("failed to load metadata size: %w", err)
			}
		}

		// Remove from main metadata bucket
		if err := tx.Delete(bucketMetadata, key); err != nil && err != metastore.ErrKeyNotFound {
			return fmt.Errorf("failed to delete metadata: %w", err)
		}

		// Remove ownership tracking
		if err := tx.Delete(bucketOwnedFiles, ownershipKey); err != nil && err != metastore.ErrKeyNotFound {
			return fmt.Errorf("failed to delete ownership: %w", err)
		}

		// Remove from path index
		pathIndexKey := []byte(req.StorageId + ":" + req.FilePath)
		if err := tx.Delete(bucketPathIndex, pathIndexKey); err != nil && err != metastore.ErrKeyNotFound {
			return fmt.Errorf("failed to delete path index: %w", err)
		}

		// Remove from parent directory index
		parentDir := extractDirPath(req.FilePath)
		entryName := extractFileName(req.FilePath)
		if err := s.removeFromDirectoryIndex(tx, req.StorageId, parentDir, entryName); err != nil {
			s.logger.Warn("failed to remove file from dir index", "file_path", req.FilePath, "error", err)
		}
		if err := tx.Delete(bucketDirMeta, makeDirMetaKey(req.StorageId, req.FilePath)); err != nil && err != metastore.ErrKeyNotFound {
			return fmt.Errorf("failed to delete dir metadata: %w", err)
		}
		if err := s.pruneImplicitDirectories(tx, req.StorageId, parentDir); err != nil {
			return fmt.Errorf("failed to prune directories: %w", err)
		}

		return nil
	})

	if err != nil {
		s.logger.Warn("failed to delete file during rebalancing cleanup",
			"storage_id", req.StorageId,
			"file_path", req.FilePath,
			"error", err)
		return &pb.DeleteFileResponse{
			Success: false,
			Message: err.Error(),
		}, err
	}

	// Decrement counter only if file actually existed
	if fileExisted {
		s.totalFiles.Add(-1)
		if deletedBytes != 0 {
			s.ownedBytes.Add(-deletedBytes)
		}
		s.persistUsageCounters()
	}

	// Do not evict blob hashes from fetchers on per-file cleanup.
	// Fetchers deduplicate blobs globally by content hash, so deleting a hash here
	// can strand other Guardian/Doctor paths that still reference the same content.

	s.logger.Debug("file deleted after rebalancing",
		"storage_id", req.StorageId,
		"file_path", req.FilePath)

	return &pb.DeleteFileResponse{
		Success: true,
		Message: "File deleted successfully",
	}, nil
}

// DeleteRepository removes all data for a repository from this node.
// This includes: repo info, display path lookup, onboarding status,
// all owned files, all replica files, all directory indexes.
func (s *Server) DeleteRepository(ctx context.Context, req *pb.DeleteRepositoryOnNodeRequest) (*pb.DeleteRepositoryOnNodeResponse, error) {
	storageID := req.StorageId
	s.logger.Info("deleting repository from node", "storage_id", storageID)

	var filesDeleted int64
	var dirsDeleted int64
	var deletedBytes int64
	var deletedDisplayPath string

	kvsFilesDeleted, kvsDirsDeleted, err := s.deleteKVSRepository(ctx, storageID)
	if err != nil {
		s.logger.Error("failed to delete kvs-backed repository contents", "storage_id", storageID, "error", err)
		return &pb.DeleteRepositoryOnNodeResponse{
			Success: false,
			Message: err.Error(),
		}, err
	}
	filesDeleted += kvsFilesDeleted
	dirsDeleted += kvsDirsDeleted

	err = s.db.Update(func(tx metastore.Tx) error {
		// 1. Delete repo info
		repoKey := []byte(storageID)
		displayPath := ""
		if val, err := tx.Get(bucketRepos, repoKey); err == nil {
			var info repoInfo
			if json.Unmarshal(val, &info) == nil {
				displayPath = info.DisplayPath
			}
		}
		deletedDisplayPath = displayPath
		if err := tx.Delete(bucketRepos, repoKey); err != nil && err != metastore.ErrKeyNotFound {
			return fmt.Errorf("delete repo info: %w", err)
		}

		// 2. Delete display path → storage_id lookup and namespace index
		if displayPath != "" {
			lookupKey := []byte(displayPath)
			if err := tx.Delete(bucketRepoLookup, lookupKey); err != nil && err != metastore.ErrKeyNotFound {
				return fmt.Errorf("delete path lookup: %w", err)
			}
			if err := removeRepositoryNamespaceIndexTx(tx, displayPath); err != nil {
				return fmt.Errorf("remove repository namespace index: %w", err)
			}
		}

		// 3. Delete onboarding status
		onboardKey := []byte(storageID)
		if err := tx.Delete(bucketOnboardingStatus, onboardKey); err != nil && err != metastore.ErrKeyNotFound {
			// Ignore: bucket may not exist
		}

		// 4. Delete all owned files (prefix-scoped so other repositories' keys
		// are never materialized).
		prefix := []byte(storageID + ":")
		ownedKeys, err := prefixScanKeys(tx, bucketOwnedFiles, prefix)
		if err != nil {
			return fmt.Errorf("scan owned files: %w", err)
		}
		for _, key := range ownedKeys {
			keyStr := string(key)
			_, filePath, ok := splitOwnedFileKey(key)
			if ok {
				size, sizeErr := loadStoredMetadataSize(tx, makeStorageKey(storageID, filePath))
				if sizeErr != nil {
					return fmt.Errorf("load owned metadata size %q: %w", keyStr, sizeErr)
				}
				deletedBytes += size
				if err := tx.Delete(bucketMetadata, makeStorageKey(storageID, filePath)); err != nil && err != metastore.ErrKeyNotFound {
					s.logger.Warn("failed to delete owned file metadata", "key", keyStr)
				}
			} else {
				s.logger.Warn("failed to parse owned file key", "key", keyStr)
			}
			// Delete ownership tracking
			if err := tx.Delete(bucketOwnedFiles, key); err != nil && err != metastore.ErrKeyNotFound {
				s.logger.Warn("failed to delete ownership key", "key", keyStr)
			}
			// Delete from path index
			if err := tx.Delete(bucketPathIndex, key); err != nil && err != metastore.ErrKeyNotFound {
				// path index may use different key format
			}
			filesDeleted++
		}

		// 5. Delete all replica files
		replicaKeys, err := prefixScanKeys(tx, bucketReplicaFiles, prefix)
		if err != nil {
			return fmt.Errorf("scan replica files: %w", err)
		}
		for _, key := range replicaKeys {
			keyStr := string(key)
			if err := tx.Delete(bucketReplicaFiles, key); err != nil && err != metastore.ErrKeyNotFound {
				s.logger.Warn("failed to delete replica key", "key", keyStr)
			}
			// Also clean the metadata entry. Replica keys are
			// "storageID:filePath:primary:nodeID", so derive the canonical
			// metadata key from the storageID and file path rather than
			// reusing the replica key.
			trimmed := strings.TrimPrefix(keyStr, string(prefix))
			if idx := strings.LastIndex(trimmed, ":primary:"); idx > 0 {
				filePath := trimmed[:idx]
				if err := tx.Delete(bucketMetadata, makeStorageKey(storageID, filePath)); err != nil && err != metastore.ErrKeyNotFound {
					// may not exist
				}
			}
		}

		// 6. Delete all canonical directory metadata and the per-entry
		// directory-index records it governs. Iterating dir meta enumerates
		// every repository directory; their entries are keyed by a hash of
		// (storageID, dirPath), so they cannot be deleted by a storageID prefix
		// scan directly.
		dirMetaKeys, err := prefixScanKeys(tx, bucketDirMeta, prefix)
		if err != nil {
			return fmt.Errorf("scan dir metadata: %w", err)
		}
		for _, key := range dirMetaKeys {
			keyStr := string(key)
			dirPath := strings.TrimPrefix(keyStr, string(prefix))
			if err := tx.Delete(bucketDirMeta, key); err != nil && err != metastore.ErrKeyNotFound {
				s.logger.Warn("failed to delete dir metadata", "key", keyStr)
			}
			if dirPath != "" {
				if _, err := deleteDirEntries(tx, storageID, dirPath); err != nil {
					s.logger.Warn("failed to delete dir entries", "dir_path", dirPath, "error", err)
				}
			}
			dirsDeleted++
		}
		// Root entries have no directory metadata record.
		if _, err := deleteDirEntries(tx, storageID, ""); err != nil {
			s.logger.Warn("failed to delete root dir entries", "storage_id", storageID, "error", err)
		}

		return nil
	})

	if err != nil {
		s.logger.Error("failed to delete repository", "storage_id", storageID, "error", err)
		return &pb.DeleteRepositoryOnNodeResponse{
			Success: false,
			Message: err.Error(),
		}, err
	}

	// Update file counter
	s.totalFiles.Add(-filesDeleted)
	if deletedBytes != 0 {
		s.ownedBytes.Add(-deletedBytes)
	}
	s.persistUsageCounters()

	// Clear intermediate directory cache entries for every ancestor of the
	// deleted repository. The namespace index remains authoritative.
	if deletedDisplayPath != "" {
		parts := strings.Split(strings.Trim(deletedDisplayPath, "/"), "/")
		for i := 1; i < len(parts); i++ {
			s.intermediateDirCache.Delete(strings.Join(parts[:i], "/"))
		}
	}

	s.logger.Info("repository deleted from node",
		"storage_id", storageID,
		"files_deleted", filesDeleted,
		"dirs_deleted", dirsDeleted)

	return &pb.DeleteRepositoryOnNodeResponse{
		Success:      true,
		Message:      "Repository deleted successfully",
		FilesDeleted: filesDeleted,
		DirsDeleted:  dirsDeleted,
	}, nil
}

// readViaFetcher attempts to read blob content via the fetcher service.
// Returns the content, whether it was a prefetch hit, and any error.
func (s *Server) readViaFetcher(ctx context.Context, storageID, blobHash, repoURL, filePath, branch string, offset, length int64) (content []byte, wasPrefetched bool, err error) {
	start := time.Now()
	defer func() {
		result := "ok"
		if err != nil {
			if isBlobNotFoundError(err) {
				result = "not_found"
			} else {
				result = "error"
			}
		}
		serverFetchDurationSeconds.WithLabelValues(result).Observe(time.Since(start).Seconds())
	}()

	// Default to blob source type (packager archive). Git is optional.
	sourceType := fetcher.SourceTypeBlob

	// Check prefetch cache
	inCache, err := s.blobFetcher.CheckCacheSimple(ctx, repoURL, blobHash)
	if err != nil {
		return nil, false, fmt.Errorf("check cache failed: %w", err)
	}
	wasPrefetched = inCache

	// Fetch via fetcher service
	content, err = s.blobFetcher.FetchBlobSimple(ctx, storageID, repoURL, blobHash, filePath, branch, offset, length, sourceType)
	if err != nil {
		return nil, false, fmt.Errorf("fetch blob failed: %w", err)
	}

	return content, wasPrefetched, nil
}

// recordAccessForPredictor records file access for the predictor.
// The predictor handles prediction and prefetch triggering internally.
func (s *Server) recordAccessForPredictor(ctx context.Context, storageID, filePath, blobHash, repoURL, branch string) {
	// Default to blob source type
	sourceType := fetcher.SourceTypeBlob

	meta := &BlobMeta{
		BlobHash:   blobHash,
		RepoURL:    repoURL,
		Branch:     branch,
		SourceType: sourceType,
	}

	// Extract client ID from gRPC metadata if available
	clientID := "default"
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if ids := md.Get("x-client-id"); len(ids) > 0 {
			clientID = ids[0]
		}
	}

	s.predictor.RecordAccess(ctx, storageID, filePath, clientID, meta)
}

// RecordAccess handles prediction and prefetching internally

// QueryLogs implements the Doctor partition log query.
func (s *Server) StreamQueryLogs(req *pb.QueryLogsRequest, stream grpc.ServerStreamingServer[pb.QueryResultItem]) error {
	backend, err := s.doctorBackendOrErr()
	if err != nil {
		return status.Errorf(codes.Unavailable, "%v", err)
	}
	from := time.Unix(0, req.FromUnixNano).UTC()
	to := time.Unix(0, req.ToUnixNano).UTC()
	if req.FromUnixNano == 0 {
		from = time.Time{}
	}
	if req.ToUnixNano == 0 {
		to = time.Time{}
	}
	yield := func(record logengine.LogRecord) error {
		return streamQueryResult(record, stream.Send, "stream logs")
	}
	var batcher *queryResultBatcher
	if req.GetBatchSize() > 0 {
		batcher = newQueryResultBatcher(stream.Send, int(req.GetBatchSize()))
		yield = func(record logengine.LogRecord) error { return batcher.add(record) }
	}
	queryCtx := stream.Context()
	if req.GetVisiblePartitionsSet() {
		queryCtx = logengine.WithQueryScope(queryCtx, requestQueryScope(req.GetVisiblePartitions(), true))
	}
	if err := backend.StreamLogs(queryCtx, req.Query, req.Service, from, to, int(req.Limit), yield); err != nil {
		return s.telemetryQueryError(queryCtx, "query logs failed", err)
	}
	if batcher != nil {
		return batcher.flush()
	}
	return nil
}

// StreamMetricSeries streams per-series metadata from the chunk series index.
func (s *Server) StreamMetricSeries(req *pb.QueryMetricsRequest, stream grpc.ServerStreamingServer[pb.MetricSeriesItem]) error {
	backend, err := s.doctorBackendOrErr()
	if err != nil {
		return status.Errorf(codes.Unavailable, "%v", err)
	}
	from := time.Unix(0, req.FromUnixNano).UTC()
	to := time.Unix(0, req.ToUnixNano).UTC()
	if req.FromUnixNano == 0 {
		from = time.Time{}
	}
	if req.ToUnixNano == 0 {
		to = time.Time{}
	}
	queryCtx := stream.Context()
	if req.GetVisiblePartitionsSet() {
		queryCtx = logengine.WithQueryScope(queryCtx, requestQueryScope(req.GetVisiblePartitions(), true))
	}
	if err := backend.StreamMetricSeries(queryCtx, logengine.MetricQuery{
		MetricName:    req.MetricName,
		Service:       req.GetService(),
		LabelMatchers: protoMetricMatchers(req.GetLabelMatchers()),
	}, from, to, func(meta logengine.MetricSeriesMeta) error {
		return stream.Send(metricSeriesItemFromMeta(meta))
	}); err != nil {
		if errors.Is(err, logengine.ErrMetricSeriesLimit) {
			return status.Errorf(codes.ResourceExhausted, "query metric series failed: %v", err)
		}
		return status.Errorf(codes.Internal, "query metric series failed: %v", err)
	}
	return nil
}

// QueryServiceDiscovery implements the manifest-backed service catalog RPC.
func (s *Server) QueryServiceDiscovery(ctx context.Context, req *pb.ServiceDiscoveryRequest) (*pb.ServiceDiscoveryResponse, error) {
	backend, err := s.doctorBackendOrErr()
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "%v", err)
	}
	from := time.Unix(0, req.GetFromUnixNano()).UTC()
	to := time.Unix(0, req.GetToUnixNano()).UTC()
	if req.GetFromUnixNano() == 0 {
		from = time.Time{}
	}
	if req.GetToUnixNano() == 0 {
		to = time.Time{}
	}
	queryCtx := ctx
	if req.GetVisiblePartitionsSet() {
		queryCtx = logengine.WithQueryScope(queryCtx, requestQueryScope(req.GetVisiblePartitions(), true))
	}
	signals, err := serviceDiscoverySignals(req.GetSignals())
	if err != nil {
		return nil, err
	}
	source, ok := backend.(serviceDiscoveryBackend)
	if !ok {
		return nil, status.Error(codes.Unimplemented, "service discovery is not supported by this node")
	}
	services, complete, err := source.DiscoverServices(queryCtx, req.GetTenant(), from, to, signals)
	if err != nil {
		return nil, s.telemetryQueryError(queryCtx, "discover services failed", err)
	}
	out := make([]*pb.DiscoveredService, 0, len(services))
	for _, service := range services {
		out = append(out, &pb.DiscoveredService{
			Service:           service.Service,
			Partitions:        append([]string(nil), service.Partitions...),
			Signals:           append([]string(nil), service.Signals...),
			FirstSeenUnixNano: unixNanoOrZero(service.FirstSeen),
			LastSeenUnixNano:  unixNanoOrZero(service.LastSeen),
			AssetType:         service.AssetType,
			IdentityKind:      service.IdentityKind,
			LogCount:          int64(service.LogCount),
			ErrorCount:        int64(service.ErrorCount),
			TraceCount:        int64(service.TraceCount),
			TraceErrorCount:   int64(service.TraceErrorCount),
			MetricSeriesCount: int64(service.MetricSeries),
		})
	}
	return &pb.ServiceDiscoveryResponse{Services: out, Partial: !complete}, nil
}

func serviceDiscoverySignals(raw []string) ([]logengine.Signal, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]logengine.Signal, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, value := range raw {
		signal := logengine.Signal(strings.ToLower(strings.TrimSpace(value)))
		switch signal {
		case logengine.SignalLogs, logengine.SignalMetrics, logengine.SignalTraces:
		default:
			return nil, status.Errorf(codes.InvalidArgument, "unknown service discovery signal %q", value)
		}
		if _, ok := seen[string(signal)]; ok {
			continue
		}
		seen[string(signal)] = struct{}{}
		out = append(out, signal)
	}
	return out, nil
}

func metricSeriesItemFromMeta(meta logengine.MetricSeriesMeta) *pb.MetricSeriesItem {
	return &pb.MetricSeriesItem{
		MetricName:      meta.MetricName,
		Service:         meta.Service,
		Labels:          meta.Labels,
		MinTimeUnixNano: meta.MinTime.UnixNano(),
		MaxTimeUnixNano: meta.MaxTime.UnixNano(),
		MetricType:      meta.MetricType,
		Unit:            meta.Unit,
		Description:     meta.Description,
	}
}

func (s *Server) QueryLogs(ctx context.Context, req *pb.QueryLogsRequest) (*pb.QueryLogsResponse, error) {
	backend, err := s.doctorBackendOrErr()
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "%v", err)
	}
	from := time.Unix(0, req.FromUnixNano).UTC()
	to := time.Unix(0, req.ToUnixNano).UTC()
	if req.FromUnixNano == 0 {
		from = time.Time{}
	}
	if req.ToUnixNano == 0 {
		to = time.Time{}
	}
	queryCtx := ctx
	if req.GetVisiblePartitionsSet() {
		queryCtx = logengine.WithQueryScope(queryCtx, requestQueryScope(req.GetVisiblePartitions(), true))
	}
	records, err := backend.QueryLogs(queryCtx, req.Query, req.Service, from, to, int(req.Limit))
	if err != nil {
		return nil, s.telemetryQueryError(queryCtx, "query logs failed", err)
	}
	b, err := marshalJSON(records)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "marshal: %v", err)
	}
	return &pb.QueryLogsResponse{ResultsJson: b}, nil
}

// QueryDuckDBSQL implements the read-only DuckDB SQL console RPC. Partition
// scope is applied inside the DuckDB view, so the statement itself cannot
// widen access.
func (s *Server) QueryDuckDBSQL(ctx context.Context, req *pb.QueryDuckDBSQLRequest) (*pb.QueryDuckDBSQLResponse, error) {
	if err := s.requireInternalSQL(ctx); err != nil {
		return nil, err
	}
	backend, err := s.doctorBackendOrErr()
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "%v", err)
	}
	from := time.Unix(0, req.GetFromUnixNano()).UTC()
	to := time.Unix(0, req.GetToUnixNano()).UTC()
	if req.GetFromUnixNano() == 0 {
		from = time.Time{}
	}
	if req.GetToUnixNano() == 0 {
		to = time.Time{}
	}
	scope := logengine.QueryScope{}
	if req.GetVisiblePartitionsSet() {
		scope = requestQueryScope(req.GetVisiblePartitions(), true)
	}
	result, err := backend.QueryDuckDBSQL(ctx, req.GetDataset(), req.GetQuery(), from, to, int(req.GetLimit()), scope)
	if err != nil {
		if errors.Is(err, logengine.ErrDuckDBUnavailable) {
			return nil, status.Errorf(codes.FailedPrecondition, "%v", err)
		}
		// Preserve admission/backpressure and cancellation statuses from the
		// logquery sidecar so callers can return 429/504 instead of 502.
		switch status.Code(err) {
		case codes.ResourceExhausted, codes.DeadlineExceeded, codes.Canceled, codes.FailedPrecondition:
			return nil, status.Errorf(status.Code(err), "query duckdb sql failed: %v", err)
		}
		return nil, status.Errorf(codes.Internal, "query duckdb sql failed: %v", err)
	}
	data, err := marshalJSON(result)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "marshal duckdb sql: %v", err)
	}
	return &pb.QueryDuckDBSQLResponse{ResultsJson: string(data)}, nil
}

// QueryMetrics implements the Doctor partition metric query.
func (s *Server) StreamQueryMetrics(req *pb.QueryMetricsRequest, stream grpc.ServerStreamingServer[pb.QueryResultItem]) error {
	backend, err := s.doctorBackendOrErr()
	if err != nil {
		return status.Errorf(codes.Unavailable, "%v", err)
	}
	from := time.Unix(0, req.FromUnixNano).UTC()
	to := time.Unix(0, req.ToUnixNano).UTC()
	if req.FromUnixNano == 0 {
		from = time.Time{}
	}
	if req.ToUnixNano == 0 {
		to = time.Time{}
	}
	yield := func(record logengine.MetricRecord) error {
		return streamQueryResult(record, stream.Send, "stream metrics")
	}
	var batcher *queryResultBatcher
	if req.GetBatchSize() > 0 {
		batcher = newQueryResultBatcher(stream.Send, int(req.GetBatchSize()))
		yield = func(record logengine.MetricRecord) error { return batcher.add(record) }
	}
	queryCtx := stream.Context()
	if req.GetVisiblePartitionsSet() {
		queryCtx = logengine.WithQueryScope(queryCtx, requestQueryScope(req.GetVisiblePartitions(), true))
	}
	if err := backend.StreamMetrics(queryCtx, logengine.MetricQuery{
		MetricName:    req.MetricName,
		Service:       req.GetService(),
		LabelMatchers: protoMetricMatchers(req.GetLabelMatchers()),
	}, from, to, yield); err != nil {
		return s.telemetryQueryError(queryCtx, "query metrics failed", err)
	}
	if batcher != nil {
		return batcher.flush()
	}
	return nil
}

func (s *Server) QueryMetrics(ctx context.Context, req *pb.QueryMetricsRequest) (*pb.QueryMetricsResponse, error) {
	backend, err := s.doctorBackendOrErr()
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "%v", err)
	}
	from := time.Unix(0, req.FromUnixNano).UTC()
	to := time.Unix(0, req.ToUnixNano).UTC()
	if req.FromUnixNano == 0 {
		from = time.Time{}
	}
	if req.ToUnixNano == 0 {
		to = time.Time{}
	}
	queryCtx := ctx
	if req.GetVisiblePartitionsSet() {
		queryCtx = logengine.WithQueryScope(queryCtx, requestQueryScope(req.GetVisiblePartitions(), true))
	}
	records, err := backend.QueryMetrics(queryCtx, logengine.MetricQuery{
		MetricName:    req.MetricName,
		Service:       req.GetService(),
		LabelMatchers: protoMetricMatchers(req.GetLabelMatchers()),
	}, from, to)
	if err != nil {
		return nil, s.telemetryQueryError(queryCtx, "query metrics failed", err)
	}
	b, err := marshalJSON(records)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "marshal: %v", err)
	}
	return &pb.QueryMetricsResponse{ResultsJson: b}, nil
}

func protoMetricMatchers(matchers []*pb.MetricLabelMatcher) []logengine.MetricLabelMatcher {
	if len(matchers) == 0 {
		return nil
	}
	out := make([]logengine.MetricLabelMatcher, 0, len(matchers))
	for _, matcher := range matchers {
		if matcher == nil {
			continue
		}
		out = append(out, logengine.MetricLabelMatcher{
			Name:  matcher.GetName(),
			Value: matcher.GetValue(),
			Type:  protoMetricMatcherType(matcher.GetType()),
		})
	}
	return out
}

func protoMetricMatcherType(matchType pb.MetricLabelMatcherType) logengine.MetricMatchType {
	switch matchType {
	case pb.MetricLabelMatcherType_METRIC_LABEL_MATCHER_TYPE_NOT_EQUAL:
		return logengine.MetricMatchNotEqual
	case pb.MetricLabelMatcherType_METRIC_LABEL_MATCHER_TYPE_REGEXP:
		return logengine.MetricMatchRegexp
	case pb.MetricLabelMatcherType_METRIC_LABEL_MATCHER_TYPE_NOT_REGEXP:
		return logengine.MetricMatchNotRegexp
	default:
		return logengine.MetricMatchEqual
	}
}

// QueryTraces implements the Doctor partition trace query.
func (s *Server) StreamQueryTraces(req *pb.QueryTracesRequest, stream grpc.ServerStreamingServer[pb.QueryResultItem]) error {
	backend, err := s.doctorBackendOrErr()
	if err != nil {
		return status.Errorf(codes.Unavailable, "%v", err)
	}
	from := time.Unix(0, req.FromUnixNano).UTC()
	to := time.Unix(0, req.ToUnixNano).UTC()
	if req.FromUnixNano == 0 {
		from = time.Time{}
	}
	if req.ToUnixNano == 0 {
		to = time.Time{}
	}
	traceCtx := stream.Context()
	if req.GetVisiblePartitionsSet() {
		traceCtx = logengine.WithQueryScope(traceCtx, requestQueryScope(req.GetVisiblePartitions(), true))
	}
	if discovery := strings.TrimSpace(req.GetDiscovery()); discovery != "" {
		return s.streamTraceDiscovery(traceCtx, backend, discovery, req.GetDiscoveryTag(), from, to, stream)
	}
	yield := func(record logengine.SpanRecord) error {
		return streamQueryResult(record, stream.Send, "stream traces")
	}
	var batcher *queryResultBatcher
	if req.GetBatchSize() > 0 {
		batcher = newQueryResultBatcher(stream.Send, int(req.GetBatchSize()))
		yield = func(record logengine.SpanRecord) error { return batcher.add(record) }
	}
	if err := backend.StreamTraces(traceCtx, req.TraceId, req.Service, from, to, int(req.Limit), yield); err != nil {
		return s.telemetryQueryError(traceCtx, "query traces failed", err)
	}
	if batcher != nil {
		return batcher.flush()
	}
	return nil
}

type traceDiscoveryBackend interface {
	DiscoverTraceServices(context.Context, time.Time, time.Time) ([]string, error)
	DiscoverTraceTags(context.Context, time.Time, time.Time) ([]string, error)
	DiscoverTraceTagValues(context.Context, time.Time, time.Time, string) ([]string, error)
}

func (s *Server) streamTraceDiscovery(ctx context.Context, backend DoctorBackend, discovery, tag string, from, to time.Time, stream grpc.ServerStreamingServer[pb.QueryResultItem]) error {
	provider, ok := backend.(traceDiscoveryBackend)
	if !ok {
		return status.Errorf(codes.Unimplemented, "trace discovery is not supported by this backend")
	}
	var (
		values []string
		err    error
	)
	switch discovery {
	case "services":
		values, err = provider.DiscoverTraceServices(ctx, from, to)
	case "tags":
		values, err = provider.DiscoverTraceTags(ctx, from, to)
	case "tag_values":
		values, err = provider.DiscoverTraceTagValues(ctx, from, to, tag)
	default:
		return status.Errorf(codes.InvalidArgument, "unknown trace discovery mode %q", discovery)
	}
	if err != nil {
		return status.Errorf(codes.Internal, "trace discovery failed: %v", err)
	}
	for _, value := range values {
		b, marshalErr := json.Marshal(value)
		if marshalErr != nil {
			return status.Errorf(codes.Internal, "marshal trace discovery value: %v", marshalErr)
		}
		if sendErr := stream.Send(&pb.QueryResultItem{ItemJson: b}); sendErr != nil {
			return sendErr
		}
	}
	return nil
}

func (s *Server) QueryTraces(ctx context.Context, req *pb.QueryTracesRequest) (*pb.QueryTracesResponse, error) {
	backend, err := s.doctorBackendOrErr()
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "%v", err)
	}
	from := time.Unix(0, req.FromUnixNano).UTC()
	to := time.Unix(0, req.ToUnixNano).UTC()
	if req.FromUnixNano == 0 {
		from = time.Time{}
	}
	if req.ToUnixNano == 0 {
		to = time.Time{}
	}
	traceCtx := ctx
	if req.GetVisiblePartitionsSet() {
		traceCtx = logengine.WithQueryScope(traceCtx, requestQueryScope(req.GetVisiblePartitions(), true))
	}
	records, err := backend.QueryTraces(traceCtx, req.TraceId, req.Service, from, to, int(req.Limit))
	if err != nil {
		return nil, s.telemetryQueryError(traceCtx, "query traces failed", err)
	}
	b, err := marshalJSON(records)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "marshal: %v", err)
	}
	return &pb.QueryTracesResponse{ResultsJson: b}, nil
}

func streamQueryResult[T any](record T, send func(*pb.QueryResultItem) error, action string) error {
	itemJSON, err := marshalJSON(record)
	if err != nil {
		return status.Errorf(codes.Internal, "%s: marshal: %v", action, err)
	}
	return send(&pb.QueryResultItem{ItemJson: itemJSON})
}

// IngestLogs implements the Doctor partition log ingest.
func (s *Server) IngestLogs(ctx context.Context, req *pb.IngestLogsRequest) (*pb.IngestLogsResponse, error) {
	backend, err := s.doctorBackendOrErr()
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "%v", err)
	}
	records := protoToLogRecords(req.Logs)
	for i := range records {
		if records[i].Tenant == "" {
			records[i].Tenant = req.GetTenant()
		}
	}
	if err := backend.IngestLogs(ctx, req.ChunkId, records); err != nil {
		return nil, status.Errorf(codes.Internal, "ingest logs failed: %v", err)
	}
	return &pb.IngestLogsResponse{Ok: true}, nil
}

// IngestMetrics implements the Doctor partition metric ingest.
func (s *Server) IngestMetrics(ctx context.Context, req *pb.IngestMetricsRequest) (*pb.IngestMetricsResponse, error) {
	backend, err := s.doctorBackendOrErr()
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "%v", err)
	}
	records := protoToMetricRecords(req.Metrics)
	for i := range records {
		if records[i].Tenant == "" {
			records[i].Tenant = req.GetTenant()
		}
	}
	if err := backend.IngestMetrics(ctx, req.ChunkId, records); err != nil {
		return nil, status.Errorf(codes.Internal, "ingest metrics failed: %v", err)
	}
	return &pb.IngestMetricsResponse{Ok: true}, nil
}

// IngestTraces implements the Doctor partition trace ingest.
func (s *Server) IngestTraces(ctx context.Context, req *pb.IngestTracesRequest) (*pb.IngestTracesResponse, error) {
	backend, err := s.doctorBackendOrErr()
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "%v", err)
	}
	records := protoToSpanRecords(req.Spans)
	for i := range records {
		if records[i].Tenant == "" {
			records[i].Tenant = req.GetTenant()
		}
	}
	if err := backend.IngestTraces(ctx, req.ChunkId, records); err != nil {
		return nil, status.Errorf(codes.Internal, "ingest traces failed: %v", err)
	}
	return &pb.IngestTracesResponse{Ok: true}, nil
}
