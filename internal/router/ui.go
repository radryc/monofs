// Package router provides HTTP UI handlers for MonoFS.
package router

import (
	"archive/zip"
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/pprof"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/sharding"
	"github.com/radryc/monofs/internal/sourceguard"
	"github.com/radryc/monofs/internal/storage"
	"github.com/radryc/monofs/internal/storage/blob"
	"github.com/radryc/monofs/pkg/authz"
	"google.golang.org/grpc/metadata"
)

//go:embed ui/dist
var spaFS embed.FS

//go:embed static/*
var staticFiles embed.FS

// mockIngestStream implements MonoFSRouter_IngestRepositoryServer for HTTP ingestion.
// Progress messages are discarded — callers use fire-and-forget goroutines.
type mockIngestStream struct {
	ctx context.Context
}

func (s *mockIngestStream) Send(_ *pb.IngestProgress) error {
	return nil
}

func (s *mockIngestStream) Context() context.Context {
	return s.ctx
}

func (s *mockIngestStream) SendMsg(m interface{}) error {
	return nil
}

func (s *mockIngestStream) RecvMsg(m interface{}) error {
	return nil
}

func (s *mockIngestStream) SetHeader(metadata.MD) error {
	return nil
}

func (s *mockIngestStream) SendHeader(metadata.MD) error {
	return nil
}

func (s *mockIngestStream) SetTrailer(metadata.MD) {
}

// detachedIngestContext returns a context that outlives the HTTP request but
// still carries the caller's authenticated identity, so ingest authorization
// evaluates the original principal. The request context is cancelled as soon as
// the handler returns, so it cannot be reused directly by the async goroutine.
func detachedIngestContext(req *http.Request) context.Context {
	id, _ := authz.IdentityFromContext(req.Context())
	return authz.ContextWithIdentity(context.Background(), id)
}

func (r *Router) injectGuardianPartitionFromSource(ctx context.Context, source, ref, partitionName, token string) error {
	if source == "" {
		return fmt.Errorf("source is required")
	}
	if partitionName == "" {
		return fmt.Errorf("partition_name is required")
	}
	if ref == "" {
		ref = "main"
	}

	backend, err := storage.DefaultRegistry.CreateIngestionBackend(storage.IngestionTypeGit)
	if err != nil {
		return fmt.Errorf("create guardian source backend: %w", err)
	}
	defer backend.Cleanup()

	config := map[string]string{
		"branch":               ref,
		"display_path":         "guardian/" + partitionName,
		"git_source_allowlist": strings.Join(r.gitSourceAllowlist(), ","),
	}
	if err := backend.Validate(ctx, source, config); err != nil {
		return fmt.Errorf("validate guardian source: %s", sourceguard.SanitizeGitError(err))
	}
	if err := backend.Initialize(ctx, source, config); err != nil {
		return fmt.Errorf("initialize guardian source: %s", sourceguard.SanitizeGitError(err))
	}

	files := make([]*pb.InjectGuardianFile, 0, 64)
	if err := backend.WalkFiles(ctx, func(meta storage.FileMetadata) error {
		relPath := cleanGuardianRelativePath(meta.Path)
		if relPath == "" {
			return fmt.Errorf("guardian source file path %q is invalid", meta.Path)
		}
		files = append(files, &pb.InjectGuardianFile{
			Path:    relPath,
			Content: append([]byte(nil), meta.Content...),
		})
		return nil
	}); err != nil {
		return fmt.Errorf("walk guardian source: %w", err)
	}
	if len(files) == 0 {
		return fmt.Errorf("guardian source %q produced no files", source)
	}

	if _, err := r.InjectGuardianPartition(ctx, &pb.InjectGuardianPartitionRequest{
		GuardianToken: token,
		PartitionName: partitionName,
		Files:         files,
	}); err != nil {
		return fmt.Errorf("inject guardian partition: %w", err)
	}

	return nil
}

// apiRoutes returns the HTTP API surface. Keeping it in one table makes route
// drift visible to tests: ServeHTTP and the route-contract test share it.
func (r *Router) apiRoutes() map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"/api/ingest":                   r.handleIngest,
		"/api/ingest/file":              r.handleIngestFileUpload,
		"/api/workspace-sync/jobs":      r.handleWorkspaceSyncJobsAPI,
		"/api/workspace-sync/jobs/":     r.handleWorkspaceSyncJobsAPI,
		"/api/status":                   r.handleStatus,
		"/api/auth/me":                  r.handleAuthMe,
		"/api/repositories":             r.handleRepositoriesList,
		"/api/repositories/refresh":     r.handleRepositoryRefresh,
		"/api/workers/auto-refresh":     r.handleAutoRefreshWorker,
		"/api/routers":                  r.handleRouters,
		"/api/rebalance":                r.handleRebalance,
		"/api/clients":                  r.handleClientsAPI,
		"/api/local-clients":            r.handleLocalClientsAPI,
		"/api/fetchers":                 r.handleFetchersAPI,
		"/api/fetchers/storage-objects": r.handleFetcherStorageObjects,
		"/api/fetchers/observability":   r.handleFetcherObservability,
		"/api/fetcher-key-status":       r.handleFetcherKeyStatus,
		"/api/confirm-fetcher-key":      r.handleConfirmFetcherKey,
		"/api/logengine":                r.handleLogEngineAPI,
		"/api/span-engine":              r.handleLogEngineAPI,
		"/api/fs/ls":                    r.handleFSList,
		"/api/access/policy":            r.handleAccessPolicy,
		"/api/whitelist":                r.handleWhitelistAPI,
		"/api/whitelist/toggle":         r.handleWhitelistToggleAPI,
		"/api/access/enforce":           r.handleAccessEnforceStatusAPI,
		"/api/access/enforce/toggle":    r.handleAccessEnforceToggleAPI,
		"/api/merge-requests":           r.handleMergeRequestsAPI,
		"/api/merge-requests/":          r.handleMergeRequestsAPI,
		"/api/predictor":                r.handlePredictorAPI,
		"/api/pprof/collect":            r.handlePprofCollectAPI,
		"/api/bazel/status":             r.handleBazelStatusAPI,
		"/api/search":                   r.handleSearchAPI,
		"/api/search/indexes":           r.handleSearchIndexes,
		"/api/search/rebuild":           r.handleSearchRebuild,
		"/api/search/stats":             r.handleSearchStats,
		"/api/file/content":             r.handleFileContent,
		"/api/guardian/clients":         r.handleGuardianClientsAPI,
		"/api/guardian/local-clients":   r.handleGuardianLocalClientsAPI,
		"/api/guardian/inject":          r.handleGuardianInject,
		"/api/guardian/partitions":      r.handleGuardianPartitions,
		"/api/guardian/partitions/":     r.handleGuardianPartition,
		"/api/registry/stats":           r.handleRegistryStats,
		"/api/registry/repos":           r.handleRegistryRepos,
		"/api/registry/repos/":          r.handleRegistryRepoDetail,
		"/api/dependencies":             r.handleDependenciesAPI,
		"/api/pipelines":                r.handlePipelinesAPI,
		"/api/pipelines/":               r.handlePipelinesAPI,
		"/api/pipelines/help":           r.handlePipelineHelp,
		"/api/webhooks/github":          r.handleGitHubWebhook,
		"/api/webhooks/gitlab":          r.handleGitLabWebhook,
		"/health":                       r.handleHealth,
	}
}

// protectAPIRoute enforces administrator authorization on MonoFS control-plane
// endpoints when OIDC authentication is configured. Ingestion stays usable for
// non-admin users only when an access policy is loaded (the handler still
// enforces per-repository grants).
func (r *Router) protectAPIRoute(pattern string, handler http.HandlerFunc) http.HandlerFunc {
	if !r.config.OIDCEnabled || !isAdminOnlyAPIPath(pattern) {
		return handler
	}
	return func(w http.ResponseWriter, req *http.Request) {
		id, _ := authz.IdentityFromContext(req.Context())
		if pattern == "/api/ingest" || pattern == "/api/ingest/file" {
			if r.accessAdmin(id) || r.policyInstance() != nil {
				handler(w, req)
				return
			}
		} else if r.accessAdmin(id) {
			handler(w, req)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"message": "administrator role is required",
		})
	}
}

func isAdminOnlyAPIPath(pattern string) bool {
	switch pattern {
	case "/api/ingest",
		"/api/ingest/file",
		"/api/repositories/refresh",
		"/api/workers/auto-refresh",
		"/api/rebalance",
		"/api/confirm-fetcher-key",
		"/api/whitelist",
		"/api/whitelist/toggle",
		"/api/pprof/collect",
		"/api/search/rebuild",
		"/api/guardian/inject",
		"/api/access/enforce/toggle",
		"/api/fs/ls":
		return true
	default:
		return false
	}
}

// ServeHTTP returns an HTTP handler for the web UI.
func (r *Router) ServeHTTP() http.Handler {
	mux := http.NewServeMux()

	// API routes are declared in apiRoutes so tests can verify that every
	// registered endpoint stays reachable.
	for pattern, handler := range r.apiRoutes() {
		mux.HandleFunc(pattern, r.protectAPIRoute(pattern, handler))
	}

	// Prometheus metrics
	mux.Handle("/metrics", promhttp.Handler())
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	mux.Handle("/debug/pprof/allocs", pprof.Handler("allocs"))
	mux.Handle("/debug/pprof/block", pprof.Handler("block"))
	mux.Handle("/debug/pprof/goroutine", pprof.Handler("goroutine"))
	mux.Handle("/debug/pprof/heap", pprof.Handler("heap"))
	mux.Handle("/debug/pprof/mutex", pprof.Handler("mutex"))
	mux.Handle("/debug/pprof/threadcreate", pprof.Handler("threadcreate"))

	// Static files (logo, etc.)
	mux.Handle("/static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticFiles))))

	// SPA — serve Vue dist; fall back to index.html for all non-API paths
	dist, err := fs.Sub(spaFS, "ui/dist")
	if err != nil {
		panic("spaFS sub: " + err.Error())
	}
	fileServer := http.FileServer(http.FS(dist))
	mux.HandleFunc("/assets/", func(w http.ResponseWriter, req *http.Request) {
		fileServer.ServeHTTP(w, req)
	})
	mux.HandleFunc("/favicon.svg", func(w http.ResponseWriter, req *http.Request) {
		fileServer.ServeHTTP(w, req)
	})
	mux.HandleFunc("/icons.svg", func(w http.ResponseWriter, req *http.Request) {
		fileServer.ServeHTTP(w, req)
	})
	mux.HandleFunc("/", r.handleSPA(dist))

	// Also serve the same UI/API under a path prefix (e.g. /monofs) so that
	// deployments which route a sub-path to the router without rewriting the
	// path (like the AWS ALB) work. The SPA is built with a matching Vite base
	// in those deployments; requests are stripped back to the root mux.
	outer := http.NewServeMux()
	outer.Handle("/monofs/", http.StripPrefix("/monofs", mux))
	outer.HandleFunc("/monofs", func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, "/monofs/", http.StatusMovedPermanently)
	})
	outer.Handle("/", mux)

	return outer
}

// handleSPA serves the Vue SPA index.html for all non-asset routes.
func (r *Router) handleSPA(dist fs.FS) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		// Try to serve the requested file first
		path := strings.TrimPrefix(req.URL.Path, "/")
		if path == "" {
			path = "index.html"
		}
		f, err := dist.Open(path)
		if err == nil {
			f.Close()
			http.FileServer(http.FS(dist)).ServeHTTP(w, req)
			return
		}
		// Never let the SPA fallback swallow unknown API routes: clients such as
		// the e2e API contract tests expect a JSON 404 rather than HTML.
		trimmed := strings.TrimPrefix(req.URL.Path, "/")
		if trimmed == "api" || strings.HasPrefix(trimmed, "api/") || trimmed == "v1" || strings.HasPrefix(trimmed, "v1/") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "not found",
				"message": "api route not found",
			})
			return
		}
		// SPA fallback — serve index.html
		index, err := dist.Open("index.html")
		if err != nil {
			http.Error(w, "UI not built", http.StatusServiceUnavailable)
			return
		}
		defer index.Close()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		http.ServeContent(w, req, "index.html", time.Time{}, index.(io.ReadSeeker))
	}
}

func (r *Router) handleIngest(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Enforce ingestion whitelist
	r.refreshWhitelistIfStale(req.Context())
	if r.whitelist.Enabled() {
		clientID := req.FormValue("client_id")
		if clientID == "" {
			clientID = req.Header.Get("X-Client-ID")
		}
		if !r.whitelist.IsAllowed(clientID) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": fmt.Sprintf("client %q is not whitelisted for ingestion", clientID),
			})
			return
		}
	}

	source := req.FormValue("source")
	ref := req.FormValue("ref")
	sourceID := req.FormValue("source_id") // Optional: auto-generated if empty
	ingestionType := req.FormValue("ingestion_type")
	fetchType := req.FormValue("fetch_type")
	replicateData := req.FormValue("replicate_data") == "true"

	if source == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"message": "source is required",
		})
		return
	}

	// Default backend types
	if ingestionType == "" {
		ingestionType = "git"
	}
	if fetchType == "" {
		fetchType = "git"
	}

	if ingestionType == "file" {
		if !r.config.AllowLocalIngest {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": "local filesystem ingestion is disabled on this router (--local-ingest=false)",
			})
			return
		}
		canonical, err := r.validateLocalIngestSource(source)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": err.Error(),
			})
			return
		}
		if err := r.authorizeLocalPathIngest(req.Context()); err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": err.Error(),
			})
			return
		}
		source = canonical
	}

	// Guardian ingestion is not allowed through the UI — use the guardian API
	if ingestionType == "guardian" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"message": "guardian ingestion must use the guardian API endpoint",
		})
		return
	}

	gitLocalPath := false
	if ingestionType == "git" {
		validated, isLocal, err := r.validateGitIngestSource(req.Context(), source)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": err.Error(),
			})
			return
		}
		source = validated
		gitLocalPath = isLocal
	}

	// Parse backend config from form (format: ingestion_config[key]=value)
	ingestionConfig := make(map[string]string)
	fetchConfig := make(map[string]string)
	// Form parsing for nested configs would go here if needed

	ingestReq := &pb.IngestRequest{
		Source:          source,
		Ref:             ref,
		SourceId:        sourceID,
		IngestionType:   parseIngestionTypeString(ingestionType),
		FetchType:       parseFetchTypeString(fetchType),
		ReplicateData:   replicateData,
		IngestionConfig: ingestionConfig,
		FetchConfig:     fetchConfig,
	}

	// Authorize before returning "started": IngestRepository runs in a
	// goroutine, so a denial there would only reach the router log and the UI
	// would falsely report success. This mirrors the display-path derivation
	// inside IngestRepository; the authoritative check still runs there.
	displayPath := sourceID
	if displayPath == "" {
		if ingestReq.IngestionType == pb.IngestionType_INGESTION_FILE {
			displayPath = localSourceDisplayPath(source)
		} else {
			displayPath = normalizeRepoID(source)
		}
	}
	if err := r.authorizeIngest(req.Context(), ingestReq, displayPath); err != nil {
		r.logger.Warn("ingest rejected before start",
			"source", source,
			"display_path", displayPath,
			"error", err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"message": err.Error(),
		})
		return
	}
	if gitLocalPath {
		if err := r.authorizeLocalPathIngest(req.Context()); err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": err.Error(),
			})
			return
		}
	}

	// Start ingestion asynchronously to avoid blocking HTTP request. The
	// detached context is created before returning so the goroutine does not
	// race with the request's cancellation.
	ingestCtx := detachedIngestContext(req)
	go func() {
		stream := &mockIngestStream{ctx: ingestCtx}

		err := r.IngestRepository(ingestReq, stream)

		if err != nil {
			r.logger.Error("async ingestion failed",
				"source", source,
				"error", err)
		}
	}()

	// Return immediately - client will poll /api/repositories for progress
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"message": "Ingestion started",
		"status":  "in_progress",
	})
}

func (r *Router) handleIngestFileUpload(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Enforce the ingestion whitelist before touching the upload.
	r.refreshWhitelistIfStale(req.Context())
	if r.whitelist.Enabled() {
		clientID := req.FormValue("client_id")
		if clientID == "" {
			clientID = req.Header.Get("X-Client-ID")
		}
		if !r.whitelist.IsAllowed(clientID) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(map[string]any{
				"success": false,
				"message": fmt.Sprintf("client %q is not whitelisted for ingestion", clientID),
			})
			return
		}
	}

	if err := req.ParseMultipartForm(500 << 20); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]any{
			"success": false,
			"message": fmt.Sprintf("failed to parse upload: %v", err),
		})
		return
	}
	if req.MultipartForm != nil {
		// Remove spooled multipart temp files once the request is done.
		defer req.MultipartForm.RemoveAll()
	}

	if !r.config.AllowLocalIngest {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]any{
			"success": false,
			"message": "local filesystem ingestion is disabled on this router (--local-ingest=false)",
		})
		return
	}

	sourceID := strings.Trim(strings.TrimSpace(req.FormValue("source_id")), "/")
	ref := strings.TrimSpace(req.FormValue("ref"))

	uploads := collectUploadEntries(req)
	if len(uploads) == 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]any{
			"success": false,
			"message": "no files were uploaded",
		})
		return
	}

	// Folder uploads put a common root directory in front of every relative
	// path (for example "myrepo/src/main.go"). Strip it so the files land at
	// the root of the display path instead of under an extra directory.
	rootName := commonUploadRoot(uploads)
	if sourceID == "" {
		sourceID = rootName
	}
	if sourceID == "" {
		sourceID = "uploaded-" + time.Now().UTC().Format("20060102-150405")
	}
	if err := reservedManagedDisplayPathConflict(sourceID, pb.IngestionType_INGESTION_FILE); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]any{"success": false, "message": err.Error()})
		return
	}

	ingestReq := &pb.IngestRequest{
		Source:        "",
		Ref:           ref,
		SourceId:      sourceID,
		IngestionType: pb.IngestionType_INGESTION_FILE,
		FetchType:     pb.SourceType_SOURCE_TYPE_BLOB,
		IngestionConfig: map[string]string{
			"source_id":            sourceID,
			managedUploadConfigKey: "1",
		},
	}
	if err := r.authorizeIngest(req.Context(), ingestReq, sourceID); err != nil {
		r.logger.Warn("upload ingestion rejected", "source_id", sourceID, "error", err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]any{"success": false, "message": err.Error()})
		return
	}

	tempDir, err := os.MkdirTemp("", "monofs-upload-")
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]any{
			"success": false,
			"message": "failed to create temp directory",
		})
		return
	}

	fileCount := 0
	for _, upload := range uploads {
		relPath, ok := cleanUploadRelPath(upload.path)
		if !ok {
			r.logger.Warn("skipping unsafe upload path", "path", upload.path)
			continue
		}
		if rootName != "" {
			if relPath == rootName {
				continue
			}
			if strings.HasPrefix(relPath, rootName+"/") {
				relPath = strings.TrimPrefix(relPath, rootName+"/")
			}
		}
		if relPath == "" || relPath == "." {
			continue
		}

		destPath := filepath.Join(tempDir, filepath.FromSlash(relPath))
		if err := os.MkdirAll(filepath.Dir(destPath), 0755); err != nil {
			r.logger.Error("failed to create upload subdirectory", "path", filepath.Dir(destPath), "error", err)
			continue
		}

		src, err := upload.header.Open()
		if err != nil {
			r.logger.Error("failed to open uploaded file", "name", upload.path, "error", err)
			continue
		}

		dst, err := os.Create(destPath)
		if err != nil {
			src.Close()
			r.logger.Error("failed to create destination file", "path", destPath, "error", err)
			continue
		}

		_, copyErr := io.Copy(dst, src)
		src.Close()
		dst.Close()

		if copyErr != nil {
			r.logger.Error("failed to write uploaded file", "path", destPath, "error", copyErr)
			continue
		}

		fileCount++
	}

	if fileCount == 0 {
		os.RemoveAll(tempDir)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]any{
			"success": false,
			"message": "no files were uploaded",
		})
		return
	}

	ingestReq.Source = tempDir

	// Create the detached context before returning: the request context is
	// cancelled as soon as the handler returns.
	ingestCtx := detachedIngestContext(req)
	go func() {
		defer os.RemoveAll(tempDir)

		stream := &mockIngestStream{ctx: ingestCtx}
		err := r.IngestRepository(ingestReq, stream)

		if err != nil {
			r.logger.Error("async file upload ingestion failed",
				"source", tempDir,
				"error", err)
		}
	}()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"success":      true,
		"message":      fmt.Sprintf("Ingestion started with %d files", fileCount),
		"status":       "in_progress",
		"file_count":   fileCount,
		"display_path": sourceID,
	})
}

type uploadEntry struct {
	path   string
	header *multipart.FileHeader
}

// collectUploadEntries pairs uploaded files with their client-supplied relative
// paths. Go's multipart.FileHeader.Filename is reduced to a base name, so the
// optional repeated "paths" form field carries the directory structure for
// folder uploads. Older clients that only send files keep the single-file
// behaviour.
func collectUploadEntries(req *http.Request) []uploadEntry {
	if req.MultipartForm == nil {
		return nil
	}

	if files := req.MultipartForm.File["files"]; len(files) > 0 {
		paths := req.MultipartForm.Value["paths"]
		entries := make([]uploadEntry, 0, len(files))
		for i, header := range files {
			relPath := header.Filename
			if i < len(paths) && strings.TrimSpace(paths[i]) != "" {
				relPath = paths[i]
			}
			entries = append(entries, uploadEntry{path: relPath, header: header})
		}
		return entries
	}

	// Backwards compatibility: accept arbitrary file field names.
	var entries []uploadEntry
	for _, headers := range req.MultipartForm.File {
		for _, header := range headers {
			entries = append(entries, uploadEntry{path: header.Filename, header: header})
		}
	}
	return entries
}

// commonUploadRoot returns the single top-level directory shared by every
// entry, or "" when the entries do not share one.
func commonUploadRoot(entries []uploadEntry) string {
	root := ""
	for _, entry := range entries {
		clean, ok := cleanUploadRelPath(entry.path)
		if !ok {
			continue
		}
		// A root-level file (no "/") is not a shared directory prefix; treating
		// it as one would cause the upload loop to skip the only file.
		idx := strings.IndexByte(clean, '/')
		if idx < 0 {
			return ""
		}
		top := clean[:idx]
		if root == "" {
			root = top
			continue
		}
		if root != top {
			return ""
		}
	}
	return root
}

// cleanUploadRelPath normalises a client-provided relative path and rejects
// absolute paths and traversal outside the upload root.
func cleanUploadRelPath(p string) (string, bool) {
	p = strings.ReplaceAll(strings.TrimSpace(p), "\\", "/")
	p = strings.TrimPrefix(p, "/")
	if p == "" || strings.ContainsRune(p, 0) {
		return "", false
	}
	p = path.Clean(p)
	if p == "." || p == ".." || strings.HasPrefix(p, "../") || strings.HasPrefix(p, "/") {
		return "", false
	}
	return p, true
}

// parseIngestionTypeString converts string to IngestionType enum
func parseIngestionTypeString(s string) pb.IngestionType {
	switch s {
	case "git":
		return pb.IngestionType_INGESTION_GIT
	case "s3":
		return pb.IngestionType_INGESTION_S3
	case "file":
		return pb.IngestionType_INGESTION_FILE
	case "guardian":
		return pb.IngestionType_INGESTION_GUARDIAN
	default:
		return pb.IngestionType_INGESTION_GIT
	}
}

// parseFetchTypeString converts string to SourceType enum
func parseFetchTypeString(s string) pb.SourceType {
	switch s {
	case "git":
		return pb.SourceType_SOURCE_TYPE_GIT
	case "blob":
		return pb.SourceType_SOURCE_TYPE_BLOB
	default:
		return pb.SourceType_SOURCE_TYPE_BLOB
	}
}

// handleAuthMe reports the signed-in caller for the MonoFS UI header.
func (r *Router) handleAuthMe(w http.ResponseWriter, req *http.Request) {
	identity, _ := authz.IdentityFromContext(req.Context())
	display := identity.Email
	if display == "" {
		display = identity.Subject
	}
	if display == "" {
		display = identity.ClientID
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"authenticated": !identity.IsAnonymous(),
		"subject":       identity.Subject,
		"email":         identity.Email,
		"groups":        identity.Groups,
		"client_id":     identity.ClientID,
		"display":       display,
	})
}

func (r *Router) handleStatus(w http.ResponseWriter, req *http.Request) {
	// Serve cached data when fresh to keep UI responsive
	const cacheTTL = 2 * time.Second
	r.statusCacheMu.RLock()
	if r.statusCache != nil && time.Since(r.statusCacheAt) < cacheTTL {
		data := r.statusCache
		r.statusCacheMu.RUnlock()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(data)
		return
	}
	r.statusCacheMu.RUnlock()

	// Request data via channel (non-blocking, handled by separate goroutine)
	data, err := r.sendUIRequest(UIRequestStatus, 5*time.Second)
	if err != nil {
		r.logger.Error("failed to get status", "error", err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Service temporarily unavailable",
		})
		return
	}

	if status, ok := data.(*StatusData); ok {
		r.statusCacheMu.Lock()
		r.statusCache = status
		r.statusCacheAt = time.Now()
		r.statusCacheMu.Unlock()
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(data)
}

func (r *Router) handleRepositoriesList(w http.ResponseWriter, req *http.Request) {
	// Peer-merge requests must return this router's own state so the caller
	// can merge it. Build that snapshot directly instead of enqueueing on the
	// shared UI worker: during /api/routers fan-out the peer may be inside its
	// own buildRoutersData call, and routing the callback through the same
	// worker deadlocks until the peer timeout expires.
	if req.Header.Get("X-MonoFS-Peer-Merge") != "" {
		data := r.filterRepositoriesData(req, r.buildRepositoriesData())
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(data)
		return
	}

	// Serve cached data when fresh to keep UI responsive under load.
	const cacheTTL = 3 * time.Second
	r.repoCacheMu.RLock()
	if r.repoCache != nil && time.Since(r.repoCacheAt) < cacheTTL {
		data := r.filterRepositoriesData(req, r.repoCache)
		r.repoCacheMu.RUnlock()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(data)
		return
	}
	r.repoCacheMu.RUnlock()

	// Request data via channel (non-blocking, handled by separate goroutine)
	data, err := r.sendUIRequest(UIRequestRepositories, 5*time.Second)
	if err != nil {
		r.logger.Error("failed to get repositories", "error", err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Service temporarily unavailable",
		})
		return
	}

	if repos, ok := data.(*RepositoriesData); ok {
		r.mergePeerRepositories(req, repos)
		r.repoCacheMu.Lock()
		r.repoCache = repos
		r.repoCacheAt = time.Now()
		r.repoCacheMu.Unlock()
		data = r.filterRepositoriesData(req, repos)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(data)
}

// mergePeerRepositories fills per-repository ingest counts from peer routers.
// The async ingest snapshot lives only on the router that accepted the POST;
// without this merge the UI reports "0 files" whenever the load balancer
// answers from the other router, even though the files are on the nodes.
func (r *Router) mergePeerRepositories(req *http.Request, data *RepositoriesData) {
	if data == nil || req.Header.Get("X-MonoFS-Peer-Merge") != "" {
		return
	}
	r.mu.RLock()
	peers := append([]RouterPeer(nil), r.config.PeerRouters...)
	r.mu.RUnlock()
	if len(peers) == 0 {
		return
	}
	index := make(map[string]int, len(data.Repositories))
	for i, repo := range data.Repositories {
		if id, ok := repo["storage_id"].(string); ok && id != "" {
			index[id] = i
		}
	}
	authorization := strings.TrimSpace(req.Header.Get("Authorization"))
	for _, peer := range peers {
		base := strings.TrimRight(strings.TrimSpace(peer.URL), "/")
		if base == "" || base == "http://"+req.Host || base == "https://"+req.Host {
			continue
		}
		ctx, cancel := context.WithTimeout(req.Context(), 2*time.Second)
		peerReq, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/repositories", nil)
		if err != nil {
			cancel()
			continue
		}
		peerReq.Header.Set("X-MonoFS-Peer-Merge", "1")
		if authorization != "" {
			peerReq.Header.Set("Authorization", authorization)
		}
		// Browser sessions use a cookie, not a bearer token. Forward it so a
		// peer with access enforcement enabled can authorize the merge.
		if cookie := strings.TrimSpace(req.Header.Get("Cookie")); cookie != "" {
			peerReq.Header.Set("Cookie", cookie)
		}
		resp, err := http.DefaultClient.Do(peerReq)
		if err != nil {
			cancel()
			continue
		}
		var peerData RepositoriesData
		decodeErr := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&peerData)
		_ = resp.Body.Close()
		cancel()
		if decodeErr != nil {
			continue
		}
		for _, peerRepo := range peerData.Repositories {
			id, _ := peerRepo["storage_id"].(string)
			if id == "" {
				continue
			}
			i, ok := index[id]
			if !ok {
				data.Repositories = append(data.Repositories, peerRepo)
				index[id] = len(data.Repositories) - 1
				continue
			}
			local := data.Repositories[i]
			peerCount, _ := peerRepo["files_count"].(float64)
			localCount, _ := local["files_count"].(float64)
			if peerCount > localCount {
				local["files_count"] = peerCount
			}
			for _, key := range []string{"in_progress", "stage", "message", "total_files"} {
				if _, ok := local[key]; ok {
					continue
				}
				if value, ok := peerRepo[key]; ok {
					local[key] = value
				}
			}
			// Auto-refresh is sharded across routers. The repo row is served by
			// every router, but the worker state lives only on the shard that
			// owns the repository. Merge the peer's refresh trace so the UI
			// does not render "not checked" for a repo that is actively probed
			// by another router.
			localRefresh, _ := local["refresh"].(map[string]any)
			peerRefresh, _ := peerRepo["refresh"].(map[string]any)
			if peerRefresh != nil {
				local["refresh"] = mergeRefresh(localRefresh, peerRefresh)
			}
		}
	}
}

// mergeRefresh combines a local repository's watcher trace with a peer
// router's trace. The router that owns the auto-refresh shard is authoritative
// for the probe timestamps and status; cumulative counters take the maximum.
func mergeRefresh(local, peer map[string]any) map[string]any {
	if local == nil {
		return peer
	}
	if peer == nil {
		return local
	}
	localProbe := int64Value(local["last_probed_at"])
	peerProbe := int64Value(peer["last_probed_at"])
	localStatus := strings.TrimSpace(fmt.Sprint(local["last_probe_status"]))
	if peerProbe > localProbe || (localProbe == 0 && localStatus == "") {
		for _, key := range []string{
			"last_probed_at", "last_probe_status", "last_probe_error",
			"last_change_at", "next_probe_at",
		} {
			if value, ok := peer[key]; ok {
				local[key] = value
			}
		}
	}
	for _, key := range []string{"changes_total", "reingests_total"} {
		if int64Value(peer[key]) > int64Value(local[key]) {
			local[key] = peer[key]
		}
	}
	if int64Value(local["next_probe_at"]) == 0 && int64Value(peer["next_probe_at"]) > 0 {
		local["next_probe_at"] = peer["next_probe_at"]
	}
	return local
}

func (r *Router) handleRouters(w http.ResponseWriter, req *http.Request) {
	// Serve cached data when fresh - longer TTL since this fetches from peer routers
	const cacheTTL = 3 * time.Second
	r.routersCacheMu.RLock()
	if r.routersCache != nil && time.Since(r.routersCacheAt) < cacheTTL {
		data := r.routersCache
		r.routersCacheMu.RUnlock()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(data)
		return
	}
	r.routersCacheMu.RUnlock()

	data, err := r.sendUIRequest(UIRequestRouters, 8*time.Second)
	if err != nil {
		r.logger.Error("failed to get routers", "error", err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Service temporarily unavailable",
		})
		return
	}

	if routers, ok := data.(*RoutersData); ok {
		r.routersCacheMu.Lock()
		r.routersCache = routers
		r.routersCacheAt = time.Now()
		r.routersCacheMu.Unlock()
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(data)
}

func (r *Router) handleHealth(w http.ResponseWriter, req *http.Request) {
	// Simple health check - return 200 OK if router is running
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "healthy",
		"service": "monofs-router",
	})
}

func (r *Router) handleRebalance(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	storageID := req.FormValue("storage_id")
	if storageID == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"message": "storage_id is required",
		})
		return
	}

	// Check if repository exists
	r.mu.RLock()
	repo, exists := r.ingestedRepos[storageID]
	r.mu.RUnlock()

	if !exists {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"message": "repository not found",
		})
		return
	}

	// Check if already rebalancing
	repo.mu.RLock()
	currentState := repo.rebalanceState
	repo.mu.RUnlock()

	if currentState != RebalanceStateStable {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"message": "rebalancing already in progress",
			"state":   currentState.String(),
		})
		return
	}

	// Trigger rebalancing asynchronously
	r.logger.Info("manual rebalance triggered via API", "storage_id", storageID)
	go r.rebalanceRepository(storageID)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"message": "rebalancing started",
	})
}

// handleSearchAPI handles search requests
func (r *Router) handleSearchAPI(w http.ResponseWriter, req *http.Request) {
	client := r.searchClientSnapshot()
	if client == nil {
		http.Error(w, "Search service not configured", http.StatusServiceUnavailable)
		return
	}

	if req.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var searchReq struct {
		Query         string   `json:"query"`
		StorageID     string   `json:"storage_id"`
		CaseSensitive bool     `json:"case_sensitive"`
		Regex         bool     `json:"regex"`
		MaxResults    int      `json:"max_results"`
		FilePatterns  []string `json:"file_patterns"`
	}
	if err := json.NewDecoder(req.Body).Decode(&searchReq); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	if searchReq.MaxResults <= 0 {
		searchReq.MaxResults = 100
	}

	ctx, cancel := context.WithTimeout(req.Context(), 30*time.Second)
	defer cancel()

	// Forward the caller's bearer token so the search service can apply the
	// access policy to hits using the original identity.
	if authHeader := strings.TrimSpace(req.Header.Get("Authorization")); authHeader != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, "authorization", authHeader)
	}

	resp, err := client.Search(ctx, &pb.SearchRequest{
		Query:         searchReq.Query,
		StorageId:     searchReq.StorageID,
		CaseSensitive: searchReq.CaseSensitive,
		Regex:         searchReq.Regex,
		MaxResults:    int32(searchReq.MaxResults),
		FilePatterns:  searchReq.FilePatterns,
	})
	if err != nil {
		http.Error(w, fmt.Sprintf("Search failed: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// handleSearchIndexes returns all search indexes
func (r *Router) handleSearchIndexes(w http.ResponseWriter, req *http.Request) {
	client := r.searchClientSnapshot()
	if client == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error":   "Search service not configured or unavailable",
			"indexes": []interface{}{},
		})
		return
	}

	ctx, cancel := context.WithTimeout(req.Context(), 10*time.Second)
	defer cancel()

	resp, err := client.ListIndexes(ctx, &pb.ListIndexesRequest{})
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": fmt.Sprintf("Failed to list indexes: %v", err),
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// handleSearchRebuild triggers index rebuild
func (r *Router) handleSearchRebuild(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	client := r.searchClientSnapshot()
	if client == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error":   "Search service not configured or unavailable",
			"success": false,
		})
		return
	}

	if req.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Method not allowed",
		})
		return
	}

	var rebuildReq struct {
		StorageID string `json:"storage_id"`
		All       bool   `json:"all"`
		Force     bool   `json:"force"`
	}
	json.NewDecoder(req.Body).Decode(&rebuildReq)

	// Use longer timeout for rebuild operations (especially rebuild all)
	timeout := 60 * time.Second
	if rebuildReq.All {
		timeout = 120 * time.Second
	}
	ctx, cancel := context.WithTimeout(req.Context(), timeout)
	defer cancel()

	if rebuildReq.All {
		resp, err := client.RebuildAllIndexes(ctx, &pb.RebuildAllIndexesRequest{
			Force: rebuildReq.Force,
		})
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"error":   fmt.Sprintf("Failed to rebuild: %v", err),
				"success": false,
			})
			return
		}
		json.NewEncoder(w).Encode(resp)
	} else {
		resp, err := client.RebuildIndex(ctx, &pb.RebuildIndexRequest{
			StorageId: rebuildReq.StorageID,
			Force:     rebuildReq.Force,
		})
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"error":   fmt.Sprintf("Failed to rebuild: %v", err),
				"success": false,
			})
			return
		}
		json.NewEncoder(w).Encode(resp)
	}
}

// handleSearchStats returns search service statistics
func (r *Router) handleSearchStats(w http.ResponseWriter, req *http.Request) {
	client := r.searchClientSnapshot()
	if client == nil {
		http.Error(w, "Search service not configured", http.StatusServiceUnavailable)
		return
	}

	ctx, cancel := context.WithTimeout(req.Context(), 5*time.Second)
	defer cancel()

	resp, err := client.GetStats(ctx, &pb.StatsRequest{})
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to get stats: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// handleGuardianClientsAPI returns the list of connected guardian clients (local + peers)
func (r *Router) handleGuardianClientsAPI(w http.ResponseWriter, req *http.Request) {
	r.guardianClientsMu.RLock()

	now := time.Now()
	clients := make([]guardianClientJSON, 0, len(r.guardianClients))
	routerName := r.config.RouterName
	if routerName == "" {
		routerName = "local"
	}
	for _, gc := range r.guardianClients {
		state := "connected"
		if now.Sub(gc.lastHeartbeat) > 60*time.Second {
			state = "stale"
		}
		clients = append(clients, guardianClientJSON{
			ClientID:      gc.clientID,
			BaseURL:       gc.baseURL,
			LastHeartbeat: gc.lastHeartbeat.Unix(),
			ConnectedSec:  int64(now.Sub(gc.lastHeartbeat).Seconds()),
			State:         state,
			Router:        routerName,
		})
	}
	r.guardianClientsMu.RUnlock()

	// Fetch guardian clients from peer routers
	r.mu.RLock()
	peerToken := strings.TrimSpace(r.peerRouterToken)
	r.mu.RUnlock()
	peerClient, peerClientErr := r.config.Transport.HTTPClient(&http.Client{Timeout: 2 * time.Second})
	if peerClientErr != nil {
		r.logger.Warn("failed to configure peer http transport", "error", peerClientErr)
		peerClient = &http.Client{Timeout: 2 * time.Second}
	}
	for _, peer := range r.config.PeerRouters {
		peerURL, err := r.peerURL(peer.URL)
		if err != nil {
			continue
		}
		peerClients := fetchPeerGuardianClients(peerClient, peerURL, peer.Name, peerToken)
		clients = append(clients, peerClients...)
	}

	clients = dedupeGuardianClients(clients)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"guardian_clients": clients,
		"count":            len(clients),
	})
}

// handleClientsAPI returns the list of connected clients (local + peers)
func (r *Router) handleClientsAPI(w http.ResponseWriter, req *http.Request) {
	ctx, cancel := context.WithTimeout(req.Context(), 5*time.Second)
	defer cancel()

	resp, err := r.ListClients(ctx, &pb.ListClientsRequest{})
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to list clients: %v", err), http.StatusInternalServerError)
		return
	}

	// Fetch clients from peer routers and merge
	r.mu.RLock()
	peerToken := strings.TrimSpace(r.peerRouterToken)
	r.mu.RUnlock()
	peerClient, peerClientErr := r.config.Transport.HTTPClient(&http.Client{Timeout: 2 * time.Second})
	if peerClientErr != nil {
		r.logger.Warn("failed to configure peer http transport", "error", peerClientErr)
		peerClient = &http.Client{Timeout: 2 * time.Second}
	}
	for _, peer := range r.config.PeerRouters {
		peerURL, err := r.peerURL(peer.URL)
		if err != nil {
			continue
		}
		peerClients := fetchPeerClients(peerClient, peerURL, peerToken)
		if peerClients != nil {
			resp.Clients = append(resp.Clients, peerClients...)
		}
	}

	// Deduplicate by client_id (same client may appear on both routers after reconnect)
	seen := make(map[string]bool, len(resp.Clients))
	deduped := make([]*pb.ClientInfo, 0, len(resp.Clients))
	for _, c := range resp.Clients {
		if !seen[c.ClientId] {
			seen[c.ClientId] = true
			deduped = append(deduped, c)
		}
	}
	resp.Clients = deduped

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// handleLocalClientsAPI returns only this router's clients (called by peer routers).
func (r *Router) handleLocalClientsAPI(w http.ResponseWriter, req *http.Request) {
	ctx, cancel := context.WithTimeout(req.Context(), 5*time.Second)
	defer cancel()

	resp, err := r.ListClients(ctx, &pb.ListClientsRequest{})
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to list clients: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// handleGuardianLocalClientsAPI returns only this router's guardian clients (called by peer routers).
func (r *Router) handleGuardianLocalClientsAPI(w http.ResponseWriter, req *http.Request) {
	r.guardianClientsMu.RLock()
	defer r.guardianClientsMu.RUnlock()

	now := time.Now()
	clients := make([]guardianClientJSON, 0, len(r.guardianClients))
	for _, gc := range r.guardianClients {
		state := "connected"
		if now.Sub(gc.lastHeartbeat) > 60*time.Second {
			state = "stale"
		}
		clients = append(clients, guardianClientJSON{
			ClientID:      gc.clientID,
			BaseURL:       gc.baseURL,
			LastHeartbeat: gc.lastHeartbeat.Unix(),
			ConnectedSec:  int64(now.Sub(gc.lastHeartbeat).Seconds()),
			State:         state,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"guardian_clients": clients,
		"count":            len(clients),
	})
}

// handleFileContent reads file content for the code viewer
func (r *Router) handleFileContent(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var request struct {
		StorageID string `json:"storage_id"`
		FilePath  string `json:"file_path"`
	}
	if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	if request.StorageID == "" || request.FilePath == "" {
		http.Error(w, "storage_id and file_path are required", http.StatusBadRequest)
		return
	}

	// Increase timeout for streaming large files or slow connections
	ctx, cancel := context.WithTimeout(req.Context(), 120*time.Second)
	defer cancel()

	// Get repository info to retrieve display_path (repoID)
	r.mu.RLock()
	repo, exists := r.ingestedRepos[request.StorageID]
	r.mu.RUnlock()

	if !exists {
		http.Error(w, "Repository not found", http.StatusNotFound)
		return
	}

	displayPath := repo.repoID

	// Access policy: hide repositories the caller may not read.
	callerID, _ := authz.IdentityFromContext(req.Context())
	var visible bool
	if strings.HasPrefix(displayPath, "guardian/") || displayPath == "guardian-system" || displayPath == "atlas" {
		visible = r.canReadGuardianRepo(callerID, displayPath)
	} else {
		visible = r.canReadDisplayPath(callerID, displayPath)
	}
	if !visible {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]string{"error": "access denied"})
		return
	}

	// Get the node that has this file
	nodeResp, err := r.GetNodeForFile(ctx, &pb.GetNodeForFileRequest{
		StorageId: request.StorageID,
		FilePath:  request.FilePath,
	})
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to locate file: %v", err), http.StatusNotFound)
		return
	}

	// Get the node client
	r.mu.RLock()
	nodeState := r.nodes[nodeResp.NodeId]
	r.mu.RUnlock()

	if nodeState == nil || nodeState.client == nil {
		http.Error(w, "Node not available", http.StatusServiceUnavailable)
		return
	}

	// Read the file content using gRPC streaming
	// Backend expects: display_path/file_path
	fullPath := displayPath + "/" + request.FilePath
	stream, err := nodeState.client.Read(ctx, &pb.ReadRequest{
		Path:   fullPath,
		Offset: 0,
		Size:   10 * 1024 * 1024, // Max 10MB for code viewer
	})
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to read file: %v", err), http.StatusInternalServerError)
		return
	}

	// Collect all chunks
	var content []byte
	for {
		chunk, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			http.Error(w, fmt.Sprintf("Failed to read file data: %v", err), http.StatusInternalServerError)
			return
		}
		content = append(content, chunk.Data...)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{
		"content": string(content),
	})
}

// handleFetchersAPI returns fetcher cluster statistics
func (r *Router) handleFetchersAPI(w http.ResponseWriter, req *http.Request) {
	ctx, cancel := context.WithTimeout(req.Context(), 10*time.Second)
	defer cancel()

	// Always request source stats so cluster-level blob_stats are populated.
	stats, err := r.GetFetcherClusterStats(ctx, true)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error":     err.Error(),
			"available": false,
		})
		return
	}

	// Strip per-fetcher source stats unless ?detailed=true to keep the response small.
	if req.URL.Query().Get("detailed") != "true" {
		for i := range stats.Fetchers {
			stats.Fetchers[i].SourceStats = nil
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(stats)
}

// fetcherStorageObjectEntry is a single object as reported by one fetcher.
type fetcherStorageObjectEntry struct {
	Address      string                  `json:"address"`
	Healthy      bool                    `json:"healthy"`
	Error        string                  `json:"error,omitempty"`
	Objects      []storage.StorageObject `json:"objects"`
	ObjectsCount int                     `json:"objects_count"`
}

// handleFetcherStorageObjects aggregates the list of objects stored in the
// configured backend (S3/GCS/local archives) from every fetcher diagnostics
// endpoint. Returns best-effort data: individual fetcher errors are captured
// per-entry without failing the whole response.
func (r *Router) handleFetcherStorageObjects(w http.ResponseWriter, req *http.Request) {
	ctx, cancel := context.WithTimeout(req.Context(), 30*time.Second)
	defer cancel()

	client := &http.Client{Timeout: 10 * time.Second}
	var entries []fetcherStorageObjectEntry

	addFromConfigured := func(configured []string) {
		for _, raw := range configured {
			baseURL, _ := diagnosticsEndpoint(raw)
			if baseURL == "" {
				continue
			}
			entries = append(entries, r.queryFetcherStorageObjects(ctx, client, baseURL, raw))
		}
	}

	r.mu.RLock()
	configured := r.config.FetcherDiagnostics
	r.mu.RUnlock()

	if len(configured) > 0 {
		addFromConfigured(configured)
	} else if fetcherClient := r.getFetcherClient(); fetcherClient != nil {
		for _, fetcherAddr := range fetcherClient.AllFetchers() {
			diagAddr, err := addressWithOffset(fetcherAddr, 1)
			if err != nil {
				entries = append(entries, fetcherStorageObjectEntry{
					Address: fetcherAddr,
					Healthy: false,
					Error:   fmt.Sprintf("cannot compute diagnostics address: %v", err),
				})
				continue
			}
			entries = append(entries, r.queryFetcherStorageObjects(ctx, client, "http://"+diagAddr, fetcherAddr))
		}
	}

	var totalObjects int64
	var anyHealthy bool
	for _, e := range entries {
		if e.Healthy {
			anyHealthy = true
		}
		totalObjects += int64(e.ObjectsCount)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"fetchers":      entries,
		"total_objects": totalObjects,
		"healthy":       anyHealthy,
		"generated_at":  time.Now().UTC().Unix(),
	})
}

func (r *Router) queryFetcherStorageObjects(ctx context.Context, client *http.Client, baseURL, address string) fetcherStorageObjectEntry {
	entry := fetcherStorageObjectEntry{Address: address, Healthy: false}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/storage-objects", nil)
	if err != nil {
		entry.Error = fmt.Sprintf("build request: %v", err)
		return entry
	}
	resp, err := client.Do(req)
	if err != nil {
		entry.Error = fmt.Sprintf("connect: %v", err)
		return entry
	}
	defer resp.Body.Close()

	var data struct {
		Objects []storage.StorageObject `json:"objects"`
		Error   string                  `json:"error"`
		Healthy bool                    `json:"healthy"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		entry.Error = fmt.Sprintf("decode response: %v", err)
		return entry
	}

	entry.Healthy = data.Healthy && resp.StatusCode == http.StatusOK
	entry.Error = data.Error
	entry.Objects = data.Objects
	entry.ObjectsCount = len(data.Objects)
	return entry
}

// fetcherObservabilityEntry is one fetcher's WAL/read-through state.
type fetcherObservabilityEntry struct {
	Address   string                  `json:"address"`
	Healthy   bool                    `json:"healthy"`
	Error     string                  `json:"error,omitempty"`
	FetcherID string                  `json:"fetcher_id,omitempty"`
	Blob      *blob.BlobObservability `json:"blob,omitempty"`
}

type fetcherObservabilityTotals struct {
	WALPending              int   `json:"wal_pending"`
	WALRecordedTotal        int64 `json:"wal_recorded_total"`
	WALReplayedTotal        int64 `json:"wal_replayed_total"`
	WALUploadFailuresTotal  int64 `json:"wal_upload_failures_total"`
	CloudIndexEntries       int   `json:"cloud_index_entries"`
	CloudIndexLoadsTotal    int64 `json:"cloud_index_loads_total"`
	CloudLookupHits         int64 `json:"cloud_lookup_hits"`
	CloudLookupMisses       int64 `json:"cloud_lookup_misses"`
	CloudLookupErrors       int64 `json:"cloud_lookup_errors"`
	CloudDownloadsTotal     int64 `json:"cloud_downloads_total"`
	CloudDownloadBytes      int64 `json:"cloud_download_bytes"`
	ArchiveDeletesTotal     int64 `json:"archive_deletes_total"`
	CacheInvalidationsTotal int64 `json:"cache_invalidations_total"`

	DirectLookupHits   int64 `json:"direct_lookup_hits"`
	DirectLookupMisses int64 `json:"direct_lookup_misses"`
	V2Manifests        int64 `json:"v2_manifests"`
	V2Packs            int64 `json:"v2_packs"`

	BatchPendingBytes int64 `json:"batch_pending_bytes"`
	BatchOpenShards   int64 `json:"batch_open_shards"`

	CompactorRunsTotal           int64  `json:"compactor_runs_total"`
	CompactorShardsTotal         int64  `json:"compactor_shards_total"`
	CompactorPlansTotal          int64  `json:"compactor_plans_total"`
	CompactorPacksRetiredTotal   int64  `json:"compactor_packs_retired_total"`
	CompactorPacksDeletedTotal   int64  `json:"compactor_packs_deleted_total"`
	CompactorBytesRewrittenTotal int64  `json:"compactor_bytes_rewritten_total"`
	CompactorLastRunUnix         int64  `json:"compactor_last_run_unix"`
	CompactorLastError           string `json:"compactor_last_error,omitempty"`
}

// handleFetcherObservability aggregates WAL and S3 read-through state from
// every fetcher diagnostics endpoint.
func (r *Router) handleFetcherObservability(w http.ResponseWriter, req *http.Request) {
	ctx, cancel := context.WithTimeout(req.Context(), 15*time.Second)
	defer cancel()

	client := &http.Client{Timeout: 5 * time.Second}
	var entries []fetcherObservabilityEntry

	addFromConfigured := func(configured []string) {
		for _, raw := range configured {
			baseURL, _ := diagnosticsEndpoint(raw)
			if baseURL == "" {
				continue
			}
			entries = append(entries, r.queryFetcherObservability(ctx, client, baseURL, raw))
		}
	}

	r.mu.RLock()
	configured := r.config.FetcherDiagnostics
	r.mu.RUnlock()

	if len(configured) > 0 {
		addFromConfigured(configured)
	} else if fetcherClient := r.getFetcherClient(); fetcherClient != nil {
		for _, fetcherAddr := range fetcherClient.AllFetchers() {
			diagAddr, err := addressWithOffset(fetcherAddr, 1)
			if err != nil {
				entries = append(entries, fetcherObservabilityEntry{
					Address: fetcherAddr,
					Healthy: false,
					Error:   fmt.Sprintf("cannot compute diagnostics address: %v", err),
				})
				continue
			}
			entries = append(entries, r.queryFetcherObservability(ctx, client, "http://"+diagAddr, fetcherAddr))
		}
	}

	var totals fetcherObservabilityTotals
	anyHealthy := false
	for _, entry := range entries {
		if entry.Healthy {
			anyHealthy = true
		}
		if entry.Blob == nil {
			continue
		}
		totals.WALPending += entry.Blob.WALPending
		totals.WALRecordedTotal += entry.Blob.WALRecordedTotal
		totals.WALReplayedTotal += entry.Blob.WALReplayedTotal
		totals.WALUploadFailuresTotal += entry.Blob.WALUploadFailuresTotal
		totals.CloudIndexEntries += entry.Blob.CloudIndexEntries
		totals.CloudIndexLoadsTotal += entry.Blob.CloudIndexLoadsTotal
		totals.CloudLookupHits += entry.Blob.CloudLookupHits
		totals.CloudLookupMisses += entry.Blob.CloudLookupMisses
		totals.CloudLookupErrors += entry.Blob.CloudLookupErrors
		totals.CloudDownloadsTotal += entry.Blob.CloudDownloadsTotal
		totals.CloudDownloadBytes += entry.Blob.CloudDownloadBytes
		totals.ArchiveDeletesTotal += entry.Blob.ArchiveDeletesTotal
		totals.CacheInvalidationsTotal += entry.Blob.CacheInvalidationsTotal
		totals.DirectLookupHits += entry.Blob.DirectLookupHits
		totals.DirectLookupMisses += entry.Blob.DirectLookupMisses
		totals.V2Manifests += entry.Blob.V2Manifests
		totals.V2Packs += entry.Blob.V2Packs
		totals.BatchPendingBytes += entry.Blob.BatchPendingBytes
		totals.BatchOpenShards += entry.Blob.BatchOpenShards
		totals.CompactorRunsTotal += entry.Blob.CompactorRunsTotal
		totals.CompactorShardsTotal += entry.Blob.CompactorShardsTotal
		totals.CompactorPlansTotal += entry.Blob.CompactorPlansTotal
		totals.CompactorPacksRetiredTotal += entry.Blob.CompactorPacksRetiredTotal
		totals.CompactorPacksDeletedTotal += entry.Blob.CompactorPacksDeletedTotal
		totals.CompactorBytesRewrittenTotal += entry.Blob.CompactorBytesRewrittenTotal
		if entry.Blob.CompactorLastRunUnix > totals.CompactorLastRunUnix {
			totals.CompactorLastRunUnix = entry.Blob.CompactorLastRunUnix
		}
		if entry.Blob.CompactorLastError != "" {
			totals.CompactorLastError = entry.Blob.CompactorLastError
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"fetchers":     entries,
		"totals":       totals,
		"healthy":      anyHealthy,
		"generated_at": time.Now().UTC().Unix(),
	})
}

func (r *Router) queryFetcherObservability(ctx context.Context, client *http.Client, baseURL, address string) fetcherObservabilityEntry {
	entry := fetcherObservabilityEntry{Address: address, Healthy: false}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/observability", nil)
	if err != nil {
		entry.Error = fmt.Sprintf("build request: %v", err)
		return entry
	}
	resp, err := client.Do(req)
	if err != nil {
		entry.Error = fmt.Sprintf("connect: %v", err)
		return entry
	}
	defer resp.Body.Close()

	var data struct {
		FetcherID string                  `json:"fetcher_id"`
		Blob      *blob.BlobObservability `json:"blob"`
		Error     string                  `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		entry.Error = fmt.Sprintf("decode response: %v", err)
		return entry
	}
	entry.Healthy = resp.StatusCode == http.StatusOK && data.Error == ""
	entry.Error = data.Error
	entry.FetcherID = data.FetcherID
	entry.Blob = data.Blob
	return entry
}

// fetcherKeyStatusEntry is the per-fetcher result for /api/fetcher-key-status.
type fetcherKeyStatusEntry struct {
	Address     string `json:"address"`
	Healthy     bool   `json:"healthy"`
	State       string `json:"state"`
	KeySource   string `json:"key_source,omitempty"`
	Fingerprint string `json:"current_fingerprint,omitempty"`
	Accepted    string `json:"accepted_fingerprint,omitempty"`
	Error       string `json:"error,omitempty"`
	CanConfirm  bool   `json:"can_confirm"`
}

// fetcherKeyStatusResponse is the aggregated response for /api/fetcher-key-status.
type fetcherKeyStatusResponse struct {
	Fetchers    []fetcherKeyStatusEntry `json:"fetchers"`
	Pending     int                     `json:"pending_count"`
	Healthy     int                     `json:"healthy_count"`
	Total       int                     `json:"total_count"`
	AllGood     bool                    `json:"all_good"`
	GeneratedAt int64                   `json:"generated_at"`
}

// handleFetcherKeyStatus aggregates encryption-key-guard status from every
// configured fetcher diagnostics endpoint. Returns best-effort data: individual
// fetcher errors are captured per-entry without failing the whole response.
func (r *Router) handleFetcherKeyStatus(w http.ResponseWriter, req *http.Request) {
	ctx, cancel := context.WithTimeout(req.Context(), 15*time.Second)
	defer cancel()

	client := &http.Client{Timeout: 5 * time.Second}
	var entries []fetcherKeyStatusEntry

	addFromConfigured := func(configured []string) {
		for _, raw := range configured {
			baseURL, _ := diagnosticsEndpoint(raw)
			if baseURL == "" {
				continue
			}
			entries = append(entries, r.queryFetcherKeyStatus(ctx, client, baseURL, raw))
		}
	}

	r.mu.RLock()
	configured := r.config.FetcherDiagnostics
	r.mu.RUnlock()

	if len(configured) > 0 {
		addFromConfigured(configured)
	} else if fetcherClient := r.getFetcherClient(); fetcherClient != nil {
		for _, fetcherAddr := range fetcherClient.AllFetchers() {
			diagAddr, err := addressWithOffset(fetcherAddr, 1)
			if err != nil {
				entries = append(entries, fetcherKeyStatusEntry{
					Address: fetcherAddr,
					Healthy: false,
					State:   "unknown",
					Error:   fmt.Sprintf("cannot compute diagnostics address: %v", err),
				})
				continue
			}
			entries = append(entries, r.queryFetcherKeyStatus(ctx, client, "http://"+diagAddr, fetcherAddr))
		}
	}

	pending, healthy := 0, 0
	for _, e := range entries {
		if e.Healthy {
			healthy++
		}
		if e.State == "pending" {
			pending++
		}
	}

	resp := fetcherKeyStatusResponse{
		Fetchers:    entries,
		Pending:     pending,
		Healthy:     healthy,
		Total:       len(entries),
		AllGood:     len(entries) > 0 && pending == 0,
		GeneratedAt: time.Now().UTC().Unix(),
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func (r *Router) queryFetcherKeyStatus(ctx context.Context, client *http.Client, baseURL, address string) fetcherKeyStatusEntry {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/key-status", nil)
	if err != nil {
		return fetcherKeyStatusEntry{
			Address: address, Healthy: false, State: "unknown",
			Error: fmt.Sprintf("build request: %v", err),
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return fetcherKeyStatusEntry{
			Address: address, Healthy: false, State: "unknown",
			Error: fmt.Sprintf("connect: %v", err),
		}
	}
	defer resp.Body.Close()

	var data struct {
		State               string `json:"state"`
		KeySource           string `json:"key_source"`
		CurrentFingerprint  string `json:"current_fingerprint"`
		AcceptedFingerprint string `json:"accepted_fingerprint"`
		CanConfirm          bool   `json:"can_confirm"`
		Error               string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return fetcherKeyStatusEntry{
			Address: address, Healthy: false, State: "unknown",
			Error: fmt.Sprintf("decode response: %v", err),
		}
	}

	return fetcherKeyStatusEntry{
		Address:     address,
		Healthy:     data.State == "ok" || data.State == "auto_accepted" || data.State == "no_key",
		State:       data.State,
		KeySource:   data.KeySource,
		Fingerprint: data.CurrentFingerprint,
		Accepted:    data.AcceptedFingerprint,
		Error:       data.Error,
		CanConfirm:  data.CanConfirm,
	}
}

// handleConfirmFetcherKey forwards a key-confirmation request to every fetcher
// diagnostics endpoint. Returns the aggregated results.
func (r *Router) handleConfirmFetcherKey(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusMethodNotAllowed)
		json.NewEncoder(w).Encode(map[string]interface{}{"error": "POST required"})
		return
	}

	ctx, cancel := context.WithTimeout(req.Context(), 30*time.Second)
	defer cancel()

	client := &http.Client{Timeout: 10 * time.Second}
	type result struct {
		Address string `json:"address"`
		OK      bool   `json:"ok"`
		State   string `json:"state,omitempty"`
		Error   string `json:"error,omitempty"`
	}
	var results []result

	sendTo := func(baseURL, address string) {
		req2, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/confirm-key", nil)
		var res result
		res.Address = address
		if err != nil {
			res.Error = fmt.Sprintf("build request: %v", err)
			results = append(results, res)
			return
		}
		resp, err := client.Do(req2)
		if err != nil {
			res.Error = fmt.Sprintf("connect: %v", err)
			results = append(results, res)
			return
		}
		defer resp.Body.Close()

		var data struct {
			State string `json:"state"`
			Error string `json:"error"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
			res.Error = fmt.Sprintf("decode response: %v", err)
		} else {
			res.OK = resp.StatusCode == http.StatusOK
			res.State = data.State
			if data.Error != "" {
				res.Error = data.Error
			}
		}
		results = append(results, res)
	}

	r.mu.RLock()
	configured := r.config.FetcherDiagnostics
	r.mu.RUnlock()

	if len(configured) > 0 {
		for _, raw := range configured {
			baseURL, _ := diagnosticsEndpoint(raw)
			if baseURL == "" {
				continue
			}
			sendTo(baseURL, raw)
		}
	} else if fetcherClient := r.getFetcherClient(); fetcherClient != nil {
		for _, fetcherAddr := range fetcherClient.AllFetchers() {
			diagAddr, err := addressWithOffset(fetcherAddr, 1)
			if err != nil {
				results = append(results, result{
					Address: fetcherAddr,
					Error:   fmt.Sprintf("cannot compute diagnostics address: %v", err),
				})
				continue
			}
			sendTo("http://"+diagAddr, fetcherAddr)
		}
	}

	allOK := len(results) > 0
	for _, res := range results {
		if !res.OK {
			allOK = false
			break
		}
	}

	w.Header().Set("Content-Type", "application/json")
	if !allOK {
		w.WriteHeader(http.StatusMultiStatus)
	}
	json.NewEncoder(w).Encode(map[string]interface{}{
		"ok":      allOK,
		"results": results,
	})
}

// handleRegistryStats proxies to monofs-registry stats endpoint.
func (r *Router) handleRegistryStats(w http.ResponseWriter, req *http.Request) {
	r.mu.RLock()
	addr := r.registryAddr
	r.mu.RUnlock()

	if addr == "" {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"pulls": 0, "pushes": 0, "cache_hits": 0, "cache_misses": 0,
			"bytes_served": 0, "bytes_fetched": 0, "blob_count": 0,
		})
		return
	}

	body, _, err := r.proxyRegistryGET(req.Context(), r.config.Transport.HTTPURL(addr)+"/api/v1/stats")
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": err.Error(), "available": false,
		})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(body)
}

// handleRegistryRepos proxies to monofs-registry repos endpoint.
func (r *Router) handleRegistryRepos(w http.ResponseWriter, req *http.Request) {
	r.mu.RLock()
	addr := r.registryAddr
	r.mu.RUnlock()

	if addr == "" {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(map[string]interface{}{"repositories": []string{}})
		return
	}

	u := r.config.Transport.HTTPURL(addr) + "/api/v1/repos"
	if q := req.URL.RawQuery; q != "" {
		u += "?" + q
	}
	body, _, err := r.proxyRegistryGET(req.Context(), u)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(map[string]interface{}{"repositories": []string{}, "error": err.Error(), "available": false})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(body)
}

// handleRegistryRepoDetail proxies to monofs-registry per-repo detail endpoint.
func (r *Router) handleRegistryRepoDetail(w http.ResponseWriter, req *http.Request) {
	repo := strings.TrimPrefix(req.URL.Path, "/api/registry/repos/")
	if repo == "" {
		http.Error(w, "repo name required", http.StatusBadRequest)
		return
	}

	r.mu.RLock()
	addr := r.registryAddr
	r.mu.RUnlock()

	if addr == "" {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"name": repo,
			"tags": []map[string]string{},
		})
		return
	}

	u := r.config.Transport.HTTPURL(addr) + "/api/v1/repos/" + repo
	if q := req.URL.RawQuery; q != "" {
		u += "?" + q
	}
	body, _, err := r.proxyRegistryGET(req.Context(), u)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"name":      repo,
			"tags":      []map[string]string{},
			"error":     err.Error(),
			"available": false,
		})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(body)
}

func (r *Router) proxyRegistryGET(parentCtx context.Context, endpoint string) ([]byte, int, error) {
	ctx, cancel := context.WithTimeout(parentCtx, 4*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, 0, err
	}

	r.mu.RLock()
	bearerToken := strings.TrimSpace(r.registryAuthToken)
	r.mu.RUnlock()
	if bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+bearerToken)
	}

	client, err := r.config.Transport.HTTPClient(http.DefaultClient)
	if err != nil {
		return nil, 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		msg := strings.TrimSpace(string(body))
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return nil, resp.StatusCode, fmt.Errorf("registry upstream %s: %s", resp.Status, msg)
	}

	return body, resp.StatusCode, nil
}

// handleLogEngineAPI returns per-node doctor telemetry logengine stats.
func (r *Router) handleLogEngineAPI(w http.ResponseWriter, _ *http.Request) {
	r.mu.RLock()
	nodesSnapshot := r.snapshotUINodesLocked()
	spanEngine := strings.ToLower(strings.TrimSpace(r.config.SpanEngine))
	r.mu.RUnlock()
	if spanEngine == "" {
		spanEngine = "logengine"
	}

	type nodeLogStats struct {
		NodeID                 string `json:"node_id"`
		Address                string `json:"address"`
		Enabled                bool   `json:"enabled"`
		LogChunks              int64  `json:"log_chunks"`
		MetricChunks           int64  `json:"metric_chunks"`
		TraceChunks            int64  `json:"trace_chunks"`
		LogBuckets             int64  `json:"log_buckets"`
		MetricBuckets          int64  `json:"metric_buckets"`
		TraceBuckets           int64  `json:"trace_buckets"`
		LogCompactedBuckets    int64  `json:"log_compacted_buckets"`
		MetricCompactedBuckets int64  `json:"metric_compacted_buckets"`
		TraceCompactedBuckets  int64  `json:"trace_compacted_buckets"`
		DuckDBEnabled          bool   `json:"duckdb_enabled"`
		DuckDBMemoryLimit      string `json:"duckdb_memory_limit,omitempty"`
		DuckDBThreads          int32  `json:"duckdb_threads,omitempty"`
		DuckDBQueries          uint64 `json:"duckdb_queries,omitempty"`
		DuckDBErrors           uint64 `json:"duckdb_errors,omitempty"`
		DuckDBFallbacks        uint64 `json:"duckdb_fallbacks,omitempty"`
		DuckDBTempDir          string `json:"duckdb_temp_dir,omitempty"`
		CompactionRuns         uint64 `json:"compaction_runs"`
		CompactionInput        uint64 `json:"compaction_input_chunks"`
		CompactionOutput       uint64 `json:"compaction_output_chunks"`
		CompactionDeleted      uint64 `json:"compaction_deleted_chunks"`
		CompactionRecords      uint64 `json:"compaction_records"`
		CompactionRunning      bool   `json:"compaction_running"`
		CompactionTarget       int64  `json:"compaction_target_bytes"`
		LastCompaction         int64  `json:"last_compaction_unix_nano"`
		RetentionRuns          uint64 `json:"retention_runs"`
		RetentionDeleted       uint64 `json:"retention_deleted_chunks"`
		RetentionRewritten     uint64 `json:"retention_rewritten_chunks"`
		RetentionDroppedRows   uint64 `json:"retention_dropped_rows"`
		LastRetention          int64  `json:"last_retention_unix_nano"`
		LastRetentionDeleted   int64  `json:"last_retention_deleted_chunks"`
		LastRetentionRewritten int64  `json:"last_retention_rewritten_chunks"`
		LastRetentionDropped   int64  `json:"last_retention_dropped_rows"`
	}

	var (
		nodes                  []nodeLogStats
		clickHouseRaw          *pb.ClickHouseStats
		clickHouseNode         string
		totalLogs              int64
		totalMetrics           int64
		totalTraces            int64
		totalLogBuckets        int64
		totalMetricBuckets     int64
		totalTraceBuckets      int64
		totalLogCompacted      int64
		totalMetricCompacted   int64
		totalTraceCompacted    int64
		totalDuckDBQuery       uint64
		totalDuckDBErrors      uint64
		totalDuckDBFallbacks   uint64
		totalCompactionRuns    uint64
		totalCompactionIn      uint64
		totalCompactionOut     uint64
		totalCompactionDeleted uint64
		totalCompactionRecords uint64
		totalRetentionRuns     uint64
		totalRetentionDeleted  uint64
		totalRetentionRewrote  uint64
		totalRetentionDropped  uint64
		duckDBNodes            int
		anyEnabled             bool
	)

	for _, state := range nodesSnapshot {
		ns := nodeLogStats{
			NodeID:  state.id,
			Address: state.externalAddress,
		}
		if le := state.logEngineStats; le != nil {
			ns.Enabled = le.Enabled
			ns.LogChunks = le.LogChunks
			ns.MetricChunks = le.MetricChunks
			ns.TraceChunks = le.TraceChunks
			ns.LogBuckets = le.LogBuckets
			ns.MetricBuckets = le.MetricBuckets
			ns.TraceBuckets = le.TraceBuckets
			ns.LogCompactedBuckets = le.LogCompactedBuckets
			ns.MetricCompactedBuckets = le.MetricCompactedBuckets
			ns.TraceCompactedBuckets = le.TraceCompactedBuckets
			ns.DuckDBEnabled = le.DuckdbEnabled
			ns.DuckDBMemoryLimit = le.DuckdbMemoryLimit
			ns.DuckDBThreads = le.DuckdbThreads
			ns.DuckDBQueries = le.DuckdbQueries
			ns.DuckDBErrors = le.DuckdbErrors
			ns.DuckDBFallbacks = le.DuckdbFallbacks
			ns.DuckDBTempDir = le.DuckdbTempDir
			ns.CompactionRuns = le.CompactionRuns
			ns.CompactionInput = le.CompactionInputChunks
			ns.CompactionOutput = le.CompactionOutputChunks
			ns.CompactionDeleted = le.CompactionDeletedChunks
			ns.CompactionRecords = le.CompactionRecords
			ns.CompactionRunning = le.CompactionRunning
			ns.CompactionTarget = le.CompactionTargetBytes
			ns.LastCompaction = le.LastCompactionUnixNano
			ns.RetentionRuns = le.RetentionRuns
			ns.RetentionDeleted = le.RetentionDeletedChunks
			ns.RetentionRewritten = le.RetentionRewrittenChunks
			ns.RetentionDroppedRows = le.RetentionDroppedRows
			ns.LastRetention = le.LastRetentionUnixNano
			ns.LastRetentionDeleted = le.LastRetentionDeletedChunks
			ns.LastRetentionRewritten = le.LastRetentionRewrittenChunks
			ns.LastRetentionDropped = le.LastRetentionDroppedRows
			if le.Enabled {
				anyEnabled = true
				totalLogs += le.LogChunks
				totalMetrics += le.MetricChunks
				totalTraces += le.TraceChunks
				totalLogBuckets += le.LogBuckets
				totalMetricBuckets += le.MetricBuckets
				totalTraceBuckets += le.TraceBuckets
				totalLogCompacted += le.LogCompactedBuckets
				totalMetricCompacted += le.MetricCompactedBuckets
				totalTraceCompacted += le.TraceCompactedBuckets
			}
			if le.DuckdbEnabled {
				duckDBNodes++
				totalDuckDBQuery += le.DuckdbQueries
				totalDuckDBErrors += le.DuckdbErrors
				totalDuckDBFallbacks += le.DuckdbFallbacks
			}
			totalCompactionRuns += le.CompactionRuns
			totalCompactionIn += le.CompactionInputChunks
			totalCompactionOut += le.CompactionOutputChunks
			totalCompactionDeleted += le.CompactionDeletedChunks
			totalCompactionRecords += le.CompactionRecords
			totalRetentionRuns += le.RetentionRuns
			totalRetentionDeleted += le.RetentionDeletedChunks
			totalRetentionRewrote += le.RetentionRewrittenChunks
			totalRetentionDropped += le.RetentionDroppedRows
			if ch := le.Clickhouse; ch != nil && ch.Enabled {
				// Every node writes to the same ClickHouse tables, so the
				// router reports one snapshot instead of summing node stats.
				if clickHouseRaw == nil || (!clickHouseRaw.Healthy && ch.Healthy) {
					clickHouseRaw = ch
					clickHouseNode = state.id
				}
			}
		}
		nodes = append(nodes, ns)
	}

	// Sort for stable output.
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].NodeID < nodes[j].NodeID })

	// A node-reported ClickHouse snapshot wins over the router flag: the
	// router and server are deployed independently, and the data path is what
	// the page should describe.
	if clickHouseRaw != nil {
		spanEngine = "clickhouse"
	}

	type clickHouseStatsResponse struct {
		Enabled          bool   `json:"enabled"`
		Healthy          bool   `json:"healthy"`
		Version          string `json:"version,omitempty"`
		URL              string `json:"url,omitempty"`
		Database         string `json:"database,omitempty"`
		Tenant           string `json:"tenant,omitempty"`
		DiskTotalBytes   uint64 `json:"disk_total_bytes"`
		DiskFreeBytes    uint64 `json:"disk_free_bytes"`
		DiskUsedBytes    uint64 `json:"disk_used_bytes"`
		TotalBytes       uint64 `json:"total_bytes"`
		TotalRows        uint64 `json:"total_rows"`
		Parts            uint64 `json:"parts"`
		SpansBytes       uint64 `json:"spans_bytes"`
		SpansRows        uint64 `json:"spans_rows"`
		LogsBytes        uint64 `json:"logs_bytes"`
		LogsRows         uint64 `json:"logs_rows"`
		MetricsBytes     uint64 `json:"metrics_bytes"`
		MetricsRows      uint64 `json:"metrics_rows"`
		RetentionSeconds int64  `json:"retention_seconds"`
		Error            string `json:"error,omitempty"`
		MeasuredUnixNano int64  `json:"measured_unix_nano"`
		ReportingNode    string `json:"reporting_node,omitempty"`
	}
	var clickHouse *clickHouseStatsResponse
	if clickHouseRaw != nil {
		clickHouse = &clickHouseStatsResponse{
			Enabled:          clickHouseRaw.Enabled,
			Healthy:          clickHouseRaw.Healthy,
			Version:          clickHouseRaw.Version,
			URL:              clickHouseRaw.Url,
			Database:         clickHouseRaw.Database,
			Tenant:           clickHouseRaw.Tenant,
			DiskTotalBytes:   clickHouseRaw.DiskTotalBytes,
			DiskFreeBytes:    clickHouseRaw.DiskFreeBytes,
			DiskUsedBytes:    clickHouseRaw.DiskUsedBytes,
			TotalBytes:       clickHouseRaw.TotalBytes,
			TotalRows:        clickHouseRaw.TotalRows,
			Parts:            clickHouseRaw.Parts,
			SpansBytes:       clickHouseRaw.SpansBytes,
			SpansRows:        clickHouseRaw.SpansRows,
			LogsBytes:        clickHouseRaw.LogsBytes,
			LogsRows:         clickHouseRaw.LogsRows,
			MetricsBytes:     clickHouseRaw.MetricsBytes,
			MetricsRows:      clickHouseRaw.MetricsRows,
			RetentionSeconds: clickHouseRaw.RetentionSeconds,
			Error:            clickHouseRaw.Error,
			MeasuredUnixNano: clickHouseRaw.MeasuredUnixNano,
			ReportingNode:    clickHouseNode,
		}
	} else if spanEngine == "clickhouse" {
		clickHouse = &clickHouseStatsResponse{
			Enabled: true,
			Healthy: false,
			Error:   "No node has reported ClickHouse statistics yet",
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"span_engine":                spanEngine,
		"clickhouse":                 clickHouse,
		"enabled":                    anyEnabled,
		"log_chunks":                 totalLogs,
		"metric_chunks":              totalMetrics,
		"trace_chunks":               totalTraces,
		"log_buckets":                totalLogBuckets,
		"metric_buckets":             totalMetricBuckets,
		"trace_buckets":              totalTraceBuckets,
		"log_compacted_buckets":      totalLogCompacted,
		"metric_compacted_buckets":   totalMetricCompacted,
		"trace_compacted_buckets":    totalTraceCompacted,
		"stored_buckets":             totalLogBuckets + totalMetricBuckets + totalTraceBuckets,
		"compacted_buckets":          totalLogCompacted + totalMetricCompacted + totalTraceCompacted,
		"duckdb_nodes":               duckDBNodes,
		"duckdb_queries":             totalDuckDBQuery,
		"duckdb_errors":              totalDuckDBErrors,
		"duckdb_fallbacks":           totalDuckDBFallbacks,
		"compaction_runs":            totalCompactionRuns,
		"compaction_input_chunks":    totalCompactionIn,
		"compaction_output_chunks":   totalCompactionOut,
		"compaction_deleted_chunks":  totalCompactionDeleted,
		"compaction_records":         totalCompactionRecords,
		"retention_runs":             totalRetentionRuns,
		"retention_deleted_chunks":   totalRetentionDeleted,
		"retention_rewritten_chunks": totalRetentionRewrote,
		"retention_dropped_rows":     totalRetentionDropped,
		"nodes":                      nodes,
	})
}
func (r *Router) handleDependenciesAPI(w http.ResponseWriter, req *http.Request) {
	// Dependencies live under the shared "dependency" display path.
	if callerID, _ := authz.IdentityFromContext(req.Context()); !r.canReadDisplayPath(callerID, "dependency") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]string{"error": "access denied"})
		return
	}
	data, err := r.sendUIRequest(UIRequestDependencies, 10*time.Second)
	if err != nil {
		r.logger.Error("failed to get dependencies", "error", err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Service temporarily unavailable",
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(data)
}

// handlePredictorAPI returns predictor statistics from all storage nodes.
func (r *Router) handlePredictorAPI(w http.ResponseWriter, req *http.Request) {
	r.mu.RLock()
	nodesSnapshot := r.snapshotUINodesLocked()
	staleThreshold := r.config.UnhealthyThreshold
	r.mu.RUnlock()

	type nodePredictorStats struct {
		NodeID         string  `json:"node_id"`
		Address        string  `json:"address"`
		Enabled        bool    `json:"enabled"`
		MarkovChains   int32   `json:"markov_chains"`
		DirectoryMaps  int32   `json:"directory_maps"`
		Predictions    int64   `json:"predictions"`
		Prefetches     int64   `json:"prefetches"`
		PrefetchHits   int64   `json:"prefetch_hits"`
		PrefetchMisses int64   `json:"prefetch_misses"`
		HitRate        float64 `json:"hit_rate"`
		Error          string  `json:"error,omitempty"`
	}

	var (
		results []nodePredictorStats
		mu      sync.Mutex
		wg      sync.WaitGroup
	)

	for _, state := range nodesSnapshot {
		if state.client == nil || !state.healthy {
			continue
		}
		if staleThreshold > 0 && time.Since(state.lastSeen) > staleThreshold {
			continue
		}

		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()

			resp, err := state.client.GetPredictorStats(ctx, &pb.PredictorStatsRequest{})
			mu.Lock()
			defer mu.Unlock()

			if err != nil {
				results = append(results, nodePredictorStats{
					NodeID:  state.nodeID,
					Address: state.address,
					Error:   err.Error(),
				})
				return
			}

			results = append(results, nodePredictorStats{
				NodeID:         resp.NodeId,
				Address:        state.address,
				Enabled:        resp.Enabled,
				MarkovChains:   resp.MarkovChains,
				DirectoryMaps:  resp.DirectoryMaps,
				Predictions:    resp.Predictions,
				Prefetches:     resp.Prefetches,
				PrefetchHits:   resp.PrefetchHits,
				PrefetchMisses: resp.PrefetchMisses,
				HitRate:        resp.HitRate,
			})
		}()
	}

	wg.Wait()

	// Compute cluster totals
	var totalPredictions, totalPrefetches, totalHits, totalMisses int64
	var totalChains, totalDirs int32
	enabledNodes := 0
	for _, r := range results {
		if r.Enabled {
			enabledNodes++
			totalChains += r.MarkovChains
			totalDirs += r.DirectoryMaps
			totalPredictions += r.Predictions
			totalPrefetches += r.Prefetches
			totalHits += r.PrefetchHits
			totalMisses += r.PrefetchMisses
		}
	}

	var clusterHitRate float64
	if total := float64(totalHits + totalMisses); total > 0 {
		clusterHitRate = float64(totalHits) / total
	}

	response := map[string]interface{}{
		"nodes":             results,
		"total_nodes":       len(results),
		"enabled_nodes":     enabledNodes,
		"total_predictions": totalPredictions,
		"total_prefetches":  totalPrefetches,
		"total_hits":        totalHits,
		"total_misses":      totalMisses,
		"cluster_hit_rate":  clusterHitRate,
		"total_chains":      totalChains,
		"total_dir_maps":    totalDirs,
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// handleGuardianInject handles POST /api/guardian/inject — ingest a guardian partition
func (r *Router) handleGuardianInject(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	token := req.Header.Get("X-Guardian-Token")
	if token == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "message": "X-Guardian-Token header is required"})
		return
	}

	if _, ok := r.validateGuardianToken(token); !ok {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "message": "invalid guardian token"})
		return
	}

	source := req.FormValue("source")
	partitionName := req.FormValue("partition_name")
	ref := req.FormValue("ref")

	if source == "" || partitionName == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "message": "source and partition_name are required"})
		return
	}

	if strings.Contains(partitionName, "/") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "message": "partition_name must not contain '/'"})
		return
	}

	ingestionConfig := map[string]string{"guardian_token": token}

	go func() {
		err := r.injectGuardianPartitionFromSource(context.Background(), source, ref, partitionName, ingestionConfig["guardian_token"])
		if err != nil {
			r.logger.Error("guardian injection failed", "partition", partitionName, "error", err)
		}
	}()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"message": "Guardian ingestion started for partition: " + partitionName,
	})
}

// handleGuardianPartitions handles GET /api/guardian/partitions — list guardian partitions
func (r *Router) handleGuardianPartitions(w http.ResponseWriter, req *http.Request) {
	r.handleGuardianPartitionsPage(w, req)
}

// handleGuardianPartition handles DELETE /api/guardian/partitions/{name}[/files?path=...][/dirs?path=...]
func (r *Router) handleGuardianPartition(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodDelete {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	token := req.Header.Get("X-Guardian-Token")
	if token == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "message": "X-Guardian-Token header is required"})
		return
	}

	if _, ok := r.validateGuardianToken(token); !ok {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "message": "invalid guardian token"})
		return
	}

	// Parse path: /api/guardian/partitions/{name}[/files][/dirs]
	pathParts := strings.Split(strings.TrimPrefix(req.URL.Path, "/api/guardian/partitions/"), "/")
	if len(pathParts) == 0 || pathParts[0] == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "message": "partition name is required"})
		return
	}

	partitionName := pathParts[0]
	displayPath := "guardian/" + partitionName
	storageID := sharding.GenerateStorageID(displayPath)

	var subAction string
	if len(pathParts) > 1 {
		subAction = pathParts[1]
	}

	switch subAction {
	case "files":
		// DELETE /api/guardian/partitions/{name}/files?path=some/file.txt
		filePath := req.URL.Query().Get("path")
		if filePath == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "message": "path query parameter is required"})
			return
		}
		resp, err := r.deleteGuardianFileFromAllNodes(storageID, filePath)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "message": err.Error()})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)

	case "dirs":
		// DELETE /api/guardian/partitions/{name}/dirs?path=some/subdir
		dirPath := req.URL.Query().Get("path")
		if dirPath == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "message": "path query parameter is required"})
			return
		}
		resp, err := r.deleteGuardianDirFromAllNodes(storageID, dirPath)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "message": err.Error()})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)

	case "":
		// DELETE /api/guardian/partitions/{name} — delete entire partition
		resp, err := r.deleteRepositoryInternal(req.Context(), storageID)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "message": err.Error()})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"success": resp.Success, "message": resp.Message})

	default:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "message": "unknown sub-action: " + subAction})
	}
}

type pprofCollectRequest struct {
	Profiles           []string `json:"profiles"`
	CpuDurationSeconds int      `json:"cpu_duration_seconds"`
}

type pprofTarget struct {
	ServiceType string `json:"service_type"`
	Name        string `json:"name"`
	Address     string `json:"address"`
	BaseURL     string `json:"base_url"`
}

type pprofProfileResult struct {
	Profile string `json:"profile"`
	OK      bool   `json:"ok"`
	Bytes   int    `json:"bytes,omitempty"`
	Error   string `json:"error,omitempty"`
}

type pprofTargetResult struct {
	ServiceType string               `json:"service_type"`
	Name        string               `json:"name"`
	Address     string               `json:"address"`
	BaseURL     string               `json:"base_url"`
	Profiles    []pprofProfileResult `json:"profiles"`
}

type pprofCollectManifest struct {
	GeneratedAt          string              `json:"generated_at"`
	Profiles             []string            `json:"profiles"`
	CpuDurationSeconds   int                 `json:"cpu_duration_seconds"`
	RequestedTargetCount int                 `json:"requested_target_count"`
	Results              []pprofTargetResult `json:"results"`
}

func (r *Router) handlePprofCollectAPI(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	bodyReq := pprofCollectRequest{}
	if req.Body != nil {
		defer req.Body.Close()
		if err := json.NewDecoder(req.Body).Decode(&bodyReq); err != nil && err != io.EOF {
			http.Error(w, "Invalid request body", http.StatusBadRequest)
			return
		}
	}

	profiles := normalizePprofProfiles(bodyReq.Profiles)
	if len(profiles) == 0 {
		profiles = []string{"cpu", "heap", "goroutine"}
	}
	cpuSeconds := bodyReq.CpuDurationSeconds
	if cpuSeconds <= 0 {
		cpuSeconds = 30
	}
	if cpuSeconds > 120 {
		cpuSeconds = 120
	}

	targets := r.collectPprofTargets(req)
	if len(targets) == 0 {
		http.Error(w, "No pprof targets discovered", http.StatusServiceUnavailable)
		return
	}

	r.logger.Info("pprof collection starting",
		"targets", len(targets),
		"profiles", profiles,
		"cpu_seconds", cpuSeconds)

	collectCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	manifest, files := collectPprofArtifacts(collectCtx, targets, profiles, cpuSeconds)

	var failedTargets, failedProfiles int
	for _, result := range manifest.Results {
		for _, p := range result.Profiles {
			if !p.OK {
				failedProfiles++
				r.logger.Warn("pprof profile fetch failed",
					"service_type", result.ServiceType,
					"name", result.Name,
					"address", result.Address,
					"profile", p.Profile,
					"error", p.Error)
			}
		}
		hasTargetFailed := false
		for _, p := range result.Profiles {
			if !p.OK {
				hasTargetFailed = true
				break
			}
		}
		if hasTargetFailed {
			failedTargets++
		}
	}
	r.logger.Info("pprof collection completed",
		"targets", len(targets),
		"failed_targets", failedTargets,
		"failed_profiles", failedProfiles,
		"files_collected", len(files))

	buf := bytes.NewBuffer(nil)
	zw := zip.NewWriter(buf)
	for name, data := range files {
		fileWriter, err := zw.Create(name)
		if err != nil {
			http.Error(w, fmt.Sprintf("Failed to create zip entry: %v", err), http.StatusInternalServerError)
			return
		}
		if _, err := fileWriter.Write(data); err != nil {
			http.Error(w, fmt.Sprintf("Failed to write zip entry: %v", err), http.StatusInternalServerError)
			return
		}
	}
	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to encode manifest: %v", err), http.StatusInternalServerError)
		return
	}
	manifestWriter, err := zw.Create("manifest.json")
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to create manifest entry: %v", err), http.StatusInternalServerError)
		return
	}
	if _, err := manifestWriter.Write(manifestBytes); err != nil {
		http.Error(w, fmt.Sprintf("Failed to write manifest entry: %v", err), http.StatusInternalServerError)
		return
	}
	if err := zw.Close(); err != nil {
		http.Error(w, fmt.Sprintf("Failed to finalize zip: %v", err), http.StatusInternalServerError)
		return
	}

	succeeded := len(targets) - failedTargets
	filename := fmt.Sprintf("monofs-pprof-%d.zip", time.Now().Unix())
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	w.Header().Set("X-Pprof-Target-Count", strconv.Itoa(len(targets)))
	w.Header().Set("X-Pprof-Success-Targets", strconv.Itoa(succeeded))
	w.Header().Set("X-Pprof-Failed-Targets", strconv.Itoa(failedTargets))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func (r *Router) collectPprofTargets(req *http.Request) []pprofTarget {
	targets := make([]pprofTarget, 0, 16)
	seen := make(map[string]bool)

	addTarget := func(t pprofTarget) {
		if t.BaseURL == "" {
			return
		}
		key := t.ServiceType + "|" + t.Name + "|" + t.BaseURL
		if seen[key] {
			return
		}
		seen[key] = true
		targets = append(targets, t)
	}

	// Routers: local router + configured peers.
	if baseURL := routerBaseURLFromRequest(req); baseURL != "" {
		addTarget(pprofTarget{
			ServiceType: "router",
			Name:        r.config.RouterName,
			Address:     baseURL,
			BaseURL:     baseURL,
		})
	}
	for _, peer := range r.config.PeerRouters {
		peerURL, err := r.peerURL(peer.URL)
		if err != nil {
			continue
		}
		addTarget(pprofTarget{
			ServiceType: "router",
			Name:        peer.Name,
			Address:     peerURL,
			BaseURL:     peerURL,
		})
	}

	// Storage servers: explicit diagnostics addresses first, then gRPC+100 convention.
	r.mu.RLock()
	for _, state := range r.nodes {
		if state == nil || state.info == nil {
			continue
		}
		var diagAddr string
		var baseURL string
		if configured, ok := r.config.ServerDiagnostics[state.info.NodeId]; ok {
			baseURL, diagAddr = diagnosticsEndpoint(configured)
			if baseURL == "" {
				r.logger.Warn("skipping server pprof target: invalid explicit diagnostics config",
					"node_id", state.info.NodeId,
					"configured", configured)
				continue
			}
		} else {
			var err error
			diagAddr, err = addressWithOffset(state.info.Address, 100)
			if err != nil {
				r.logger.Warn("skipping server pprof target: cannot compute diagnostics address",
					"node_id", state.info.NodeId,
					"address", state.info.Address,
					"error", err)
				continue
			}
			baseURL = "http://" + diagAddr
		}
		addTarget(pprofTarget{
			ServiceType: "server",
			Name:        state.info.NodeId,
			Address:     diagAddr,
			BaseURL:     baseURL,
		})
	}
	r.mu.RUnlock()

	// Search service diagnostics: explicit address first, then gRPC+1 convention.
	if diagURL, diagAddress := diagnosticsEndpoint(r.config.SearchDiagnostics); diagURL != "" {
		addTarget(pprofTarget{
			ServiceType: "search",
			Name:        "search",
			Address:     diagAddress,
			BaseURL:     diagURL,
		})
	} else if searchAddr := r.getSearchAddress(); strings.TrimSpace(searchAddr) != "" {
		if diagAddr, err := addressWithOffset(searchAddr, 1); err == nil {
			addTarget(pprofTarget{
				ServiceType: "search",
				Name:        "search",
				Address:     diagAddr,
				BaseURL:     "http://" + diagAddr,
			})
		} else {
			r.logger.Warn("skipping search pprof target: cannot compute diagnostics address",
				"search_addr", searchAddr,
				"error", err)
		}
	}

	// Registry diagnostics: explicit address only.
	if diagURL, diagAddress := diagnosticsEndpoint(r.config.RegistryDiagnostics); diagURL != "" {
		addTarget(pprofTarget{
			ServiceType: "registry",
			Name:        "registry",
			Address:     diagAddress,
			BaseURL:     diagURL,
		})
	}

	// Fetcher diagnostics: explicit addresses first, then gRPC+1 convention.
	if len(r.config.FetcherDiagnostics) > 0 {
		for _, configured := range r.config.FetcherDiagnostics {
			diagURL, diagAddress := diagnosticsEndpoint(configured)
			if diagURL == "" {
				continue
			}
			addTarget(pprofTarget{
				ServiceType: "fetcher",
				Name:        diagAddress,
				Address:     diagAddress,
				BaseURL:     diagURL,
			})
		}
	} else if fetcherClient := r.getFetcherClient(); fetcherClient != nil {
		for _, fetcherAddr := range fetcherClient.AllFetchers() {
			diagAddr, err := addressWithOffset(fetcherAddr, 1)
			if err != nil {
				r.logger.Warn("skipping fetcher pprof target: cannot compute diagnostics address",
					"fetcher_addr", fetcherAddr,
					"error", err)
				continue
			}
			addTarget(pprofTarget{
				ServiceType: "fetcher",
				Name:        fetcherAddr,
				Address:     diagAddr,
				BaseURL:     "http://" + diagAddr,
			})
		}
	}

	r.logger.Info("pprof targets discovered",
		"count", len(targets),
		"service_types", pprofTargetServiceTypes(targets))

	return targets
}

func collectPprofArtifacts(parent context.Context, targets []pprofTarget, profiles []string, cpuSeconds int) (pprofCollectManifest, map[string][]byte) {
	manifest := pprofCollectManifest{
		GeneratedAt:          time.Now().UTC().Format(time.RFC3339),
		Profiles:             append([]string(nil), profiles...),
		CpuDurationSeconds:   cpuSeconds,
		RequestedTargetCount: len(targets),
		Results:              make([]pprofTargetResult, 0, len(targets)),
	}

	files := make(map[string][]byte)
	results := make([]pprofTargetResult, 0, len(targets))

	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)

	for _, target := range targets {
		target := target
		wg.Add(1)
		go func() {
			defer wg.Done()
			result := pprofTargetResult{
				ServiceType: target.ServiceType,
				Name:        target.Name,
				Address:     target.Address,
				BaseURL:     target.BaseURL,
				Profiles:    make([]pprofProfileResult, 0, len(profiles)),
			}

			for _, profile := range profiles {
				data, err := fetchPprofProfile(parent, target.BaseURL, profile, cpuSeconds)
				entry := pprofProfileResult{Profile: profile}
				if err != nil {
					entry.OK = false
					entry.Error = err.Error()
					result.Profiles = append(result.Profiles, entry)
					continue
				}

				entry.OK = true
				entry.Bytes = len(data)
				result.Profiles = append(result.Profiles, entry)

				fileName := fmt.Sprintf("%s/%s/%s.pprof", sanitizePathSegment(target.ServiceType), sanitizePathSegment(target.Name), sanitizePathSegment(profile))
				mu.Lock()
				files[fileName] = data
				mu.Unlock()
			}

			mu.Lock()
			results = append(results, result)
			mu.Unlock()
		}()
	}

	wg.Wait()
	sort.Slice(results, func(i, j int) bool {
		if results[i].ServiceType == results[j].ServiceType {
			return results[i].Name < results[j].Name
		}
		return results[i].ServiceType < results[j].ServiceType
	})
	manifest.Results = results
	return manifest, files
}

func fetchPprofProfile(parent context.Context, baseURL, profile string, cpuSeconds int) ([]byte, error) {
	path := "/debug/pprof/" + profile
	if profile == "cpu" {
		path = "/debug/pprof/profile?seconds=" + strconv.Itoa(cpuSeconds)
	}

	ctx, cancel := context.WithTimeout(parent, profileTimeout(profile, cpuSeconds))
	defer cancel()

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+path, nil)
	if err != nil {
		return nil, err
	}

	client := &http.Client{Timeout: profileTimeout(profile, cpuSeconds)}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", response.StatusCode)
	}

	data, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("empty profile")
	}
	return data, nil
}

func profileTimeout(profile string, cpuSeconds int) time.Duration {
	if profile == "cpu" {
		return time.Duration(cpuSeconds+15) * time.Second
	}
	if profile == "trace" {
		return 45 * time.Second
	}
	return 20 * time.Second
}

func normalizePprofProfiles(input []string) []string {
	allowed := map[string]bool{
		"cpu":          true,
		"heap":         true,
		"goroutine":    true,
		"allocs":       true,
		"mutex":        true,
		"block":        true,
		"threadcreate": true,
		"trace":        true,
	}
	seen := make(map[string]bool)
	profiles := make([]string, 0, len(input))
	for _, item := range input {
		profile := strings.ToLower(strings.TrimSpace(item))
		if !allowed[profile] || seen[profile] {
			continue
		}
		seen[profile] = true
		profiles = append(profiles, profile)
	}
	return profiles
}

func sanitizePathSegment(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "unknown"
	}
	trimmed = strings.ReplaceAll(trimmed, ":", "_")
	trimmed = strings.ReplaceAll(trimmed, "/", "_")
	trimmed = strings.ReplaceAll(trimmed, "\\", "_")
	trimmed = strings.ReplaceAll(trimmed, "..", "_")
	cleaned := filepath.Clean(trimmed)
	if cleaned == "." || cleaned == "" {
		return "unknown"
	}
	return cleaned
}

func pprofTargetServiceTypes(targets []pprofTarget) []string {
	seen := make(map[string]bool)
	types := make([]string, 0, 4)
	for _, t := range targets {
		if !seen[t.ServiceType] {
			seen[t.ServiceType] = true
			types = append(types, t.ServiceType)
		}
	}
	sort.Strings(types)
	return types
}

func routerBaseURLFromRequest(req *http.Request) string {
	if req == nil {
		return ""
	}
	host := strings.TrimSpace(req.Header.Get("X-Forwarded-Host"))
	if host == "" {
		host = strings.TrimSpace(req.Host)
	}
	if host == "" {
		return ""
	}
	if strings.Contains(host, ",") {
		host = strings.TrimSpace(strings.Split(host, ",")[0])
	}
	proto := strings.TrimSpace(req.Header.Get("X-Forwarded-Proto"))
	if proto == "" {
		if req.TLS != nil {
			proto = "https"
		} else {
			proto = "http"
		}
	}
	return fmt.Sprintf("%s://%s", proto, host)
}

func addressWithOffset(address string, portOffset int) (string, error) {
	host, port, err := net.SplitHostPort(strings.TrimSpace(address))
	if err != nil {
		return "", err
	}
	portNum, err := strconv.Atoi(port)
	if err != nil {
		return "", err
	}
	return net.JoinHostPort(host, strconv.Itoa(portNum+portOffset)), nil
}

func diagnosticsEndpoint(raw string) (baseURL string, address string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", ""
	}
	if strings.Contains(trimmed, "://") {
		parsed, err := url.Parse(trimmed)
		if err != nil || parsed.Host == "" {
			return "", ""
		}
		return strings.TrimRight(parsed.String(), "/"), parsed.Host
	}
	return "http://" + trimmed, trimmed
}

// fetchPeerClients fetches FUSE clients from a peer router's /api/local-clients endpoint.
// Returns nil on any error (best-effort aggregation).
func fetchPeerClients(client *http.Client, peerURL, bearerToken string) []*pb.ClientInfo {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, peerURL+"/api/local-clients", nil)
	if err != nil {
		return nil
	}
	if token := strings.TrimSpace(bearerToken); token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(request)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}

	var data pb.ListClientsResponse
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil
	}
	return data.Clients
}

// guardianClientJSON is the JSON shape for guardian client info in API responses.
type guardianClientJSON struct {
	ClientID      string `json:"client_id"`
	BaseURL       string `json:"base_url"`
	LastHeartbeat int64  `json:"last_heartbeat"`
	ConnectedSec  int64  `json:"connected_sec"`
	State         string `json:"state"`
	Router        string `json:"router"`
}

func dedupeGuardianClients(clients []guardianClientJSON) []guardianClientJSON {
	if len(clients) <= 1 {
		return clients
	}

	bestByID := make(map[string]guardianClientJSON, len(clients))
	order := make([]string, 0, len(clients))
	for _, client := range clients {
		existing, ok := bestByID[client.ClientID]
		if !ok {
			bestByID[client.ClientID] = client
			order = append(order, client.ClientID)
			continue
		}

		if client.LastHeartbeat > existing.LastHeartbeat ||
			(client.LastHeartbeat == existing.LastHeartbeat && client.State == "connected" && existing.State != "connected") {
			bestByID[client.ClientID] = client
		}
	}

	deduped := make([]guardianClientJSON, 0, len(bestByID))
	for _, clientID := range order {
		deduped = append(deduped, bestByID[clientID])
	}
	return deduped
}

// fetchPeerGuardianClients fetches guardian clients from a peer router.
func fetchPeerGuardianClients(client *http.Client, peerURL, peerName, bearerToken string) []guardianClientJSON {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, peerURL+"/api/guardian/local-clients", nil)
	if err != nil {
		return nil
	}
	if token := strings.TrimSpace(bearerToken); token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(request)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}

	var data struct {
		GuardianClients []guardianClientJSON `json:"guardian_clients"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil
	}

	for i := range data.GuardianClients {
		data.GuardianClients[i].Router = peerName
	}
	return data.GuardianClients
}

type fsEntryJSON struct {
	Name  string `json:"name"`
	IsDir bool   `json:"is_dir"`
}

type fsListResponse struct {
	Path    string        `json:"path"`
	Entries []fsEntryJSON `json:"entries"`
	Error   string        `json:"error,omitempty"`
}

func (r *Router) handleFSList(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	dirPath := req.URL.Query().Get("path")
	if dirPath == "" {
		dirPath = "/"
	}

	dirPath = filepath.Clean(dirPath)

	entries, err := os.ReadDir(dirPath)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(fsListResponse{
			Path:  dirPath,
			Error: err.Error(),
		})
		return
	}

	result := fsListResponse{
		Path:    dirPath,
		Entries: make([]fsEntryJSON, 0, len(entries)),
	}
	for _, e := range entries {
		result.Entries = append(result.Entries, fsEntryJSON{
			Name:  e.Name(),
			IsDir: e.IsDir(),
		})
	}

	sort.Slice(result.Entries, func(i, j int) bool {
		if result.Entries[i].IsDir != result.Entries[j].IsDir {
			return result.Entries[i].IsDir
		}
		return result.Entries[i].Name < result.Entries[j].Name
	})

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}
