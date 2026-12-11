// Package policy implements the Strata access policy: a repo-managed ACL
// (access.yaml) compiled into a versioned bundle that Guardian, MonoFS and
// Doctor consume to decide who can see which partitions, MonoFS paths, logs,
// traces, and metrics.
package policy

import (
	"sort"
	"strings"

	"github.com/radryc/monofs/pkg/authz"
)

// Scope names used by the ACL and the compiled bundle.
const (
	ScopePartitions = "partitions"
	ScopeLogs       = "logs"
	ScopeTraces     = "traces"
	ScopeMetrics    = "metrics"
	ScopeSQL        = "sql"
	ScopeMonoFS     = "monofs"
	ScopeAudit      = "audit"
)

// AllScopes lists every configurable scope.
var AllScopes = []string{ScopePartitions, ScopeLogs, ScopeTraces, ScopeMetrics, ScopeSQL, ScopeMonoFS, ScopeAudit}

// Signal is a telemetry signal for read decisions.
type Signal string

const (
	SignalMetrics Signal = "metrics"
	SignalLogs    Signal = "logs"
	SignalTraces  Signal = "traces"
)

// Defaults captures the fallback decision per scope for subjects without a
// matching grant. Metrics are always allowed and have no default.
type Defaults struct {
	Partitions bool `json:"partitions"`
	Logs       bool `json:"logs"`
	Traces     bool `json:"traces"`
	Metrics    bool `json:"metrics"`
	SQL        bool `json:"sql"`
	MonoFS     bool `json:"monofs"`
	Audit      bool `json:"audit"`
}

// allows reports the default decision for a scope name.
func (d Defaults) allows(scope string) bool {
	switch scope {
	case ScopePartitions:
		return d.Partitions
	case ScopeLogs:
		return d.Logs
	case ScopeTraces:
		return d.Traces
	case ScopeMetrics:
		return d.Metrics
	case ScopeSQL:
		return d.SQL
	case ScopeMonoFS:
		return d.MonoFS
	case ScopeAudit:
		return d.Audit
	}
	return false
}

// AWSBinding maps an AWS account/region to a Guardian partition so federated
// CloudWatch/X-Ray records can be attributed to partitions.
type AWSBinding struct {
	Partition string `json:"partition"`
	Account   string `json:"account,omitempty"`
	Region    string `json:"region,omitempty"`
}

// Grant is one compiled subject entry. Exactly one of Group/User/Client is set.
// Scope lists contain concrete partition names (or "*"); MonoFS entries are
// display-path patterns. Deny lists scope names denied wholesale.
type Grant struct {
	Group      string         `json:"group,omitempty"`
	User       string         `json:"user,omitempty"`
	Client     string         `json:"client,omitempty"`
	Partitions []string       `json:"partitions,omitempty"`
	Logs       []string       `json:"logs,omitempty"`
	Traces     []string       `json:"traces,omitempty"`
	Metrics    []string       `json:"metrics,omitempty"`
	SQL        []string       `json:"sql,omitempty"`
	MonoFS     []string       `json:"monofs,omitempty"`
	Audit      []string       `json:"audit,omitempty"`
	Backends   []string       `json:"backends,omitempty"`
	Shards     *ShardSelector `json:"shards,omitempty"`
	Role       string         `json:"role,omitempty"`
	Deny       []string       `json:"deny,omitempty"`
}

// AttributeMatcher matches shard attributes. All populated fields must match.
type AttributeMatcher struct {
	Attributes map[string]string `json:"attributes,omitempty"`
}

// ShardSelector narrows a grant to a subset of a partition's shards. Include
// is OR across matchers, AND within one matcher; Exclude subtracts.
type ShardSelector struct {
	Include []AttributeMatcher `json:"include,omitempty"`
	Exclude []AttributeMatcher `json:"exclude,omitempty"`
}

// Permits reports whether attrs is in scope. A nil selector permits all.
func (s *ShardSelector) Permits(attrs map[string]string) bool {
	if s == nil {
		return true
	}
	if len(s.Include) > 0 {
		included := false
		for _, m := range s.Include {
			if m.matches(attrs) {
				included = true
				break
			}
		}
		if !included {
			return false
		}
	}
	for _, m := range s.Exclude {
		if m.matches(attrs) {
			return false
		}
	}
	return true
}

// Excludes reports whether attrs is explicitly excluded. Exclusions take
// precedence across multiple grants.
func (s *ShardSelector) Excludes(attrs map[string]string) bool {
	if s == nil {
		return false
	}
	for _, m := range s.Exclude {
		if m.matches(attrs) {
			return true
		}
	}
	return false
}

func (m AttributeMatcher) matches(attrs map[string]string) bool {
	for key, value := range m.Attributes {
		if attrs[key] != value {
			return false
		}
	}
	return true
}

// Bundle is the compiled, versioned policy consumed by services.
type Bundle struct {
	FormatVersion int               `json:"format_version"`
	Version       string            `json:"version"`
	GeneratedAt   string            `json:"generated_at,omitempty"`
	Defaults      Defaults          `json:"defaults"`
	Grants        []Grant           `json:"grants"`
	Partitions    []PartitionPolicy `json:"partitions,omitempty"`
	AWSBindings   []AWSBinding      `json:"aws_bindings,omitempty"`
	CatalogDigest string            `json:"catalog_digest,omitempty"`
	// Quotas is optional. Keeping FormatVersion at 1 means older consumers
	// ignore the field during a rolling upgrade instead of rejecting the
	// whole policy bundle.
	Quotas *QuotaBundle `json:"quotas,omitempty"`
}

// Policy is a parsed bundle with evaluation helpers. It is immutable.
type Policy struct {
	bundle Bundle

	// AWSBindings are indexed at construction time so federated record
	// attribution stays O(1) at 50k bindings instead of scanning every binding
	// for every log/trace record.
	awsExact          map[string]string
	awsAccount        map[string]string
	awsRegion         map[string]string
	awsRegionFallback map[string]string
	awsWildcard       string
}

// New wraps a bundle and builds lookup indexes for AWS bindings.
func New(bundle Bundle) *Policy {
	p := &Policy{bundle: bundle}
	p.indexAWSBindings()
	return p
}

func (p *Policy) indexAWSBindings() {
	if p == nil || len(p.bundle.AWSBindings) == 0 {
		return
	}
	p.awsExact = make(map[string]string)
	p.awsAccount = make(map[string]string)
	p.awsRegion = make(map[string]string)
	p.awsRegionFallback = make(map[string]string)
	for _, binding := range p.bundle.AWSBindings {
		partition := strings.TrimSpace(binding.Partition)
		if partition == "" {
			continue
		}
		account := strings.TrimSpace(binding.Account)
		region := strings.TrimSpace(binding.Region)
		switch {
		case account != "" && region != "":
			key := account + "\x00" + region
			if _, exists := p.awsExact[key]; !exists {
				p.awsExact[key] = partition
			}
			if _, exists := p.awsRegionFallback[region]; !exists {
				p.awsRegionFallback[region] = partition
			}
		case account != "":
			if _, exists := p.awsAccount[account]; !exists {
				p.awsAccount[account] = partition
			}
		case region != "":
			if _, exists := p.awsRegion[region]; !exists {
				p.awsRegion[region] = partition
			}
			if _, exists := p.awsRegionFallback[region]; !exists {
				p.awsRegionFallback[region] = partition
			}
		default:
			if p.awsWildcard == "" {
				p.awsWildcard = partition
			}
		}
	}
}

// Bundle returns the underlying bundle.
func (p *Policy) Bundle() Bundle {
	if p == nil {
		return Bundle{}
	}
	return p.bundle
}

// Version returns the bundle version (content hash).
func (p *Policy) Version() string {
	if p == nil {
		return ""
	}
	return p.bundle.Version
}

// Defaults returns the compiled defaults.
func (p *Policy) Defaults() Defaults {
	if p == nil {
		return Defaults{}
	}
	return p.bundle.Defaults
}

// AWSBindings returns the compiled account/region bindings.
func (p *Policy) AWSBindings() []AWSBinding {
	if p == nil {
		return nil
	}
	return append([]AWSBinding(nil), p.bundle.AWSBindings...)
}

// PartitionForAWS resolves a federated AWS record's account/region to a
// partition name. It returns ok=false when no binding matches; an empty
// account and region never matches (that would wildcard every binding).
func (p *Policy) PartitionForAWS(account, region string) (string, bool) {
	if p == nil {
		return "", false
	}
	account = strings.TrimSpace(account)
	region = strings.TrimSpace(region)
	if account == "" && region == "" {
		return "", false
	}
	// Precedence is exact account+region, then account-only, then
	// region-only, then a partition-wide binding. This is deterministic and
	// matches the intended specificity order.
	if account != "" {
		if region != "" {
			if partition, ok := p.awsExact[account+"\x00"+region]; ok {
				return partition, true
			}
		}
		if partition, ok := p.awsAccount[account]; ok {
			return partition, true
		}
		if region != "" {
			if partition, ok := p.awsRegion[region]; ok {
				return partition, true
			}
		}
	} else if region != "" {
		// Region-only lookups preserve the pre-binding behavior: a record
		// with only guardian_partition=us-east-1 can still resolve.
		if partition, ok := p.awsRegionFallback[region]; ok {
			return partition, true
		}
	}
	if p.awsWildcard != "" {
		return p.awsWildcard, true
	}
	return "", false
}

// IsAdmin reports whether the identity holds *global* admin: an admin grant
// whose partitions list contains the wildcard. Scoped admin grants are honoured
// by Role/CanSeePartition/CanReadSignal for the resources they list, but they
// do not grant access to platform-wide admin endpoints.
func (p *Policy) IsAdmin(id authz.Identity) bool {
	if p == nil || id.IsAnonymous() {
		return false
	}
	for _, g := range p.bundle.Grants {
		if g.Role != string(authz.RoleAdmin) || !g.matches(id) {
			continue
		}
		for _, partition := range g.Partitions {
			if strings.TrimSpace(partition) == "*" {
				return true
			}
		}
	}
	return false
}

// CanSeePartition reports whether the identity may see the partition.
func (p *Policy) CanSeePartition(id authz.Identity, partition string) bool {
	return p.can(id, ScopePartitions, partition)
}

// PartitionVisibility precomputes the partition decision for one identity so
// large partition listings do not re-evaluate every grant per partition.
type PartitionVisibility struct {
	denied         bool
	wildcard       bool
	defaultAllowed bool
	allowed        map[string]struct{}
}

// PartitionVisibility builds a request-scoped visibility evaluator.
func (p *Policy) PartitionVisibility(id authz.Identity) PartitionVisibility {
	if p == nil || id.IsAnonymous() {
		return PartitionVisibility{}
	}
	if p.IsAdmin(id) {
		return PartitionVisibility{wildcard: true}
	}
	if p.denied(id, ScopePartitions) {
		return PartitionVisibility{denied: true}
	}
	visibility := PartitionVisibility{
		allowed:        make(map[string]struct{}),
		defaultAllowed: p.bundle.Defaults.allows(ScopePartitions),
	}
	for _, g := range p.matching(id) {
		if g.deniesScope(ScopePartitions) {
			continue
		}
		for _, name := range g.Partitions {
			if name == "*" {
				visibility.wildcard = true
				return visibility
			}
			visibility.allowed[name] = struct{}{}
		}
	}
	return visibility
}

// CanSee reports whether the partition is visible under the precomputed
// policy. It is equivalent to Policy.CanSeePartition.
func (v PartitionVisibility) CanSee(partition string) bool {
	if v.wildcard {
		return true
	}
	if v.denied {
		return false
	}
	if _, ok := v.allowed[partition]; ok {
		return true
	}
	return v.defaultAllowed
}

// CanReadSignal reports whether the identity may read a telemetry signal for a
// partition. Metrics are always visible.
func (p *Policy) CanReadSignal(id authz.Identity, partition string, signal Signal) bool {
	switch signal {
	case SignalMetrics:
		return true
	case SignalLogs:
		return p.can(id, ScopeLogs, partition)
	case SignalTraces:
		return p.can(id, ScopeTraces, partition)
	}
	return false
}

// CanReadSQL reports whether the identity may run federated SQL over the
// partition.
func (p *Policy) CanReadSQL(id authz.Identity, partition string) bool {
	return p.can(id, ScopeSQL, partition)
}

// CanReadMetrics reports whether the identity may query metrics for the
// partition. Unlike CanReadSignal it is scope-aware: the metrics scope is a
// first-class grant, default-deny in enforce mode.
func (p *Policy) CanReadMetrics(id authz.Identity, partition string) bool {
	return p.can(id, ScopeMetrics, partition)
}

// VisibleMetricsPartitions returns the partition names the identity may query
// metrics for. When the grants include a wildcard the second return is true.
func (p *Policy) VisibleMetricsPartitions(id authz.Identity) ([]string, bool) {
	if p == nil || id.IsAnonymous() {
		return nil, false
	}
	if p.IsAdmin(id) {
		return nil, true
	}
	if p.denied(id, ScopeMetrics) {
		return nil, false
	}
	seen := map[string]bool{}
	for _, g := range p.matching(id) {
		for _, name := range g.Metrics {
			if name == "*" {
				return nil, true
			}
			seen[name] = true
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out, false
}

// CanReadAudit reports whether the identity may read the immutable audit trail.
// Unlike telemetry scopes, this is a global capability rather than a partition
// read: a grant lists "*" or the deployment name.
func (p *Policy) CanReadAudit(id authz.Identity) bool {
	if p == nil {
		return false
	}
	return p.can(id, ScopeAudit, "*")
}

// ResolveVisibleSQLPartitions is VisiblePartitions filtered by the SQL scope.
func (p *Policy) ResolveVisibleSQLPartitions(id authz.Identity, catalog []string) []string {
	names := p.ResolveVisiblePartitions(id, catalog)
	out := make([]string, 0, len(names))
	for _, name := range names {
		if p.CanReadSQL(id, name) {
			out = append(out, name)
		}
	}
	return out
}

// AllowedBackends returns the union of backends granted for the partition.
// A nil slice with ok=true means no backend restriction; ok=false means the
// partition is not granted.
func (p *Policy) AllowedBackends(id authz.Identity, partition string) ([]string, bool) {
	if p == nil || id.IsAnonymous() {
		return nil, false
	}
	if p.IsAdmin(id) {
		return nil, true
	}
	seen := map[string]struct{}{}
	unrestricted := false
	granted := false
	for _, g := range p.matching(id) {
		if !scopeAllows(g.Partitions, partition) {
			continue
		}
		granted = true
		if len(g.Backends) == 0 {
			unrestricted = true
			continue
		}
		for _, backend := range g.Backends {
			seen[backend] = struct{}{}
		}
	}
	if !granted {
		return nil, false
	}
	if unrestricted {
		return nil, true
	}
	out := make([]string, 0, len(seen))
	for backend := range seen {
		out = append(out, backend)
	}
	sort.Strings(out)
	return out, true
}

// ShardAllowed reports whether the identity may read a shard with the given
// effective attributes. Excludes take precedence across grants.
func (p *Policy) ShardAllowed(id authz.Identity, partition string, attrs map[string]string) bool {
	if p == nil || id.IsAnonymous() {
		return false
	}
	if p.IsAdmin(id) {
		return true
	}
	permitted := false
	for _, g := range p.matching(id) {
		if !scopeAllows(g.Partitions, partition) {
			continue
		}
		if g.Shards.Excludes(attrs) {
			return false
		}
		if g.Shards.Permits(attrs) {
			permitted = true
		}
	}
	return permitted
}

// CanReadPath reports whether the identity may read a MonoFS display path.
func (p *Policy) CanReadPath(id authz.Identity, displayPath string) bool {
	if p == nil || id.IsAnonymous() {
		return false
	}
	if p.IsAdmin(id) {
		return true
	}
	if p.denied(id, ScopeMonoFS) {
		return false
	}
	for _, g := range p.matching(id) {
		if pathAllowed(g.MonoFS, displayPath) {
			return true
		}
	}
	return p.bundle.Defaults.MonoFS
}

// Role returns the highest role the identity holds on the partition ("" when
// none). Operate actions (ingest/modify) are derived from it via authz.Role.
func (p *Policy) Role(id authz.Identity, partition string) authz.Role {
	if p == nil || id.IsAnonymous() {
		return ""
	}
	best := authz.Role("")
	for _, g := range p.matching(id) {
		if g.Role == "" || g.deniesScope(ScopePartitions) {
			continue
		}
		if !scopeAllows(g.Partitions, partition) {
			continue
		}
		if roleRank(authz.Role(g.Role)) > roleRank(best) {
			best = authz.Role(g.Role)
		}
	}
	return best
}

// VisiblePartitions returns the partition names the identity can see. When the
// identity's grants include a wildcard the second return is true and callers
// should treat the catalog as fully visible.
func (p *Policy) VisiblePartitions(id authz.Identity) ([]string, bool) {
	if p == nil || id.IsAnonymous() {
		return nil, false
	}
	if p.IsAdmin(id) {
		return nil, true
	}
	if p.denied(id, ScopePartitions) {
		return nil, false
	}
	seen := map[string]bool{}
	for _, g := range p.matching(id) {
		for _, name := range g.Partitions {
			if name == "*" {
				return nil, true
			}
			seen[name] = true
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out, false
}

// ResolveVisiblePartitions expands wildcard visibility against a catalog.
func (p *Policy) ResolveVisiblePartitions(id authz.Identity, catalog []string) []string {
	names, all := p.VisiblePartitions(id)
	if all {
		return append([]string(nil), catalog...)
	}
	return names
}

// Explain describes why an identity has the access it has.
type Explanation struct {
	Admin    bool     `json:"admin"`
	Matches  []Grant  `json:"matches"`
	Defaults Defaults `json:"defaults"`
}

// Explain returns the grants matching the identity plus the defaults.
func (p *Policy) Explain(id authz.Identity) Explanation {
	exp := Explanation{Admin: p.IsAdmin(id), Defaults: p.Defaults()}
	if p == nil {
		return exp
	}
	exp.Matches = p.matching(id)
	return exp
}

func (p *Policy) can(id authz.Identity, scope, partition string) bool {
	if p == nil || id.IsAnonymous() {
		return false
	}
	if p.IsAdmin(id) {
		return true
	}
	if p.denied(id, scope) {
		return false
	}
	for _, g := range p.matching(id) {
		if g.deniesScope(scope) {
			continue
		}
		var list []string
		switch scope {
		case ScopePartitions:
			list = g.Partitions
		case ScopeLogs:
			list = g.Logs
		case ScopeTraces:
			list = g.Traces
		case ScopeMetrics:
			list = g.Metrics
		case ScopeSQL:
			list = g.SQL
		case ScopeAudit:
			list = g.Audit
		}
		if scopeAllows(list, partition) {
			return true
		}
	}
	return p.bundle.Defaults.allows(scope)
}

// denied reports whether any matching grant denies the scope wholesale.
func (p *Policy) denied(id authz.Identity, scope string) bool {
	for _, g := range p.matching(id) {
		if g.deniesScope(scope) {
			return true
		}
	}
	return false
}

func (g Grant) deniesScope(scope string) bool {
	for _, d := range g.Deny {
		if d == scope {
			return true
		}
	}
	return false
}

// matching returns all grants whose identity matcher applies to id.
func (p *Policy) matching(id authz.Identity) []Grant {
	var out []Grant
	for _, g := range p.bundle.Grants {
		if g.matches(id) {
			out = append(out, g)
		}
	}
	return out
}

func (g Grant) matches(id authz.Identity) bool {
	if id.IsAnonymous() {
		return false
	}
	switch {
	case g.Client != "":
		return id.ClientID != "" && g.Client == id.ClientID
	case g.User != "":
		if id.Subject != "" && g.User == id.Subject {
			return true
		}
		if id.Email != "" && strings.EqualFold(g.User, id.Email) {
			return true
		}
		return false
	case g.Group != "":
		return id.HasGroup(g.Group)
	}
	return false
}

func scopeAllows(list []string, name string) bool {
	for _, item := range list {
		if item == "*" || item == name {
			return true
		}
	}
	return false
}

func roleRank(r authz.Role) int {
	switch r {
	case authz.RoleViewer:
		return 1
	case authz.RoleIngester:
		return 2
	case authz.RoleMaintainer:
		return 3
	case authz.RoleAdmin:
		return 4
	}
	return 0
}
