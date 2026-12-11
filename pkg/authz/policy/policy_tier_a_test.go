package policy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/radryc/monofs/pkg/authz"
)

func tierAPolicy() *Policy {
	return New(Bundle{
		FormatVersion: FormatVersion,
		Version:       "v1",
		Defaults:      Defaults{Partitions: false, Logs: false, Traces: false, SQL: false, MonoFS: false, Audit: false},
		Grants: []Grant{
			{User: "alice@example.com", Partitions: []string{"p1"}, Logs: []string{"p1"}, Traces: []string{"p1"}, SQL: []string{"p1"}, MonoFS: []string{"alice/*"}, Audit: []string{"*"}, Role: "maintainer", Backends: []string{"omni"}},
			{Group: "ops", Partitions: []string{"*"}, Logs: []string{"*"}, Backends: []string{}},
			{Client: "svc", Partitions: []string{"p2"}, Deny: []string{ScopeLogs}},
			{User: "carol", Partitions: []string{"p2"}, Shards: &ShardSelector{
				Include: []AttributeMatcher{{Attributes: map[string]string{"region": "us-east-1"}}},
				Exclude: []AttributeMatcher{{Attributes: map[string]string{"role": "secret"}}},
			}},
			{Role: string(authz.RoleAdmin), Partitions: []string{"*"}, User: "root"},
		},
	})
}

func TestTierA_DefaultsAllows(t *testing.T) {
	d := Defaults{Partitions: true, Logs: true, Traces: true, Metrics: true, SQL: true, MonoFS: true, Audit: true}
	for _, scope := range AllScopes {
		if !d.allows(scope) {
			t.Errorf("allows(%q) = false", scope)
		}
	}
	if (Defaults{}).allows("bogus") {
		t.Fatal("unknown scope should be false")
	}
	if (Defaults{}).allows(ScopePartitions) {
		t.Fatal("zero defaults should be false")
	}
}

func TestTierA_ShardSelector(t *testing.T) {
	var nilSel *ShardSelector
	if !nilSel.Permits(map[string]string{"a": "b"}) {
		t.Fatal("nil selector should permit")
	}
	if nilSel.Excludes(map[string]string{"a": "b"}) {
		t.Fatal("nil selector should not exclude")
	}

	sel := &ShardSelector{
		Include: []AttributeMatcher{
			{Attributes: map[string]string{"region": "us-east-1"}},
			{Attributes: map[string]string{"region": "eu-west-1"}},
		},
		Exclude: []AttributeMatcher{{Attributes: map[string]string{"role": "secret"}}},
	}
	if !sel.Permits(map[string]string{"region": "eu-west-1"}) {
		t.Fatal("included region should permit")
	}
	if sel.Permits(map[string]string{"region": "ap-south-1"}) {
		t.Fatal("unlisted region should not permit")
	}
	if sel.Permits(map[string]string{"region": "us-east-1", "role": "secret"}) {
		t.Fatal("excluded shard should not permit")
	}
	if !sel.Excludes(map[string]string{"role": "secret"}) {
		t.Fatal("Excludes should report an exclusion")
	}
	if sel.Excludes(map[string]string{"role": "public"}) {
		t.Fatal("Excludes should not report a non-match")
	}
	// An empty matcher matches everything.
	empty := &ShardSelector{Include: []AttributeMatcher{{}}}
	if !empty.Permits(nil) {
		t.Fatal("empty matcher should match")
	}
}

func TestTierA_PolicyAccessors(t *testing.T) {
	var nilPolicy *Policy
	if nilPolicy.Version() != "" || nilPolicy.Defaults() != (Defaults{}) || nilPolicy.AWSBindings() != nil {
		t.Fatal("nil policy accessors should return zero values")
	}
	if !reflect.DeepEqual(nilPolicy.Bundle(), Bundle{}) {
		t.Fatal("nil policy Bundle should be zero")
	}

	p := tierAPolicy()
	if p.Version() != "v1" {
		t.Fatalf("Version = %q", p.Version())
	}
	bindings := New(Bundle{AWSBindings: []AWSBinding{{Partition: "p", Account: "a", Region: "r"}}}).AWSBindings()
	if len(bindings) != 1 {
		t.Fatalf("AWSBindings = %+v", bindings)
	}

	alice := authz.Identity{Subject: "alice@example.com"}
	if !p.CanSeePartition(alice, "p1") {
		t.Fatal("alice should see p1")
	}
	if p.CanSeePartition(alice, "p2") {
		t.Fatal("alice should not see p2")
	}
	if !p.CanReadSignal(alice, "p1", SignalMetrics) {
		t.Fatal("metrics are always visible")
	}
	if !p.CanReadSignal(alice, "p1", SignalLogs) {
		t.Fatal("alice should read p1 logs")
	}
	if p.CanReadSignal(alice, "p2", SignalLogs) {
		t.Fatal("alice should not read p2 logs")
	}
	if p.CanReadSignal(alice, "p1", Signal("unknown")) {
		t.Fatal("unknown signal should be denied")
	}
	if !p.CanReadSQL(alice, "p1") || p.CanReadSQL(alice, "p2") {
		t.Fatal("SQL access mismatch")
	}
	if !p.CanReadAudit(alice) {
		t.Fatal("alice should read audit")
	}
	if p.CanReadAudit(authz.Identity{Subject: "nobody"}) {
		t.Fatal("unknown subject should not read audit")
	}

	// Explain includes matching grants and defaults.
	exp := p.Explain(alice)
	if exp.Admin || len(exp.Matches) != 1 || exp.Matches[0].User != "alice@example.com" {
		t.Fatalf("Explain = %+v", exp)
	}
	if nilPolicy.Explain(alice).Admin {
		t.Fatal("nil policy should not explain an admin")
	}

	// Visible partitions and SQL filtering.
	names, all := p.VisiblePartitions(alice)
	if all || len(names) != 1 || names[0] != "p1" {
		t.Fatalf("VisiblePartitions = %v, %v", names, all)
	}
	if got := p.ResolveVisibleSQLPartitions(alice, []string{"p1", "p2"}); len(got) != 1 || got[0] != "p1" {
		t.Fatalf("ResolveVisibleSQLPartitions = %v", got)
	}
	ops := authz.Identity{Subject: "bob", Groups: []string{"ops"}}
	if names, all := p.VisiblePartitions(ops); !all || names != nil {
		t.Fatalf("wildcard visibility = %v, %v", names, all)
	}
	if got := p.ResolveVisiblePartitions(ops, []string{"a", "b"}); len(got) != 2 {
		t.Fatalf("ResolveVisiblePartitions = %v", got)
	}
	// Not every wildcard partition grant implies SQL access.
	if got := p.ResolveVisibleSQLPartitions(ops, []string{"a"}); len(got) != 0 {
		t.Fatalf("wildcard SQL = %v", got)
	}

	// Role picks the highest matching role.
	if got := p.Role(alice, "p1"); got != authz.RoleMaintainer {
		t.Fatalf("Role = %q", got)
	}
	if got := p.Role(alice, "p2"); got != "" {
		t.Fatalf("Role p2 = %q", got)
	}
	if got := nilPolicy.Role(alice, "p1"); got != "" {
		t.Fatalf("nil Role = %q", got)
	}

	// Anonymous identities are always denied.
	anon := authz.Identity{}
	for _, fn := range []bool{
		p.CanSeePartition(anon, "p1"),
		p.CanReadSQL(anon, "p1"),
		p.CanReadAudit(anon),
		p.CanReadPath(anon, "alice/x"),
		p.ShardAllowed(anon, "p1", nil),
		p.IsAdmin(anon),
	} {
		if fn {
			t.Fatal("anonymous identity should be denied")
		}
	}
	if names, all := p.VisiblePartitions(anon); names != nil || all {
		t.Fatalf("anonymous VisiblePartitions = %v, %v", names, all)
	}
	if _, ok := p.AllowedBackends(anon, "p1"); ok {
		t.Fatal("anonymous backends should not be granted")
	}
}

func TestTierA_AdminAndBackends(t *testing.T) {
	p := tierAPolicy()
	root := authz.Identity{Subject: "root"}
	if !p.IsAdmin(root) {
		t.Fatal("root should be a global admin")
	}
	if !p.CanSeePartition(root, "anything") {
		t.Fatal("admin sees every partition")
	}
	if !p.ShardAllowed(root, "anything", nil) {
		t.Fatal("admin shard access")
	}
	if !p.CanReadPath(root, "any/path") {
		t.Fatal("admin path access")
	}
	if backends, ok := p.AllowedBackends(root, "any"); !ok || backends != nil {
		t.Fatalf("admin backends = %v, %v", backends, ok)
	}

	// A scoped admin is not a global admin.
	scoped := New(Bundle{Grants: []Grant{{User: "scoped", Role: string(authz.RoleAdmin), Partitions: []string{"p1"}}}})
	if scoped.IsAdmin(authz.Identity{Subject: "scoped"}) {
		t.Fatal("scoped admin is not a global admin")
	}

	// Restricted backends are returned sorted.
	alice := authz.Identity{Subject: "alice@example.com"}
	if backends, ok := p.AllowedBackends(alice, "p1"); !ok || len(backends) != 1 || backends[0] != "omni" {
		t.Fatalf("alice backends = %v, %v", backends, ok)
	}
	if _, ok := p.AllowedBackends(alice, "p2"); ok {
		t.Fatal("alice has no p2 grant")
	}
	// A grant without backends means unrestricted.
	ops := authz.Identity{Subject: "bob", Groups: []string{"ops"}}
	if backends, ok := p.AllowedBackends(ops, "p1"); !ok || backends != nil {
		t.Fatalf("ops backends = %v, %v", backends, ok)
	}

	// Shard selectors with excludes take precedence.
	carol := authz.Identity{Subject: "carol"}
	if !p.ShardAllowed(carol, "p2", map[string]string{"region": "us-east-1"}) {
		t.Fatal("carol should read included shard")
	}
	if p.ShardAllowed(carol, "p2", map[string]string{"region": "us-east-1", "role": "secret"}) {
		t.Fatal("carol should be excluded from secret shards")
	}
	if p.ShardAllowed(carol, "p2", map[string]string{"region": "eu-west-1"}) {
		t.Fatal("carol should not read unlisted shards")
	}

	// MonoFS paths.
	if !p.CanReadPath(alice, "alice/file.txt") {
		t.Fatal("alice path grant should match")
	}
	if p.CanReadPath(alice, "bob/file.txt") {
		t.Fatal("alice should not read bob's path")
	}
}

func TestTierA_GrantMatching(t *testing.T) {
	p := New(Bundle{
		Defaults: Defaults{Partitions: true},
		Grants: []Grant{
			{Client: "svc-client", Partitions: []string{"p"}},
			{User: "Alice", Partitions: []string{"p"}},
			{Group: "Team", Partitions: []string{"p"}},
		},
	})
	// Client matching.
	if !p.CanSeePartition(authz.Identity{ClientID: "svc-client"}, "p") {
		t.Fatal("client matcher should match")
	}
	// User matching is exact for Subject and case-insensitive for Email.
	if !p.CanSeePartition(authz.Identity{Subject: "Alice"}, "p") {
		t.Fatal("subject matcher should match")
	}
	if !p.CanSeePartition(authz.Identity{Subject: "someone", Email: "alice"}, "p") {
		t.Fatal("email matcher should be case-insensitive")
	}
	// Group matching is case-insensitive.
	if !p.CanSeePartition(authz.Identity{Subject: "x", Groups: []string{"team"}}, "p") {
		t.Fatal("group matcher should be case-insensitive")
	}
	// Defaults allow partitions, so an unmatched partition is still visible.
	if !p.CanSeePartition(authz.Identity{Subject: "x"}, "other") {
		t.Fatal("defaults should allow partitions")
	}
}

func TestTierA_PolicyDenyAndDefaults(t *testing.T) {
	p := New(Bundle{
		Defaults: Defaults{Partitions: true, Logs: true, MonoFS: true},
		Grants: []Grant{
			{User: "dave", Deny: []string{ScopePartitions, ScopeMonoFS}},
			{User: "dave", Partitions: []string{"p"}, Logs: []string{"p"}},
		},
	})
	dave := authz.Identity{Subject: "dave"}
	if p.CanSeePartition(dave, "p") {
		t.Fatal("deny should override a partition grant")
	}
	if p.CanReadPath(dave, "any") {
		t.Fatal("deny should override the MonoFS default")
	}
	if !p.CanReadSignal(dave, "p", SignalLogs) {
		t.Fatal("denying partitions should not deny logs")
	}
	if names, all := p.VisiblePartitions(dave); names != nil || all {
		t.Fatalf("denied VisiblePartitions = %v, %v", names, all)
	}
	if vis := p.PartitionVisibility(dave); vis.CanSee("p") {
		t.Fatal("denied visibility should not see p")
	}
	if p.Role(dave, "p") != "" {
		t.Fatal("denied scope should not grant a role")
	}
}

func TestTierA_PartitionVisibility(t *testing.T) {
	p := tierAPolicy()
	alice := authz.Identity{Subject: "alice@example.com"}
	vis := p.PartitionVisibility(alice)
	if !vis.CanSee("p1") || vis.CanSee("p2") {
		t.Fatalf("visibility = %+v", vis)
	}
	if vis.CanSee("other") {
		t.Fatal("alice should not see an unlisted partition")
	}
	root := p.PartitionVisibility(authz.Identity{Subject: "root"})
	if !root.CanSee("anything") {
		t.Fatal("admin visibility should be a wildcard")
	}
	if anon := p.PartitionVisibility(authz.Identity{}); anon.CanSee("p1") {
		t.Fatal("anonymous visibility should be empty")
	}
	// Defaults can allow everything not explicitly denied.
	allowAll := New(Bundle{Defaults: Defaults{Partitions: true}})
	if !allowAll.PartitionVisibility(authz.Identity{Subject: "x"}).CanSee("p") {
		t.Fatal("default allow should be visible")
	}
}

func TestTierA_AWSBindings(t *testing.T) {
	p := New(Bundle{AWSBindings: []AWSBinding{
		{Partition: "exact", Account: "111", Region: "us-east-1"},
		{Partition: "account", Account: "222"},
		{Partition: "region", Region: "eu-west-1"},
		{Partition: "wild"},
		{Partition: ""},
	}})
	cases := []struct {
		account, region string
		want            string
		ok              bool
	}{
		{"111", "us-east-1", "exact", true},
		{"111", "", "wild", true},
		{"222", "ap-south-1", "account", true},
		{"", "eu-west-1", "region", true},
		{"", "us-east-1", "exact", true},
		{"333", "us-east-1", "wild", true},
		{"", "", "", false},
	}
	for _, tc := range cases {
		got, ok := p.PartitionForAWS(tc.account, tc.region)
		if got != tc.want || ok != tc.ok {
			t.Errorf("PartitionForAWS(%q,%q) = %q, %v", tc.account, tc.region, got, ok)
		}
	}
	var nilPolicy *Policy
	if _, ok := nilPolicy.PartitionForAWS("a", "r"); ok {
		t.Fatal("nil policy should not resolve AWS")
	}
}

func TestTierA_BundleMarshaling(t *testing.T) {
	if _, err := ParseBundle([]byte("not json")); err == nil {
		t.Fatal("bad bundle JSON should fail")
	}
	if _, err := ParseBundle([]byte(`{"format_version":2}`)); err == nil {
		t.Fatal("wrong bundle format should fail")
	}
	data, err := MarshalBundle(Bundle{})
	if err != nil {
		t.Fatal(err)
	}
	var decoded Bundle
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.FormatVersion != FormatVersion || decoded.Version == "" {
		t.Fatalf("marshaled bundle = %+v", decoded)
	}
	if _, err := MarshalPolicy(nil); err == nil {
		t.Fatal("nil policy should fail marshaling")
	}
	p := tierAPolicy()
	if _, err := MarshalPolicy(p); err != nil {
		t.Fatal(err)
	}
}

func TestTierA_QuotaHelpers(t *testing.T) {
	cases := map[string]time.Duration{
		"1h": time.Hour,
		"2d": 48 * time.Hour,
		"1w": 7 * 24 * time.Hour,
	}
	for raw, want := range cases {
		got, err := ParseQuotaDuration(raw)
		if err != nil || got != want {
			t.Errorf("ParseQuotaDuration(%q) = %v, %v", raw, got, err)
		}
	}
	for _, raw := range []string{"", "0h", "-1h", "abc", "1x", "0d"} {
		if _, err := ParseQuotaDuration(raw); err == nil {
			t.Errorf("ParseQuotaDuration(%q) should fail", raw)
		}
	}

	if !(Quota{}).IsZero() {
		t.Fatal("zero quota should be zero")
	}
	if (Quota{Blocked: true}).IsZero() {
		t.Fatal("blocked quota is not zero")
	}

	base := Quota{
		Enforcement: "observe",
		Ingest:      &IngestQuota{Traces: &SignalIngestQuota{BytesPerSecond: 1, RecordsPerSecond: 2}},
		Query:       &QueryQuota{RequestsPerSecond: 1, AllowedBackends: []string{"omni"}},
		Rules:       &RulesQuota{MaxRules: 1},
		Storage:     &StorageQuota{MaxBytes: 1, RetentionLogs: "1d"},
	}
	override := Quota{Blocked: true, Profile: "p", Query: &QueryQuota{MaxConcurrent: 5, AllowedSignals: []string{"logs"}}}
	merged := MergeQuota(base, override)
	if !merged.Blocked || merged.Profile != "p" || merged.Query.MaxConcurrent != 5 ||
		merged.Query.RequestsPerSecond != 1 || len(merged.Query.AllowedSignals) != 1 || len(merged.Query.AllowedBackends) != 1 {
		t.Fatalf("MergeQuota = %+v", merged)
	}
	// The base must not be mutated.
	if base.Query.MaxConcurrent != 0 || base.Blocked {
		t.Fatal("MergeQuota mutated its base")
	}

	// Clone deep-copies nested quota fields.
	cloned := base.Clone()
	cloned.Query.AllowedBackends[0] = "mutated"
	if base.Query.AllowedBackends[0] != "omni" {
		t.Fatal("Clone aliased a nested slice")
	}
	cloned.Storage.MaxBytes = 99
	if base.Storage.MaxBytes != 1 {
		t.Fatal("Clone aliased a nested struct")
	}
}

func TestTierA_ValidateQuota(t *testing.T) {
	invalid := []Quota{
		{Enforcement: "bogus"},
		{Ingest: &IngestQuota{Traces: &SignalIngestQuota{BytesPerSecond: -1}}},
		{Ingest: &IngestQuota{Logs: &SignalIngestQuota{RecordsPerSecond: -1}}},
		{Ingest: &IngestQuota{Metrics: &MetricsIngestQuota{BytesPerSecond: -1}}},
		{Ingest: &IngestQuota{Metrics: &MetricsIngestQuota{MaxMetricNames: -1}}},
		{Query: &QueryQuota{RequestsPerSecond: -1}},
		{Query: &QueryQuota{AllowedBackends: []string{" "}}},
		{Query: &QueryQuota{AllowedBackends: []string{"unknown"}}},
		{Query: &QueryQuota{AllowedSignals: []string{"bogus"}}},
		{Query: &QueryQuota{MaxRange: "nope"}},
		{Rules: &RulesQuota{MaxRules: -1}},
		{Storage: &StorageQuota{MaxBytes: -1}},
		{Storage: &StorageQuota{RetentionTraces: "nope"}},
	}
	for i, q := range invalid {
		if err := ValidateQuota(q); err == nil {
			t.Fatalf("invalid quota %d accepted", i)
		}
	}
	valid := Quota{
		Enforcement: "enforce",
		Ingest:      &IngestQuota{Traces: &SignalIngestQuota{BytesPerSecond: 1}, Metrics: &MetricsIngestQuota{MaxMetricNames: 1}},
		Query: &QueryQuota{
			RequestsPerSecond: 1, AllowedBackends: []string{"omni"},
			AllowedSignals: []string{"logs", "traces", "metrics"}, MaxRange: "1d",
		},
		Rules:   &RulesQuota{MaxRules: 1},
		Storage: &StorageQuota{MaxBytes: 1, RetentionLogs: "1d", RetentionTraces: "2d", RetentionMetrics: "3d"},
	}
	if err := ValidateQuota(valid); err != nil {
		t.Fatalf("valid quota rejected: %v", err)
	}
}

func TestTierA_ResolveQuotaProfiles(t *testing.T) {
	// Builtin profiles are cloned defensively.
	profiles := BuiltinQuotaProfiles()
	if len(profiles) == 0 {
		t.Fatal("no builtin profiles")
	}
	name := QuotaProfileNames()[0]
	p := profiles[name]
	p.Enforcement = "mutated"
	profiles[name] = p
	if BuiltinQuotaProfiles()[name].Enforcement == "mutated" {
		t.Fatal("BuiltinQuotaProfiles returned an aliased map")
	}

	resolved, err := ResolveQuota(Quota{Profile: name}, nil)
	if err != nil {
		t.Fatalf("ResolveQuota(builtin): %v", err)
	}
	if resolved.Profile != name || resolved.IsZero() {
		t.Fatalf("resolved = %+v", resolved)
	}

	custom := map[string]Quota{"smallish": {Enforcement: "observe"}}
	resolved, err = ResolveQuota(Quota{Profile: "smallish", Blocked: true}, custom)
	if err != nil || !resolved.Blocked || resolved.Enforcement != "observe" {
		t.Fatalf("ResolveQuota(custom) = %+v, %v", resolved, err)
	}
	if _, err := ResolveQuota(Quota{Profile: "missing"}, nil); err == nil {
		t.Fatal("unknown profile should fail")
	}
	nested := map[string]Quota{"a": {Profile: "b"}}
	if _, err := ResolveQuota(Quota{Profile: "a"}, nested); err == nil {
		t.Fatal("nested profile should fail")
	}
}

func TestTierA_PolicyQuotaAccessors(t *testing.T) {
	p := New(Bundle{Quotas: &QuotaBundle{
		Defaults:        Quota{Blocked: true},
		Partitions:      map[string]Quota{"p1": {Enforcement: "enforce"}},
		KnownPartitions: []string{"p1", "p2"},
	}})
	if q := p.QuotaDefaults(); !q.Blocked {
		t.Fatalf("QuotaDefaults = %+v", q)
	}
	if got := p.KnownPartitions(); len(got) != 2 {
		t.Fatalf("KnownPartitions = %v", got)
	}
	if q := p.QuotaForPartition("p1"); q.Enforcement != "enforce" {
		t.Fatalf("QuotaForPartition(p1) = %+v", q)
	}
	if q := p.QuotaForPartition(" p2 "); !q.Blocked {
		t.Fatalf("QuotaForPartition(p2) should fall back = %+v", q)
	}

	var nilPolicy *Policy
	if nilPolicy.QuotaDefaults() != (Quota{}) || nilPolicy.KnownPartitions() != nil || nilPolicy.QuotaForPartition("x") != (Quota{}) {
		t.Fatal("nil policy quota accessors")
	}
	noQuotas := New(Bundle{})
	if noQuotas.KnownPartitions() != nil || noQuotas.QuotaForPartition("x") != (Quota{}) {
		t.Fatal("policy without quotas")
	}
}

func TestTierA_PolicyPartitions(t *testing.T) {
	p := New(Bundle{Partitions: []PartitionPolicy{
		{Name: "b"},
		{Name: "a"},
	}})
	if got := p.Partitions(); len(got) != 2 {
		t.Fatalf("Partitions = %v", got)
	}
	if part, ok := p.Partition("a"); !ok || part.Name != "a" {
		t.Fatalf("Partition(a) = %+v, %v", part, ok)
	}
	if _, ok := p.Partition("missing"); ok {
		t.Fatal("Partition(missing) should fail")
	}
	if got := p.SortedPartitionNames(); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("SortedPartitionNames = %v", got)
	}
	var nilPolicy *Policy
	if len(nilPolicy.Partitions()) != 0 || len(nilPolicy.SortedPartitionNames()) != 0 {
		t.Fatal("nil policy partitions")
	}
}

func TestTierA_LoaderBranches(t *testing.T) {
	var nilLoader *Loader
	if nilLoader.Get() != nil || nilLoader.Ready() || nilLoader.LastError() != nil ||
		!nilLoader.LoadedAt().IsZero() || nilLoader.Source() != "" {
		t.Fatal("nil loader accessors")
	}
	nilLoader.Run(context.Background())

	// File source errors.
	if _, _, err := (FileSource{Path: "/definitely/missing.json"}).Fetch(context.Background()); err == nil {
		t.Fatal("missing file should fail")
	}
	if desc := (FileSource{Path: "x"}).Describe(); desc != "file:x" {
		t.Fatalf("Describe = %q", desc)
	}

	// HTTP source: 304, 200 with X-Policy-Version, and an error status.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/unchanged":
			w.WriteHeader(http.StatusNotModified)
		case "/version":
			w.Header().Set("X-Policy-Version", "v9")
			_, _ = w.Write([]byte(`{"format_version":1}`))
		case "/error":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("boom"))
		default:
			w.Header().Set("ETag", "e1")
			_, _ = w.Write([]byte(`{"format_version":1}`))
		}
	}))
	defer srv.Close()

	data, etag, err := HTTPSource{URL: srv.URL + "/unchanged", Client: srv.Client()}.Fetch(context.Background())
	if err != nil || data != nil || etag != "" {
		t.Fatalf("304 fetch = %v, %q, %v", data, etag, err)
	}
	data, etag, err = HTTPSource{URL: srv.URL + "/version", Client: srv.Client()}.Fetch(context.Background())
	if err != nil || etag != "v9" || len(data) == 0 {
		t.Fatalf("version fetch = %v, %q, %v", data, etag, err)
	}
	data, etag, err = HTTPSource{URL: srv.URL + "/bundle", Token: "t", Client: srv.Client()}.Fetch(context.Background())
	if err != nil || etag != "e1" {
		t.Fatalf("bundle fetch = %v, %q, %v", data, etag, err)
	}
	if _, _, err := (HTTPSource{URL: srv.URL + "/error", Client: srv.Client()}).Fetch(context.Background()); err == nil {
		t.Fatal("error status should fail")
	}
	if _, _, err := (HTTPSource{URL: "://bad", Client: srv.Client()}).Fetch(context.Background()); err == nil {
		t.Fatal("bad URL should fail")
	}
	if desc := (HTTPSource{URL: "u"}).Describe(); desc != "http:u" {
		t.Fatalf("Describe = %q", desc)
	}

	// Loader default interval and source description.
	loader := NewLoader(FileSource{Path: "x"}, 0, nil)
	if loader.interval != DefaultPollInterval {
		t.Fatalf("default interval = %v", loader.interval)
	}
	if loader.Source() != "file:x" {
		t.Fatalf("Source = %q", loader.Source())
	}
	if loader.Ready() || loader.LastError() != nil {
		t.Fatal("fresh loader should not be ready")
	}
}

type scriptedSource struct {
	data  []byte
	etag  string
	err   error
	calls int
}

func (s *scriptedSource) Fetch(context.Context) ([]byte, string, error) {
	s.calls++
	return s.data, s.etag, s.err
}
func (s *scriptedSource) Describe() string { return "scripted" }

func TestTierA_LoaderRefresh(t *testing.T) {
	bundle, err := MarshalBundle(Bundle{Version: "v1"})
	if err != nil {
		t.Fatal(err)
	}

	// Fetch error keeps the last good policy.
	src := &scriptedSource{err: errors.New("down")}
	loader := NewLoader(src, time.Minute, nil)
	if err := loader.Refresh(context.Background()); err == nil {
		t.Fatal("fetch error should surface")
	}
	if loader.LastError() == nil || loader.Ready() {
		t.Fatalf("loader state after error: ready=%v err=%v", loader.Ready(), loader.LastError())
	}

	// Successful load, then an unchanged etag.
	src.err = nil
	src.data, src.etag = bundle, "e1"
	if err := loader.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if !loader.Ready() || loader.LoadedAt().IsZero() || loader.LastError() != nil {
		t.Fatalf("loader not ready: %+v", loader)
	}
	if loader.Get() == nil || loader.Get().Version() != "v1" {
		t.Fatalf("loaded policy = %+v", loader.Get())
	}
	if err := loader.Refresh(context.Background()); err != nil {
		t.Fatalf("unchanged Refresh: %v", err)
	}

	// A parse failure keeps the previous policy and records the error.
	src.data = []byte("not json")
	src.etag = "e2"
	if err := loader.Refresh(context.Background()); err == nil {
		t.Fatal("parse error should surface")
	}
	if loader.Get() == nil || loader.Get().Version() != "v1" {
		t.Fatal("parse failure dropped the last good policy")
	}

	// Run exits when the context is cancelled.
	src.data = bundle
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		loader.Run(ctx)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not exit on cancellation")
	}
}

func TestTierA_CompileValidationIssues(t *testing.T) {
	catalog := &Catalog{Partitions: []Partition{
		{Name: "p1", Labels: map[string]string{"team": "a"}},
		{Name: "p2", Labels: map[string]string{"team": "b"}},
	}}
	file := &File{
		Defaults: map[string]string{"partitions": "maybe"},
		Groups: map[string]Subject{
			"bad-role":  {Role: "wizard"},
			"deny-only": {Deny: []string{ScopeLogs}},
			"empty":     {},
			"bad": {
				Deny:       []string{"bogus"},
				Partitions: []string{"", "missing", "no-match-*", "sel-empty"},
			},
			"backends": {Partitions: []string{"p1"}, Backends: []string{"", "unknown"}},
			"shards":   {Partitions: []string{"p1"}, Shards: &ShardSelector{Include: []AttributeMatcher{{}}}},
		},
		Selectors: map[string]Selector{"sel-empty": {Labels: map[string]string{"team": "zzz"}}},
		AWSBindings: []AWSBinding{
			{Partition: ""},
			{Partition: "p1"},
			{Partition: "p2", Account: "1"},
		},
	}
	issues := Lint(file, catalog)
	severities := map[string]int{}
	for _, issue := range issues {
		severities[issue.Severity]++
	}
	if severities["error"] == 0 || severities["warning"] == 0 {
		t.Fatalf("expected both errors and warnings, got %+v", issues)
	}

	// Compiling with errors fails.
	if _, _, err := Compile(file, catalog, time.Now()); err == nil {
		t.Fatal("compile with errors should fail")
	}
	if _, _, err := Compile(nil, catalog, time.Now()); err == nil {
		t.Fatal("nil file should fail")
	}
}

func TestTierA_CompileGlobsAndSelectors(t *testing.T) {
	catalog := &Catalog{Partitions: []Partition{
		{Name: "app-one", Labels: map[string]string{"team": "a"}},
		{Name: "app-two", Labels: map[string]string{"team": "b"}},
		{Name: "db", Labels: map[string]string{"team": "a"}},
	}}
	file := &File{
		Defaults: map[string]string{"partitions": "allow"},
		Selectors: map[string]Selector{
			"team-a": {Labels: map[string]string{"team": "a"}},
		},
		Groups: map[string]Subject{
			"platform": {Partitions: []string{"app-*", "team-a", "db", "*"}},
		},
	}
	bundle, issues, err := Compile(file, catalog, time.Now())
	if err != nil {
		t.Fatalf("Compile: %v (issues %+v)", err, issues)
	}
	var grant Grant
	for _, g := range bundle.Grants {
		if g.Group == "platform" {
			grant = g
		}
	}
	if len(grant.Partitions) != 1 || grant.Partitions[0] != "*" {
		t.Fatalf("wildcard should dominate: %v", grant.Partitions)
	}

	// A glob-only grant expands against the catalog.
	file.Groups["globs"] = Subject{Partitions: []string{"app-*", "team-a"}}
	bundle, _, err = Compile(file, catalog, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range bundle.Grants {
		if g.Group == "globs" {
			if len(g.Partitions) != 3 {
				t.Fatalf("expanded globs = %v", g.Partitions)
			}
		}
	}

	// resolveScope with no catalog drops selectors and globs but keeps names.
	if got := resolveScope(file, nil, []string{"team-a", "app-*", "db", " "}); len(got) != 1 || got[0] != "db" {
		t.Fatalf("resolveScope(no catalog) = %v", got)
	}
	if got := resolveScope(file, catalog, nil); got != nil {
		t.Fatalf("resolveScope(nil list) = %v", got)
	}
	if got := resolveScope(file, catalog, []string{"*"}); len(got) != 1 || got[0] != "*" {
		t.Fatalf("resolveScope(*) = %v", got)
	}

	c := &compileCtx{file: file, catalog: catalog}
	if got := c.expandGlob("db"); len(got) != 1 || got[0] != "db" {
		t.Fatalf("expandGlob(db) = %v", got)
	}
	if got := c.expandGlob("app-*"); len(got) != 2 {
		t.Fatalf("expandGlob(app-*) = %v", got)
	}
	if got := c.expandGlob("["); len(got) != 0 {
		t.Fatalf("expandGlob(invalid) = %v", got)
	}
}

func TestTierA_PolicyEvaluationEdgeCases(t *testing.T) {
	// PartitionVisibility: wildcard within a matching grant.
	p := New(Bundle{Grants: []Grant{{User: "u", Partitions: []string{"*"}}}})
	vis := p.PartitionVisibility(authz.Identity{Subject: "u"})
	if !vis.wildcard || !vis.CanSee("anything") {
		t.Fatalf("wildcard visibility = %+v", vis)
	}

	// A grant that denies partitions is skipped while building visibility.
	p2 := New(Bundle{Grants: []Grant{
		{User: "u", Deny: []string{ScopePartitions}, Partitions: []string{"p"}},
	}})
	if vis := p2.PartitionVisibility(authz.Identity{Subject: "u"}); vis.CanSee("p") {
		t.Fatal("denied grant should not add visibility")
	}

	// Role with an unknown role value ranks zero.
	p3 := New(Bundle{Grants: []Grant{{User: "u", Partitions: []string{"p"}, Role: "unknown"}}})
	if got := p3.Role(authz.Identity{Subject: "u"}, "p"); got != "" {
		t.Fatalf("unknown role = %q", got)
	}
	// A grant without a role does not participate.
	if got := p3.Role(authz.Identity{Subject: "u"}, "other"); got != "" {
		t.Fatalf("unmatched role = %q", got)
	}

	// AllowedBackends with only unmatched grants.
	if _, ok := p3.AllowedBackends(authz.Identity{Subject: "u"}, "other"); ok {
		t.Fatal("unmatched partition should not be granted")
	}

	// Explaining a nil policy still reports defaults.
	exp := (*Policy)(nil).Explain(authz.Identity{Subject: "x"})
	if exp.Matches != nil || exp.Admin {
		t.Fatalf("nil Explain = %+v", exp)
	}
}
