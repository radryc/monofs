package router

import (
	"context"
	"strings"

	"github.com/radryc/monofs/internal/sourceguard"
	"github.com/radryc/monofs/internal/storage"
	"github.com/radryc/monofs/pkg/authz"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const managedUploadConfigKey = "monofs_managed_upload"

func (r *Router) localIngestRoots() []string {
	var roots []string
	if r != nil {
		roots = sourceguard.SplitList(r.config.LocalIngestRoot)
	}
	return sourceguard.MergeLists(roots, sourceguard.ListFromEnv("MONOFS_LOCAL_INGEST_ROOT"))
}

func (r *Router) gitSourceAllowlist() []string {
	var configured []string
	if r != nil {
		configured = r.config.GitSourceAllowlist
	}
	return sourceguard.MergeLists(configured, sourceguard.ListFromEnv(
		"MONOFS_GIT_SOURCE_ALLOWLIST", "MONOFS_GIT_ALLOWED_HOSTS", "MONOFS_GIT_ALLOWLIST"))
}

func (r *Router) validateLocalIngestSource(source string) (string, error) {
	return sourceguard.ValidateLocalDir(source, r.localIngestRoots())
}

func (r *Router) authorizeLocalPathIngest(ctx context.Context) error {
	id, _ := authz.IdentityFromContext(ctx)
	if r.accessAdmin(id) {
		return nil
	}
	// Without an access policy, anonymous callers exist only in explicit
	// no-auth development mode; keep local tests/programmatic ingest usable.
	if id.IsAnonymous() && id.Email == "" && len(id.Groups) == 0 && r.accessPolicySnapshot() == nil {
		return nil
	}
	return status.Errorf(codes.PermissionDenied, "local filesystem path ingestion requires an administrator")
}

func (r *Router) validateGitIngestSource(ctx context.Context, source string) (string, bool, error) {
	trimmed := strings.TrimSpace(source)
	if trimmed == "" {
		return "", false, status.Errorf(codes.InvalidArgument, "source must be specified")
	}
	if sourceguard.LooksLikeLocalPath(trimmed) {
		canonical, err := r.validateLocalIngestSource(trimmed)
		if err != nil {
			return "", true, err
		}
		return canonical, true, nil
	}
	if !strings.Contains(trimmed, "://") && !isSCPLikeGitSource(trimmed) {
		first := trimmed
		if idx := strings.IndexAny(first, "/:"); idx >= 0 {
			first = first[:idx]
		}
		if strings.Contains(first, ".") || strings.EqualFold(first, "localhost") {
			if err := sourceguard.ValidateGitSourceURL(ctx, "https://"+trimmed, r.gitSourceAllowlist()); err != nil {
				return "", false, err
			}
			return trimmed, false, nil
		}
		return trimmed, false, nil
	}
	if err := sourceguard.ValidateGitSourceURL(ctx, trimmed, r.gitSourceAllowlist()); err != nil {
		return "", false, err
	}
	return trimmed, false, nil
}

func isSCPLikeGitSource(raw string) bool {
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

func sanitizeIngestBackendError(err error, ingestionType storage.IngestionType) string {
	if err == nil {
		return ""
	}
	if ingestionType == storage.IngestionTypeGit {
		return sourceguard.SanitizeGitError(err)
	}
	return err.Error()
}
