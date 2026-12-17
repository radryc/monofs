package git

import (
	"context"
	"net/http"
	"strings"

	"github.com/go-git/go-git/v6/plumbing/client"
	githttp "github.com/go-git/go-git/v6/plumbing/transport/http"

	"github.com/radryc/monofs/internal/gittoken"
	"github.com/radryc/monofs/internal/sourceguard"
)

// AuthForRepo returns HTTP client options for a repository URL. It returns nil
// for ssh/local URLs and for repositories without a configured token, so
// public repositories keep working.
func AuthForRepo(repoURL string) []client.Option {
	basic := basicAuthForRepo(repoURL)
	if basic == nil {
		return nil
	}
	return []client.Option{client.WithHTTPAuth(basic)}
}

func basicAuthForRepo(repoURL string) *githttp.BasicAuth {
	if !gittoken.IsHTTPS(repoURL) {
		return nil
	}
	token := gittoken.TokenForRepo(repoURL)
	if token == "" {
		return nil
	}
	return &githttp.BasicAuth{Username: "x-access-token", Password: token}
}

// RepoManagerOption configures outbound repository access.
type RepoManagerOption func(*RepoManager)

// WithAllowedHosts adds explicitly allowed outbound Git hosts/CIDRs.
func WithAllowedHosts(hosts []string) RepoManagerOption {
	return func(rm *RepoManager) {
		rm.allowedHosts = sourceguard.MergeLists(rm.allowedHosts, hosts)
	}
}

// WithHTTPClient overrides the HTTP client used by remote Git operations.
func WithHTTPClient(c *http.Client) RepoManagerOption {
	return func(rm *RepoManager) {
		rm.httpClient = c
	}
}

func (rm *RepoManager) clientOptions(repoURL string) []client.Option {
	opts := AuthForRepo(repoURL)
	if rm == nil {
		return opts
	}
	if rm.httpClient != nil {
		opts = append(opts, client.WithHTTPClient(rm.httpClient))
	}
	opts = append(opts, client.WithDialer(sourceguard.SafeDialContext(rm.allowedHosts)))
	return opts
}

func (rm *RepoManager) validateRemoteSource(ctx context.Context, repoURL string) error {
	if sourceguard.LooksLikeLocalPath(repoURL) || strings.HasPrefix(strings.ToLower(strings.TrimSpace(repoURL)), "file://") {
		return nil
	}
	allowed := []string{}
	if rm != nil {
		allowed = rm.allowedHosts
	}
	trimmed := strings.TrimSpace(repoURL)
	if !strings.Contains(trimmed, "://") && !isSCPLikeSource(trimmed) {
		// Scheme-less module/path sources have no transport host of their own.
		// If they look like a host/path (contain a dot or port) validate them
		// as an HTTPS source; plain relative paths remain local and are
		// handled by the file transport.
		first := trimmed
		if idx := strings.IndexAny(first, "/:"); idx >= 0 {
			first = first[:idx]
		}
		if strings.Contains(first, ".") {
			return sourceguard.ValidateGitSourceURL(ctx, "https://"+trimmed, allowed)
		}
		return nil
	}
	return sourceguard.ValidateGitSourceURL(ctx, repoURL, allowed)
}

func isSCPLikeSource(raw string) bool {
	if strings.Contains(raw, "://") {
		return false
	}
	at := strings.IndexByte(raw, '@')
	if at <= 0 {
		return false
	}
	rest := raw[at+1:]
	colon := strings.IndexByte(rest, ':')
	return colon > 0 && !strings.ContainsAny(rest[:colon], "/\\")
}
