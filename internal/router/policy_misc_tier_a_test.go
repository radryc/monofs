package router

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/pkg/authz"
	"github.com/radryc/monofs/pkg/authz/policy"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// --- access policy helpers ----------------------------------------------

func TestTierAAccessPolicyHelpers(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	// No policy: everything is visible.
	if !r.canReadDisplayPath(authz.Identity{}, "team-a") || !r.canSeePartition(authz.Identity{}, "team-a") {
		t.Fatal("expected allow-all without a policy")
	}
	if !r.canReadGuardianRepo(authz.Identity{}, "guardian-system") {
		t.Fatal("expected guardian-system allowed without a policy")
	}
	visibility := r.guardianPartitionVisibility(authz.Identity{})
	if !visibility("guardian/anything") {
		t.Fatal("expected allow-all visibility without a policy")
	}

	r.accessPolicy = newTestAccessPolicy(t, true)
	r.accessPolicy.loggedAt = map[string]time.Time{}
	reader := authz.Identity{Subject: "reader@example.com"}
	admin := authz.Identity{Subject: "admin@example.com"}
	anon := authz.Identity{}

	if r.canReadDisplayPath(reader, "doctor/file") {
		t.Fatal("reader has no monofs read grant")
	}
	if r.canReadDisplayPath(reader, "team-a/secret") {
		t.Fatal("reader must not read team-a")
	}
	if !r.canReadDisplayPath(admin, "team-a/secret") {
		t.Fatal("admin should read everything")
	}
	if r.canReadDisplayPath(reader, "atlas/v1/keys/default/key.yaml") {
		t.Fatal("reader must not read atlas managed state")
	}
	if !r.canReadDisplayPath(admin, "atlas/v1/keys/default/key.yaml") {
		t.Fatal("admin should read atlas managed state")
	}
	if r.canReadDisplayPath(anon, "doctor/file") {
		t.Fatal("anonymous must not read under enforcement")
	}

	if !r.canSeePartition(reader, "doctor") || r.canSeePartition(reader, "team-b") {
		t.Fatal("unexpected partition visibility")
	}
	if !r.canReadGuardianRepo(reader, "guardian/doctor") || r.canReadGuardianRepo(reader, "guardian-system") {
		t.Fatal("guardian repo visibility mismatch")
	}
	if !r.canReadGuardianRepo(admin, "guardian-system") {
		t.Fatal("admin should read guardian-system")
	}

	// Observe mode allows reads even when the policy denies.
	observe := NewRouter(DefaultRouterConfig(), nil)
	defer observe.Close()
	observe.accessPolicy = newTestAccessPolicy(t, false)
	observe.accessPolicy.loggedAt = map[string]time.Time{}
	if !observe.canReadDisplayPath(anon, "doctor/file") {
		t.Fatal("observe mode must allow denied reads")
	}
	// Repeated denials are rate-limited in the log.
	observe.canReadDisplayPath(reader, "team-a/x")
	observe.canReadDisplayPath(reader, "team-a/x")

	// Guardian partition visibility with a policy.
	vis := r.guardianPartitionVisibility(reader)
	if vis("guardian-system") || !vis("guardian/doctor") || vis("guardian/team-b") || !vis("plain-repo") {
		t.Fatal("unexpected guardian partition visibility under a policy")
	}
	visAdmin := r.guardianPartitionVisibility(admin)
	if !visAdmin("guardian/team-b") {
		t.Fatal("admin visibility should allow all")
	}
}

func TestTierAQueryScopeAndFilters(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	if parts, restricted := r.queryScope(context.Background(), policy.SignalLogs); restricted || parts != nil {
		t.Fatal("expected unrestricted without a policy")
	}

	r.accessPolicy = newTestAccessPolicy(t, false)
	r.accessPolicy.loggedAt = map[string]time.Time{}
	if _, restricted := r.queryScope(context.Background(), policy.SignalLogs); restricted {
		t.Fatal("observe mode must not restrict queries")
	}

	r.accessPolicy.enforce.Store(true)
	adminCtx := authz.ContextWithIdentity(context.Background(), authz.Identity{Subject: "admin@example.com"})
	if _, restricted := r.queryScope(adminCtx, policy.SignalLogs); restricted {
		t.Fatal("admin should be unrestricted")
	}
	if _, restricted := r.queryScope(context.Background(), policy.SignalMetrics); restricted {
		t.Fatal("metrics should be unrestricted")
	}
	parts, restricted := r.queryScope(context.Background(), policy.SignalLogs)
	if !restricted || len(parts) != 0 {
		t.Fatalf("anonymous scope = %v restricted=%v", parts, restricted)
	}

	// No loaded policy bundle: fail closed.
	empty := &accessPolicyState{}
	empty.enforce.Store(true)
	r.accessPolicy = empty
	if parts, restricted := r.queryScope(context.Background(), policy.SignalLogs); !restricted || len(parts) != 0 {
		t.Fatal("missing bundle should restrict to nothing")
	}

	// filterRepositoriesData honours the policy and keeps unknown ids.
	r.accessPolicy = newTestAccessPolicy(t, true)
	r.accessPolicy.loggedAt = map[string]time.Time{}
	data := &RepositoriesData{Repositories: []map[string]interface{}{
		{"repo_id": "doctor/visible"},
		{"repo_id": "team-a/hidden"},
		{"other": true},
	}, CurrentTopologyVersion: 3, AutoRefreshEnabled: true}

	anonReq := httptest.NewRequest(http.MethodGet, "/api/repositories", nil)
	filtered := r.filterRepositoriesData(anonReq, data)
	if len(filtered.Repositories) != 1 {
		t.Fatalf("anonymous filtered repos = %+v", filtered.Repositories)
	}
	if filtered.CurrentTopologyVersion != 3 {
		t.Fatal("topology version should be preserved")
	}
	if !filtered.AutoRefreshEnabled {
		t.Fatal("auto-refresh flag should be preserved")
	}

	adminReq := httptest.NewRequest(http.MethodGet, "/api/repositories", nil).WithContext(adminCtx)
	filtered = r.filterRepositoriesData(adminReq, data)
	if len(filtered.Repositories) != 3 {
		t.Fatalf("admin filtered repos = %d", len(filtered.Repositories))
	}
	if !filtered.AutoRefreshEnabled {
		t.Fatal("auto-refresh flag should survive admin filtering")
	}
	if r.filterRepositoriesData(anonReq, nil) != nil {
		t.Fatal("nil data should pass through")
	}
}

func TestTierAStartAccessPolicy(t *testing.T) {
	// No source configured: no-op.
	r := NewRouter(DefaultRouterConfig(), nil)
	r.StartAccessPolicy(context.Background())
	if r.accessPolicySnapshot() != nil {
		t.Fatal("expected no policy state without a source")
	}
	_ = r.Close()

	// File source: the compiled bundle written by newTestAccessPolicy.
	source := newTestAccessPolicy(t, true)
	compiled := source.loader.Get()
	data, err := policy.MarshalPolicy(compiled)
	if err != nil {
		t.Fatalf("marshal policy: %v", err)
	}
	path := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write policy: %v", err)
	}

	cfg := DefaultRouterConfig()
	cfg.AccessPolicyFile = path
	cfg.AccessPolicyInterval = time.Hour
	cfg.AccessEnforce = true
	cfg.AccessPolicyServeToken = "serve"
	r2 := NewRouter(cfg, nil)
	ctx, cancel := context.WithCancel(context.Background())
	r2.StartAccessPolicy(ctx)
	cancel()
	defer r2.Close()

	state := r2.accessPolicySnapshot()
	if state == nil || !state.enforce.Load() || state.serveToken != "serve" {
		t.Fatalf("unexpected policy state: %+v", state)
	}
	if state.loader.Get() == nil {
		t.Fatal("expected the policy bundle to be loaded")
	}

	// A bad file logs and leaves the bundle empty.
	cfgBad := DefaultRouterConfig()
	cfgBad.AccessPolicyFile = filepath.Join(t.TempDir(), "missing.json")
	r3 := NewRouter(cfgBad, nil)
	ctx3, cancel3 := context.WithCancel(context.Background())
	r3.StartAccessPolicy(ctx3)
	cancel3()
	defer r3.Close()
	if r3.accessPolicySnapshot() == nil {
		t.Fatal("expected a policy state even when loading fails")
	}
}

// --- ownership -----------------------------------------------------------

func TestTierASplitManagedDisplayPath(t *testing.T) {
	cases := []struct {
		full    string
		display string
		rel     string
		ok      bool
	}{
		{"guardian/doctor/.guardian/OWNERS", "guardian/doctor", ".guardian/OWNERS", true},
		{"doctor/clinic/.guardian/OWNERS", "doctor/clinic", ".guardian/OWNERS", true},
		{"guardian-system/OWNERS", "guardian-system", "OWNERS", true},
		{"guardian", "", "", false},
		{"doctor", "", "", false},
		{"github.com/acme/repo/.guardian/OWNERS", "", "", false},
		{"", "", "", false},
	}
	for _, tt := range cases {
		display, rel, ok := splitManagedDisplayPath(tt.full)
		if ok != tt.ok || display != tt.display || rel != tt.rel {
			t.Errorf("splitManagedDisplayPath(%q) = (%q,%q,%v), want (%q,%q,%v)", tt.full, display, rel, ok, tt.display, tt.rel, tt.ok)
		}
	}
}

func TestTierALoadOwners(t *testing.T) {
	nodes := startTierANodes(t, "node-a")
	cfg := DefaultRouterConfig()
	cfg.GuardianStateDir = t.TempDir()
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()
	r.initPipeline(r.logger)

	if _, err := r.RegisterClient(guardianAdminContext(), &pb.RegisterClientRequest{
		ClientId:       "guardian-cli",
		GuardianConfig: &pb.GuardianConfig{BaseUrl: "http://guardian.local", AuthToken: "secret-token"},
	}); err != nil {
		t.Fatalf("register guardian: %v", err)
	}
	source := routerOwnersSource{r: r}

	// Root, unmanaged, and malformed paths are treated as absent.
	if owners, err := source.LoadOwners(context.Background(), ""); err != nil || owners != nil {
		t.Fatalf("root owners = %v, %v", owners, err)
	}
	if owners, err := source.LoadOwners(context.Background(), "github.com/acme/repo"); err != nil || owners != nil {
		t.Fatalf("unmanaged owners = %v, %v", owners, err)
	}

	// Missing OWNERS file -> nil, nil.
	if owners, err := source.LoadOwners(context.Background(), "guardian/doctor"); err != nil || owners != nil {
		t.Fatalf("missing owners = %v, %v", owners, err)
	}

	// Write an OWNERS file and read it back.
	if _, err := r.UpsertGuardianPaths(context.Background(), &pb.UpsertGuardianPathsRequest{
		GuardianToken: "secret-token",
		Writes: []*pb.GuardianPathWrite{{
			LogicalPath: "/partitions/doctor/.guardian/OWNERS",
			Content:     []byte("version: 1\nmaintainers:\n  - alice@example.com\n"),
		}},
	}); err != nil {
		t.Fatalf("upsert owners: %v", err)
	}
	owners, err := source.LoadOwners(context.Background(), "guardian/doctor")
	if err != nil {
		t.Fatalf("LoadOwners: %v", err)
	}
	if owners == nil {
		t.Fatal("expected parsed OWNERS")
	}

	// Invalid content surfaces a parse error.
	if _, err := r.UpsertGuardianPaths(context.Background(), &pb.UpsertGuardianPathsRequest{
		GuardianToken: "secret-token",
		Writes: []*pb.GuardianPathWrite{{
			LogicalPath: "/partitions/doctor2/.guardian/OWNERS",
			Content:     []byte("version: 1\nmaintainers: [unclosed\n"),
		}},
	}); err != nil {
		t.Fatalf("upsert bad owners: %v", err)
	}
	if _, err := source.LoadOwners(context.Background(), "guardian/doctor2"); err == nil {
		t.Fatal("expected parse error for invalid OWNERS")
	}
}

// --- aggregate telemetry -------------------------------------------------

func TestTierAAggregateTelemetry(t *testing.T) {
	cfg := DefaultRouterConfig()
	cfg.RequireSQLPolicy = false
	nodes := startTierANodes(t, "node-a", "node-b")
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()

	if _, err := r.AggregateTelemetry(context.Background(), &pb.AggregateTelemetryRequest{Signal: "bogus"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("bad signal error = %v", err)
	}
	if _, err := r.AggregateTelemetry(context.Background(), &pb.AggregateTelemetryRequest{
		Signal:     "logs",
		Aggregates: []*pb.AggregateSpec{{Op: pb.AggregateOp_AGGREGATE_OP_SUM}},
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("bad spec error = %v", err)
	}

	nodes[0].aggregateJSON = `[{"group":{"svc":"a"},"values":{"count":2,"max_lat":10}}]`
	nodes[1].aggregateJSON = `[{"group":{"svc":"a"},"values":{"count":3,"max_lat":20}},{"group":{"svc":"b"},"values":{"count":1,"max_lat":5}}]`

	resp, err := r.AggregateTelemetry(context.Background(), &pb.AggregateTelemetryRequest{
		Signal:  "logs",
		GroupBy: []string{"svc"},
		Limit:   10,
		Aggregates: []*pb.AggregateSpec{
			{Op: pb.AggregateOp_AGGREGATE_OP_COUNT},
			{Op: pb.AggregateOp_AGGREGATE_OP_MAX, Field: "lat", Alias: "max_lat"},
		},
	})
	if err != nil {
		t.Fatalf("AggregateTelemetry: %v", err)
	}
	var rows []struct {
		Group  map[string]string      `json:"group"`
		Values map[string]interface{} `json:"values"`
	}
	if err := json.Unmarshal([]byte(resp.GetRowsJson()), &rows); err != nil {
		t.Fatalf("decode rows: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %+v", rows)
	}
	if rows[0].Group["svc"] != "a" || rows[0].Values["count"] != float64(5) {
		t.Fatalf("merged row = %+v", rows[0])
	}

	// Limit truncates the merged groups.
	resp, err = r.AggregateTelemetry(context.Background(), &pb.AggregateTelemetryRequest{
		Signal:  "logs",
		GroupBy: []string{"svc"},
		Limit:   1,
		Aggregates: []*pb.AggregateSpec{
			{Op: pb.AggregateOp_AGGREGATE_OP_COUNT},
		},
	})
	if err != nil {
		t.Fatalf("limited aggregate: %v", err)
	}
	if err := json.Unmarshal([]byte(resp.GetRowsJson()), &rows); err != nil {
		t.Fatalf("decode limited rows: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("limited rows = %+v", rows)
	}

	// Shard failures and malformed shard payloads surface as gRPC errors.
	nodes[0].failWith("AggregateTelemetry", errors.New("boom"))
	if _, err := r.AggregateTelemetry(context.Background(), &pb.AggregateTelemetryRequest{Signal: "logs"}); status.Code(err) != codes.Unavailable {
		t.Fatalf("shard failure = %v", err)
	}
	nodes[0].fail = map[string]error{}
	nodes[0].aggregateJSON = "not json"
	if _, err := r.AggregateTelemetry(context.Background(), &pb.AggregateTelemetryRequest{Signal: "logs"}); status.Code(err) != codes.Internal {
		t.Fatalf("bad rows = %v", err)
	}

	// No healthy nodes.
	r.mu.Lock()
	for _, state := range r.nodes {
		state.info.Healthy = false
	}
	r.mu.Unlock()
	if _, err := r.AggregateTelemetry(context.Background(), &pb.AggregateTelemetryRequest{Signal: "logs"}); status.Code(err) != codes.Unavailable {
		t.Fatalf("no nodes = %v", err)
	}
}

// --- pipeline result events ---------------------------------------------

func TestTierAHandlePipelineResultEvent(t *testing.T) {
	cfg := DefaultRouterConfig()
	cfg.GuardianStateDir = t.TempDir()
	r := NewRouter(cfg, nil)
	defer r.Close()
	r.initPipeline(r.logger)

	logger := r.logger
	marker := pipelineQueuesPrefix + "/run-1" + pipelineResultsMarker

	r.handlePipelineResultEvent(nil, logger)
	r.handlePipelineResultEvent(&pb.GuardianChangeEvent{Type: pb.ChangeType_DELETED, LogicalPath: marker}, logger)
	r.handlePipelineResultEvent(&pb.GuardianChangeEvent{Type: pb.ChangeType_ADDED, LogicalPath: "/other/path"}, logger)
	r.handlePipelineResultEvent(&pb.GuardianChangeEvent{
		Type:          pb.ChangeType_ADDED,
		LogicalPath:   marker,
		InlineContent: []byte("not json"),
	}, logger)
	r.handlePipelineResultEvent(&pb.GuardianChangeEvent{
		Type:          pb.ChangeType_MODIFIED,
		LogicalPath:   marker,
		InlineContent: []byte(`{"run_id":"","job_name":""}`),
	}, logger)
	r.handlePipelineResultEvent(&pb.GuardianChangeEvent{
		Type:          pb.ChangeType_MODIFIED,
		LogicalPath:   marker,
		InlineContent: []byte(`{"run_id":"run-1","job_name":"build","state":"succeeded"}`),
	}, logger)
	// No inline content and no readable KVS object.
	r.handlePipelineResultEvent(&pb.GuardianChangeEvent{Type: pb.ChangeType_ADDED, LogicalPath: marker}, logger)
}

// --- native namespace ----------------------------------------------------

func TestTierANativeLookupAndGetAttr(t *testing.T) {
	nodes := startTierANodes(t, "node-a", "node-b")
	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	path := "github.com/acme/repo/file.txt"

	// No nodes.
	empty := NewRouter(DefaultRouterConfig(), nil)
	defer empty.Close()
	if _, _, err := empty.NativeLookup(context.Background(), path); err == nil {
		t.Fatal("expected no-nodes lookup error")
	}
	if _, _, err := empty.NativeGetAttr(context.Background(), path); err == nil {
		t.Fatal("expected no-nodes getattr error")
	}

	// Found on the first ranked target.
	nodes[0].lookup[path] = &pb.LookupResponse{Found: true, Ino: 7}
	nodes[0].attrs[path] = &pb.GetAttrResponse{Found: true, Ino: 7}

	resp, gen, err := r.NativeLookup(context.Background(), path)
	if err != nil || !resp.GetFound() || gen == 0 {
		t.Fatalf("lookup: resp=%+v gen=%d err=%v", resp, gen, err)
	}
	attr, _, err := r.NativeGetAttr(context.Background(), path)
	if err != nil || !attr.GetFound() {
		t.Fatalf("getattr: resp=%+v err=%v", attr, err)
	}

	// Found on a fallback target after the ranked target says not found.
	nodes[0].lookup = map[string]*pb.LookupResponse{}
	nodes[1].lookup[path] = &pb.LookupResponse{Found: true, Ino: 9}
	nodes[0].attrs = map[string]*pb.GetAttrResponse{}
	nodes[1].attrs[path] = &pb.GetAttrResponse{Found: true, Ino: 9}
	if resp, _, err := r.NativeLookup(context.Background(), path); err != nil || !resp.GetFound() {
		t.Fatalf("fallback lookup: %+v %v", resp, err)
	}
	if attr, _, err := r.NativeGetAttr(context.Background(), path); err != nil || !attr.GetFound() {
		t.Fatalf("fallback getattr: %+v %v", attr, err)
	}

	// Every replica answers "not found".
	nodes[0].lookup = map[string]*pb.LookupResponse{}
	nodes[1].lookup = map[string]*pb.LookupResponse{}
	nodes[0].attrs = map[string]*pb.GetAttrResponse{}
	nodes[1].attrs = map[string]*pb.GetAttrResponse{}
	if resp, _, err := r.NativeLookup(context.Background(), path); err != nil || resp.GetFound() {
		t.Fatalf("not-found lookup: %+v %v", resp, err)
	}
	if attr, _, err := r.NativeGetAttr(context.Background(), path); err != nil || attr.GetFound() {
		t.Fatalf("not-found getattr: %+v %v", attr, err)
	}

	// RPC errors: the last error is returned when routing fallbacks fail too.
	nodes[0].failWith("Lookup", errors.New("boom-a"))
	nodes[1].failWith("Lookup", errors.New("boom-b"))
	nodes[0].failWith("GetAttr", errors.New("boom-a"))
	nodes[1].failWith("GetAttr", errors.New("boom-b"))
	if _, _, err := r.NativeLookup(context.Background(), path); err == nil {
		t.Fatal("expected lookup RPC error")
	}
	if _, _, err := r.NativeGetAttr(context.Background(), path); err == nil {
		t.Fatal("expected getattr RPC error")
	}

	// Cancelled context short-circuits.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := r.NativeLookup(ctx, path); err == nil {
		t.Fatal("expected cancelled context error")
	}
}

func TestTierANativeRouteTargets(t *testing.T) {
	nodes := startTierANodes(t, "node-a", "node-b")
	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	// Invalid path (no display/file split).
	if got := r.nativeRouteTargets(context.Background(), "no-slashes"); len(got) != 0 {
		t.Fatalf("expected no targets for invalid path, got %d", len(got))
	}

	// Unknown repository.
	if got := r.nativeRouteTargets(context.Background(), "github.com/acme/missing/file.txt"); len(got) != 0 {
		t.Fatalf("expected no targets for unknown repo, got %d", len(got))
	}

	// Known repository routes to the file's primary plus fallbacks.
	path := "github.com/acme/repo/file.txt"
	storageID := tierAStorageID("github.com/acme/repo")
	r.ingestedRepos[storageID] = &ingestedRepo{
		repoID:          "github.com/acme/repo",
		topologyVersion: r.version.Load(),
		rebalanceState:  RebalanceStateStable,
	}
	targets := r.nativeRouteTargets(context.Background(), path)
	if len(targets) == 0 {
		t.Fatal("expected route targets for a known repo")
	}
	seen := map[string]bool{}
	for _, target := range targets {
		if seen[target.id] {
			t.Fatalf("duplicate target %q", target.id)
		}
		seen[target.id] = true
	}
}

// --- client lifecycle ----------------------------------------------------

func TestTierARegisterClientBranches(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	resp, err := r.RegisterClient(context.Background(), &pb.RegisterClientRequest{})
	if err != nil || resp.GetSuccess() {
		t.Fatalf("empty client: resp=%+v err=%v", resp, err)
	}

	if _, err := r.RegisterClient(context.Background(), &pb.RegisterClientRequest{ClientId: "c1"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("anonymous registration error = %v", err)
	}

	admin := guardianAdminContext()
	resp, err = r.RegisterClient(admin, &pb.RegisterClientRequest{ClientId: "c1", Hostname: "host", MountPoint: "/mnt"})
	if err != nil || !resp.GetSuccess() || resp.GetMessage() != "registered" {
		t.Fatalf("register: %+v %v", resp, err)
	}
	// Reconnection updates the existing entry.
	resp, err = r.RegisterClient(admin, &pb.RegisterClientRequest{ClientId: "c1", Hostname: "host2", MountPoint: "/mnt2"})
	if err != nil || resp.GetMessage() != "reconnected" {
		t.Fatalf("reconnect: %+v %v", resp, err)
	}

	// guardian-* clients require guardian config.
	resp, err = r.RegisterClient(admin, &pb.RegisterClientRequest{ClientId: "guardian-x"})
	if err != nil || resp.GetSuccess() {
		t.Fatalf("guardian without config: %+v %v", resp, err)
	}
	resp, err = r.RegisterClient(admin, &pb.RegisterClientRequest{
		ClientId:       "guardian-x",
		GuardianConfig: &pb.GuardianConfig{},
	})
	if err != nil || resp.GetSuccess() {
		t.Fatalf("guardian without token: %+v %v", resp, err)
	}
	resp, err = r.RegisterClient(admin, &pb.RegisterClientRequest{
		ClientId:       "guardian-x",
		GuardianConfig: &pb.GuardianConfig{AuthToken: "token", BaseUrl: "http://guardian", DisplayName: "Guardian"},
	})
	if err != nil || !resp.GetSuccess() {
		t.Fatalf("guardian registration: %+v %v", resp, err)
	}

	// Non-admin callers may not assert the control-plane principal.
	user := authz.ContextWithIdentity(context.Background(), authz.Identity{Subject: "user@example.com"})
	if _, err := r.RegisterClient(user, &pb.RegisterClientRequest{
		ClientId:       "guardian-y",
		GuardianConfig: &pb.GuardianConfig{AuthToken: "t", PrincipalId: GuardianControlPlanePrincipalID},
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("control-plane assertion error = %v", err)
	}

	// ListClients reflects connected/stale state.
	clients, err := r.ListClients(context.Background(), &pb.ListClientsRequest{})
	if err != nil {
		t.Fatalf("ListClients: %v", err)
	}
	if len(clients.GetClients()) != 2 {
		t.Fatalf("clients = %d, want 2", len(clients.GetClients()))
	}
	r.clientsMu.Lock()
	r.clients["c1"].info.LastHeartbeat = time.Now().Add(-2 * time.Minute).Unix()
	r.clientsMu.Unlock()
	clients, _ = r.ListClients(context.Background(), &pb.ListClientsRequest{})
	for _, client := range clients.GetClients() {
		if client.GetClientId() == "c1" && client.GetState() != pb.ClientState_CLIENT_STALE {
			t.Fatalf("c1 state = %v, want STALE", client.GetState())
		}
	}
}

func TestTierAGetClusterInfo(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()
	r.RegisterNodeWithExternalAddr("node-a", "10.0.0.1:9000", "localhost:9000", 100)
	r.RegisterNodeWithExternalAddr("node-b", "10.0.0.2:9000", "", 50)
	r.mu.Lock()
	r.nodes["node-b"].status = NodeSyncing
	r.nodes["node-c"] = &nodeState{info: &pb.NodeInfo{NodeId: "node-c", Address: "10.0.0.3:9000", Healthy: false}, status: NodeActive}
	r.mu.Unlock()

	info, err := r.GetClusterInfo(context.Background(), &pb.ClusterInfoRequest{})
	if err != nil {
		t.Fatalf("GetClusterInfo: %v", err)
	}
	if len(info.GetNodes()) != 3 || info.GetVersion() == 0 {
		t.Fatalf("cluster info = %+v", info)
	}
}

func TestTierAAuthenticateGuardian(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	if _, ok := r.authenticateGuardianToken("nope"); ok {
		t.Fatal("expected unknown token rejection")
	}
	if _, ok := r.authenticateGuardianMutation("nope", nil); ok {
		t.Fatal("expected unknown mutation token rejection")
	}

	if _, err := r.RegisterClient(guardianAdminContext(), &pb.RegisterClientRequest{
		ClientId:       "guardian-cli",
		GuardianConfig: &pb.GuardianConfig{AuthToken: "secret", BaseUrl: "http://guardian"},
	}); err != nil {
		t.Fatalf("register guardian: %v", err)
	}
	if principal, ok := r.authenticateGuardianToken("secret"); !ok || principal.PrincipalID == "" {
		t.Fatalf("authenticate token = %+v %v", principal, ok)
	}
	if _, ok := r.authenticateGuardianMutation("secret", &pb.GuardianMutationContext{Reason: "test"}); !ok {
		t.Fatal("expected mutation token to authenticate")
	}
	// A requested principal that does not match the token is rejected.
	if _, ok := r.authenticateGuardianMutation("secret", &pb.GuardianMutationContext{PrincipalId: "someone-else"}); ok {
		t.Fatal("expected mismatched principal rejection")
	}
}
