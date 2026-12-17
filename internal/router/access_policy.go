package router

import (
	"context"
	"crypto/subtle"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/pkg/authz"
	"github.com/radryc/monofs/pkg/authz/policy"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// accessPolicyState holds the router's compiled access policy. It is nil when
// the feature is disabled, in which case every access helper returns allow and
// behavior is identical to a cluster without access policies.
type accessPolicyState struct {
	loader     *policy.Loader
	enforce    atomic.Bool
	serveToken string

	mu       sync.Mutex
	loggedAt map[string]time.Time
}

// StartAccessPolicy starts the policy loader when configured. Safe to call
// unconditionally; it is a no-op when neither --access-policy-url nor
// --access-policy-file is set.
func (r *Router) StartAccessPolicy(ctx context.Context) {
	r.mu.RLock()
	cfg := r.config
	r.mu.RUnlock()

	url := strings.TrimSpace(cfg.AccessPolicyURL)
	file := strings.TrimSpace(cfg.AccessPolicyFile)
	if url == "" && file == "" {
		return
	}
	var source policy.Source
	if url != "" {
		source = policy.HTTPSource{URL: url, Token: strings.TrimSpace(cfg.AccessPolicyToken)}
	} else {
		source = policy.FileSource{Path: file}
	}
	logf := func(format string, args ...any) {
		r.logger.Info(fmt.Sprintf(format, args...))
	}
	state := &accessPolicyState{
		loader:     policy.NewLoader(source, cfg.AccessPolicyInterval, logf),
		serveToken: strings.TrimSpace(cfg.AccessPolicyServeToken),
		loggedAt:   map[string]time.Time{},
	}
	state.enforce.Store(cfg.AccessEnforce)
	r.accessPolicyMu.Lock()
	r.accessPolicy = state
	r.accessPolicyMu.Unlock()

	if err := state.loader.Refresh(ctx); err != nil {
		logf("access policy initial load failed: %v", err)
	}
	go state.loader.Run(ctx)
	r.logger.Info("access policy enabled",
		"source", source.Describe(),
		"enforce", cfg.AccessEnforce,
		"serve_token", state.serveToken != "")
}

func (r *Router) accessPolicySnapshot() *accessPolicyState {
	r.accessPolicyMu.RLock()
	defer r.accessPolicyMu.RUnlock()
	return r.accessPolicy
}

func (r *Router) policyInstance() *policy.Policy {
	st := r.accessPolicySnapshot()
	if st == nil {
		return nil
	}
	return st.loader.Get()
}

// accessAdmin reports whether the identity bypasses policy filtering.
func (r *Router) accessAdmin(id authz.Identity) bool {
	if id.Subject == "break-glass-admin" || id.ClientID == "break-glass-admin" || r.isBreakGlassAdmin(id) {
		return true
	}
	if r != nil {
		for _, group := range r.config.AdminGroups {
			if id.HasGroup(group) {
				return true
			}
		}
	}
	p := r.policyInstance()
	return p != nil && p.IsAdmin(id)
}

// isAdminOnlyManagedDisplayPath reports whether a managed system namespace is
// restricted to administrators regardless of repository path grants.
func isAdminOnlyManagedDisplayPath(displayPath string) bool {
	displayPath = strings.Trim(displayPath, "/")
	return displayPath == "guardian-system" || displayPath == "atlas"
}

func (r *Router) canReadAdminOnlyManagedPath(id authz.Identity, displayPath string) bool {
	st := r.accessPolicySnapshot()
	if st == nil {
		return true
	}
	return r.accessAdmin(id)
}

// canReadDisplayPath decides whether the identity may read a repository
// display path (and therefore its files in the UI/API).
func (r *Router) canReadDisplayPath(id authz.Identity, displayPath string) bool {
	if isAdminOnlyManagedDisplayPath(displayPath) {
		return r.canReadAdminOnlyManagedPath(id, displayPath)
	}
	st := r.accessPolicySnapshot()
	if st == nil {
		if r == nil || !r.config.OIDCEnabled {
			return true
		}
		return r.accessAdmin(id)
	}
	if r.accessAdmin(id) {
		return true
	}
	allowed := false
	if p := st.loader.Get(); p != nil {
		allowed = p.CanReadPath(id, displayPath)
	}
	if !allowed {
		r.logAccessDenied(st, id, "monofs", displayPath)
	}
	if st.enforce.Load() {
		return allowed
	}
	return true
}

// canSeePartition decides whether the identity may see a Guardian partition.
func (r *Router) canSeePartition(id authz.Identity, partition string) bool {
	st := r.accessPolicySnapshot()
	if st == nil {
		if r == nil || !r.config.OIDCEnabled {
			return true
		}
		return r.accessAdmin(id)
	}
	if r.accessAdmin(id) {
		return true
	}
	allowed := false
	if p := st.loader.Get(); p != nil {
		allowed = p.CanSeePartition(id, partition)
	}
	if !allowed {
		r.logAccessDenied(st, id, "partitions", partition)
	}
	if st.enforce.Load() {
		return allowed
	}
	return true
}

// canReadGuardianRepo routes guardian namespace display paths through the
// partition scope, keeping guardian-system admin-only.
func (r *Router) canReadGuardianRepo(id authz.Identity, displayPath string) bool {
	if isAdminOnlyManagedDisplayPath(displayPath) {
		return r.canReadAdminOnlyManagedPath(id, displayPath)
	}
	if partition, ok := strings.CutPrefix(displayPath, "guardian/"); ok {
		return r.canSeePartition(id, partition)
	}
	return r.canReadDisplayPath(id, displayPath)
}

// guardianPartitionVisibility returns a request-scoped predicate for Guardian
// partition names. It evaluates the policy and grant matching once, then
// answers each partition in O(1).
func (r *Router) guardianPartitionVisibility(id authz.Identity) func(displayPath string) bool {
	st := r.accessPolicySnapshot()
	if st == nil {
		return func(string) bool { return true }
	}
	if r.accessAdmin(id) {
		return func(string) bool { return true }
	}
	visibility := policy.PartitionVisibility{}
	if p := st.loader.Get(); p != nil {
		visibility = p.PartitionVisibility(id)
	}
	return func(displayPath string) bool {
		if displayPath == "guardian-system" {
			return false
		}
		partition, ok := strings.CutPrefix(displayPath, "guardian/")
		if !ok {
			return true
		}
		allowed := visibility.CanSee(partition)
		if st.enforce.Load() {
			return allowed
		}
		return true
	}
}

func (r *Router) logAccessDenied(st *accessPolicyState, id authz.Identity, scope, target string) {
	if st == nil {
		return
	}
	key := scope + "|" + target + "|" + id.PrincipalID()
	st.mu.Lock()
	if st.loggedAt == nil {
		st.loggedAt = make(map[string]time.Time)
	}
	now := time.Now()
	if last, ok := st.loggedAt[key]; ok && now.Sub(last) < time.Minute {
		st.mu.Unlock()
		return
	}
	st.loggedAt[key] = now
	st.mu.Unlock()
	mode := "observe"
	if st.enforce.Load() {
		mode = "enforce"
	}
	r.logger.Info("access policy decision",
		"mode", mode,
		"principal", id.PrincipalID(),
		"scope", scope,
		"target", target,
		"allowed", false)
}

// handleAccessPolicy serves the compiled access policy bundle to internal
// consumers (storage nodes, search service, Doctor).
func (r *Router) handleAccessPolicy(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	st := r.accessPolicySnapshot()
	if st == nil {
		http.Error(w, "access policy is not enabled on this router", http.StatusNotFound)
		return
	}
	if st.serveToken != "" {
		token := strings.TrimSpace(strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer "))
		if alt := strings.TrimSpace(req.Header.Get("X-Monofs-Access-Token")); alt != "" {
			token = alt
		}
		if subtle.ConstantTimeCompare([]byte(token), []byte(st.serveToken)) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}
	p := st.loader.Get()
	if p == nil {
		http.Error(w, "access policy not loaded yet", http.StatusServiceUnavailable)
		return
	}
	version := p.Version()
	w.Header().Set("ETag", strconv.Quote(version))
	w.Header().Set("X-Policy-Version", version)
	w.Header().Set("Cache-Control", "no-store")
	if match := req.Header.Get("If-None-Match"); match != "" && strings.Contains(match, version) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	data, err := policy.MarshalPolicy(p)
	if err != nil {
		http.Error(w, "failed to marshal access policy", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}

// filterRepositoriesData returns a copy of the repository list containing only
// repositories the caller may read. The cached payload is never mutated.
func (r *Router) filterRepositoriesData(req *http.Request, data *RepositoriesData) *RepositoriesData {
	if data == nil || r.accessPolicySnapshot() == nil {
		return data
	}
	id, _ := authz.IdentityFromContext(req.Context())
	out := &RepositoriesData{
		CurrentTopologyVersion: data.CurrentTopologyVersion,
		AutoRefreshEnabled:     data.AutoRefreshEnabled,
		Repositories:           make([]map[string]interface{}, 0, len(data.Repositories)),
	}
	for _, repo := range data.Repositories {
		repoID, _ := repo["repo_id"].(string)
		if repoID == "" {
			out.Repositories = append(out.Repositories, repo)
			continue
		}
		var visible bool
		if strings.HasPrefix(repoID, "guardian/") || repoID == "guardian-system" || repoID == "atlas" {
			visible = r.canReadGuardianRepo(id, repoID)
		} else {
			visible = r.canReadDisplayPath(id, repoID)
		}
		if visible {
			out.Repositories = append(out.Repositories, repo)
		}
	}
	return out
}

// canReadWorkspaceJob reports whether the identity may see a workspace sync
// job, based on the display paths of the repositories it touched.
func (r *Router) canReadWorkspaceJob(id authz.Identity, displayPaths []string) bool {
	if r.accessPolicySnapshot() == nil {
		return true
	}
	if len(displayPaths) == 0 {
		return r.accessAdmin(id)
	}
	for _, displayPath := range displayPaths {
		if strings.HasPrefix(displayPath, "guardian/") || displayPath == "guardian-system" || displayPath == "atlas" {
			if r.canReadGuardianRepo(id, displayPath) {
				return true
			}
			continue
		}
		if r.canReadDisplayPath(id, displayPath) {
			return true
		}
	}
	return false
}

// filterWorkspaceJobs returns a copy of the job list containing only jobs the
// caller may see.
func (r *Router) filterWorkspaceJobs(req *http.Request, resp *pb.ListWorkspaceSyncJobsResponse) *pb.ListWorkspaceSyncJobsResponse {
	if resp == nil || r.accessPolicySnapshot() == nil {
		return resp
	}
	id, _ := authz.IdentityFromContext(req.Context())
	if r.accessAdmin(id) {
		return resp
	}
	out := &pb.ListWorkspaceSyncJobsResponse{
		Jobs: make([]*pb.WorkspaceSyncJob, 0, len(resp.Jobs)),
	}
	for _, job := range resp.Jobs {
		paths := make([]string, 0, len(job.Repositories))
		for _, repo := range job.Repositories {
			paths = append(paths, repo.DisplayPath)
		}
		if r.canReadWorkspaceJob(id, paths) {
			out.Jobs = append(out.Jobs, job)
		}
	}
	return out
}

// queryScope resolves the caller's visible partitions for a telemetry query.
// The second result reports whether the query is restricted. Metrics are
// always visible under the Strata policy and return unrestricted.
func (r *Router) queryScope(ctx context.Context, signal policy.Signal) ([]string, bool) {
	st := r.accessPolicySnapshot()
	if st == nil || !st.enforce.Load() {
		return nil, false
	}
	p := st.loader.Get()
	if p == nil {
		return []string{}, true
	}
	id, _ := authz.IdentityFromContext(ctx)
	if p.IsAdmin(id) {
		return nil, false
	}
	if signal == policy.SignalMetrics {
		return nil, false
	}
	names, all := p.VisiblePartitions(id)
	if all {
		return nil, false
	}
	return names, true
}

// querySQLScope computes the partition scope for telemetry SQL. Unlike
// queryScope (which follows observe mode), SQL always needs a loaded policy:
// it is a read surface that can aggregate across every shard, so it fails
// closed when the policy is missing. Admins bypass filtering; metrics keep the
// existing policy behavior.
func (r *Router) querySQLScope(ctx context.Context, signal policy.Signal, requested []string, requestedSet bool) ([]string, bool, error) {
	st := r.accessPolicySnapshot()
	id, _ := authz.IdentityFromContext(ctx)
	if r.accessAdmin(id) {
		parts, restricted := mergeSQLScope(nil, false, requested, requestedSet)
		return parts, restricted, nil
	}
	if st == nil {
		if !r.config.RequireSQLPolicy {
			parts, restricted := mergeSQLScope(nil, false, requested, requestedSet)
			return parts, restricted, nil
		}
		return nil, false, status.Error(codes.PermissionDenied, "telemetry SQL requires an access policy")
	}
	p := st.loader.Get()
	if p == nil {
		if !r.config.RequireSQLPolicy {
			parts, restricted := mergeSQLScope(nil, false, requested, requestedSet)
			return parts, restricted, nil
		}
		return nil, false, status.Error(codes.PermissionDenied, "access policy is not available")
	}
	names, all := p.VisiblePartitions(id)
	if all && p.CanReadSQL(id, "*") {
		parts, restricted := mergeSQLScope(nil, false, requested, requestedSet)
		return parts, restricted, nil
	}
	out := make([]string, 0, len(names))
	for _, name := range names {
		if p.CanReadSQL(id, name) {
			out = append(out, name)
		}
	}
	parts, restricted := mergeSQLScope(out, true, requested, requestedSet)
	return parts, restricted, nil
}

func mergeSQLScope(routerParts []string, routerRestricted bool, requested []string, requestedSet bool) ([]string, bool) {
	if routerRestricted {
		if requestedSet {
			return intersectPartitions(requested, routerParts), true
		}
		return routerParts, true
	}
	if requestedSet {
		return requested, true
	}
	return nil, false
}

// AccessEnforce reports whether access-policy enforcement is active. It is
// false when no policy source is configured or the policy is in observe mode.
func (r *Router) AccessEnforce() bool {
	st := r.accessPolicySnapshot()
	return st != nil && st.enforce.Load()
}

// SetAccessEnforce toggles enforcement at runtime. It is a no-op when no policy
// source is configured.
func (r *Router) SetAccessEnforce(enforce bool) {
	st := r.accessPolicySnapshot()
	if st == nil {
		return
	}
	r.accessPolicyMu.Lock()
	st.enforce.Store(enforce)
	r.accessPolicyMu.Unlock()
}
