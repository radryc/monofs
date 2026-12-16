package sourceguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// ListFromEnv returns allowlist entries from the first non-empty environment
// variable among names.
func ListFromEnv(names ...string) []string {
	for _, name := range names {
		if raw := strings.TrimSpace(os.Getenv(name)); raw != "" {
			return SplitList(raw)
		}
	}
	return nil
}

// MergeLists combines allowlist entries without duplicates.
func MergeLists(lists ...[]string) []string {
	seen := map[string]bool{}
	var out []string
	for _, list := range lists {
		for _, raw := range list {
			for _, entry := range SplitList(raw) {
				key := strings.ToLower(entry)
				if seen[key] {
					continue
				}
				seen[key] = true
				out = append(out, entry)
			}
		}
	}
	return out
}

// IsInternalIP reports whether an address must not be reachable through an
// outbound ingestion source without an explicit allowlist entry.
func IsInternalIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsUnspecified() ||
		addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() || addr.IsInterfaceLocalMulticast() {
		return true
	}
	if addr.Is4() {
		ip := addr.As4()
		// CGNAT, "this network", benchmark, documentation and reserved ranges.
		b := netip.AddrFrom4(ip)
		for _, p := range internalIPv4Prefixes {
			if p.Contains(b) {
				return true
			}
		}
	}
	return false
}

var internalIPv4Prefixes = mustPrefixes(
	"0.0.0.0/8",
	"100.64.0.0/10",
	"169.254.0.0/16",
	"192.0.0.0/24",
	"192.0.2.0/24",
	"192.88.99.0/24",
	"198.18.0.0/15",
	"198.51.100.0/24",
	"203.0.113.0/24",
	"240.0.0.0/4",
	"255.255.255.255/32",
)

func mustPrefixes(raw ...string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(raw))
	for _, s := range raw {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}

// IsInternalHostname reports whether host is a loopback/internal cluster DNS
// name or a well-known metadata endpoint.
func IsInternalHostname(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return true
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") ||
		h == "svc" || strings.HasSuffix(h, ".svc") ||
		h == "cluster.local" || strings.HasSuffix(h, ".cluster.local") ||
		h == "metadata.google.internal" || h == "metadata.goog" ||
		h == "metadata" || h == "host.docker.internal" ||
		h == "kubernetes.default" {
		return true
	}
	if strings.HasPrefix(h, "169.254.") {
		return true
	}
	return false
}

type allowRule struct {
	host    string
	port    string
	suffix  string
	prefix  netip.Prefix
	ip      netip.Addr
	isWild  bool
	isCIDR  bool
	isIP    bool
	isEmpty bool
}

func compileAllowlist(allowed []string) []allowRule {
	var rules []allowRule
	for _, raw := range MergeLists(allowed) {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			continue
		}
		if strings.Contains(entry, "://") {
			if u, err := url.Parse(entry); err == nil && u.Host != "" {
				entry = u.Host
			}
		}
		entry = strings.TrimSuffix(strings.ToLower(entry), "/")
		if p, err := netip.ParsePrefix(entry); err == nil {
			rules = append(rules, allowRule{prefix: p, isCIDR: true})
			continue
		}
		if ip, err := netip.ParseAddr(strings.Trim(entry, "[]")); err == nil {
			rules = append(rules, allowRule{ip: ip.Unmap(), isIP: true})
			continue
		}
		host, port := entry, ""
		if strings.HasPrefix(entry, "[") {
			if h, p, err := net.SplitHostPort(entry); err == nil {
				host, port = strings.ToLower(h), p
			}
		} else if h, p, err := net.SplitHostPort(entry); err == nil {
			host, port = strings.ToLower(h), p
		}
		if strings.HasPrefix(host, "*.") {
			rules = append(rules, allowRule{suffix: host[1:], port: port, isWild: true})
			continue
		}
		if host == "" {
			rules = append(rules, allowRule{isEmpty: true})
			continue
		}
		rules = append(rules, allowRule{host: host, port: port})
	}
	return rules
}

func (r allowRule) matches(host, port string, ips []netip.Addr) bool {
	if r.isEmpty {
		return false
	}
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if r.isCIDR {
		for _, ip := range ips {
			if r.prefix.Contains(ip.Unmap()) {
				return true
			}
		}
		return false
	}
	if r.isIP {
		if ip, err := netip.ParseAddr(host); err == nil {
			return ip.Unmap() == r.ip
		}
		for _, ip := range ips {
			if ip.Unmap() == r.ip {
				return true
			}
		}
		return false
	}
	if r.isWild {
		if !strings.HasSuffix(host, r.suffix) || host == strings.TrimPrefix(r.suffix, ".") {
			return false
		}
		if r.port != "" && r.port != port {
			return false
		}
		return true
	}
	if r.host != host {
		return false
	}
	return r.port == "" || r.port == port
}

func hostAllowlisted(host, port string, allowed []string, ips []netip.Addr) bool {
	rules := compileAllowlist(allowed)
	for _, rule := range rules {
		if rule.matches(host, port, ips) {
			return true
		}
	}
	return false
}

func parseTarget(raw string) (scheme, host, port string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.ContainsRune(raw, 0) {
		return "", "", "", fmt.Errorf("source URL is required")
	}
	if strings.HasPrefix(raw, "-") {
		return "", "", "", fmt.Errorf("invalid source URL")
	}
	if strings.Contains(raw, "://") {
		u, parseErr := url.Parse(raw)
		if parseErr != nil || u.Scheme == "" {
			return "", "", "", fmt.Errorf("invalid source URL")
		}
		scheme = strings.ToLower(u.Scheme)
		switch scheme {
		case "http", "https", "ssh", "git":
		default:
			return "", "", "", fmt.Errorf("unsupported source URL scheme")
		}
		host = u.Hostname()
		port = u.Port()
		if host == "" {
			return "", "", "", fmt.Errorf("source URL host is required")
		}
		if port != "" {
			if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 {
				return "", "", "", fmt.Errorf("invalid source URL port")
			}
		}
		return scheme, strings.ToLower(host), port, nil
	}
	// SCP-like SSH URL: git@host:owner/repo.git
	if at := strings.IndexByte(raw, '@'); at > 0 {
		rest := raw[at+1:]
		if colon := strings.IndexByte(rest, ':'); colon > 0 && !strings.ContainsAny(rest[:colon], "/\\") {
			host = rest[:colon]
			if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
				host = strings.Trim(host, "[]")
			}
			if host == "" {
				return "", "", "", fmt.Errorf("source URL host is required")
			}
			return "ssh", strings.ToLower(host), "", nil
		}
	}
	return "", "", "", fmt.Errorf("source URL must use http, https, ssh, or git")
}

// ValidateGitSourceURL validates an outbound Git source before any network
// connection. It rejects unsupported schemes and hosts resolving to loopback,
// private, link-local/metadata, unspecified, or internal cluster addresses,
// unless the host is explicitly allowlisted.
func ValidateGitSourceURL(ctx context.Context, raw string, allowed []string) error {
	scheme, host, port, err := parseTarget(raw)
	if err != nil {
		return err
	}
	_ = scheme
	allowed = MergeLists(allowed, ListFromEnv("MONOFS_GIT_SOURCE_ALLOWLIST", "MONOFS_GIT_ALLOWED_HOSTS", "MONOFS_GIT_ALLOWLIST"))
	var literalIPs []netip.Addr
	if ip, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		literalIPs = []netip.Addr{ip.Unmap()}
	}
	if hostAllowlisted(host, port, allowed, literalIPs) {
		return nil
	}
	if IsInternalHostname(host) {
		return fmt.Errorf("source URL host is not permitted")
	}
	if len(literalIPs) > 0 {
		if IsInternalIP(literalIPs[0]) {
			return fmt.Errorf("source URL address is not permitted")
		}
		return nil
	}
	lookupCtx := ctx
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		lookupCtx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
	}
	ips, err := net.DefaultResolver.LookupIPAddr(lookupCtx, host)
	if err != nil || len(ips) == 0 {
		return fmt.Errorf("source URL host could not be resolved")
	}
	resolved := make([]netip.Addr, 0, len(ips))
	for _, ipAddr := range ips {
		ip, ok := netip.AddrFromSlice(ipAddr.IP)
		if !ok {
			return fmt.Errorf("source URL host resolved to an invalid address")
		}
		ip = ip.Unmap()
		if IsInternalIP(ip) && !hostAllowlisted(host, port, allowed, []netip.Addr{ip}) {
			return fmt.Errorf("source URL resolves to a disallowed address")
		}
		resolved = append(resolved, ip)
	}
	if len(resolved) == 0 {
		return fmt.Errorf("source URL host could not be resolved")
	}
	return nil
}

// ValidateOutboundHTTPURL is an alias for validating a generic HTTP(S) URL.
func ValidateOutboundHTTPURL(ctx context.Context, raw string, allowed []string) error {
	trimmed := strings.TrimSpace(raw)
	lower := strings.ToLower(trimmed)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		return fmt.Errorf("source URL must use http or https")
	}
	return ValidateGitSourceURL(ctx, trimmed, allowed)
}

// SafeDialContext returns a net.Dialer-compatible function that validates the
// resolved IP at connection time and dials the validated IP directly, which
// also guards against DNS rebinding between validation and connect.
func SafeDialContext(allowed []string) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("invalid destination address")
		}
		host = strings.ToLower(strings.Trim(host, "[]"))
		allow := MergeLists(allowed, ListFromEnv("MONOFS_GIT_SOURCE_ALLOWLIST", "MONOFS_GIT_ALLOWED_HOSTS", "MONOFS_GIT_ALLOWLIST"))
		var literalIPs []netip.Addr
		if ip, err := netip.ParseAddr(host); err == nil {
			literalIPs = []netip.Addr{ip.Unmap()}
		}
		dialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
		if hostAllowlisted(host, port, allow, literalIPs) {
			return dialer.DialContext(ctx, network, addr)
		}
		if IsInternalHostname(host) {
			return nil, fmt.Errorf("destination host is not permitted")
		}
		var ips []netip.Addr
		if len(literalIPs) > 0 {
			if IsInternalIP(literalIPs[0]) {
				return nil, fmt.Errorf("destination address is not permitted")
			}
			ips = literalIPs
		} else {
			ctx2 := ctx
			if _, ok := ctx.Deadline(); !ok {
				var cancel context.CancelFunc
				ctx2, cancel = context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
			}
			lookup, err := net.DefaultResolver.LookupIPAddr(ctx2, host)
			if err != nil || len(lookup) == 0 {
				return nil, fmt.Errorf("destination host could not be resolved")
			}
			for _, ipAddr := range lookup {
				ip, ok := netip.AddrFromSlice(ipAddr.IP)
				if !ok {
					continue
				}
				ip = ip.Unmap()
				if IsInternalIP(ip) && !hostAllowlisted(host, port, allow, []netip.Addr{ip}) {
					return nil, fmt.Errorf("destination resolves to a disallowed address")
				}
				ips = append(ips, ip)
			}
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("destination has no permitted address")
		}
		var lastErr error
		for _, ip := range ips {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		if lastErr == nil {
			lastErr = errors.New("connection failed")
		}
		return nil, fmt.Errorf("destination connection failed: %w", lastErr)
	}
}

// NewSafeHTTPClient builds an HTTP client that enforces the source allowlist
// on every dial (including redirects) and refuses disallowed redirect URLs.
func NewSafeHTTPClient(allowed []string) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = SafeDialContext(allowed)
	return &http.Client{
		Timeout:   2 * time.Minute,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("too many redirects")
			}
			return ValidateOutboundHTTPURL(req.Context(), req.URL.String(), allowed)
		},
	}
}

// SanitizeGitError returns a client-safe description for an outbound Git
// failure without echoing response bodies, status codes, or internal URLs.
func SanitizeGitError(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "authentication required") || strings.Contains(msg, "401"):
		return "git source authentication failed"
	case strings.Contains(msg, "authorization failed") || strings.Contains(msg, "403"):
		return "git source authorization failed"
	case strings.Contains(msg, "repository not found") || strings.Contains(msg, "not found") || strings.Contains(msg, "404"):
		return "git source not found or access denied"
	case strings.Contains(msg, "empty remote repository"):
		return "git source is empty"
	case strings.Contains(msg, "not permitted") || strings.Contains(msg, "unsupported source url"):
		return "git source is not permitted"
	default:
		return "git source could not be accessed"
	}
}
