// Package sourceguard contains validation helpers that keep untrusted
// ingestion sources away from host files and internal network resources.
package sourceguard

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// sensitivePathPrefixes are host locations that must never be exposed through
// router-local ingestion, even when an operator configures a broad root such
// as "/".
var sensitivePathPrefixes = []string{
	"/etc",
	"/proc",
	"/sys",
	"/dev",
	"/root",
	"/boot",
	"/var/run/secrets",
	"/run/secrets",
	"/var/run/docker.sock",
	"/run/docker.sock",
	"/var/lib/kubelet",
	"/var/lib/docker",
	"/var/lib/containerd",
	"/var/lib/etcd",
	"/var/run/containerd",
	"/run/containerd",
	"/var/run/crio",
	"/run/crio",
}

// SplitList parses a comma-separated configuration value, dropping empty
// entries and surrounding whitespace.
func SplitList(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if v := strings.TrimSpace(part); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// IsSensitivePath reports whether a canonical path names a host location or
// credential that must not be readable through ingestion.
func IsSensitivePath(path string) bool {
	clean := filepath.Clean(path)
	for _, prefix := range sensitivePathPrefixes {
		if clean == prefix || strings.HasPrefix(clean, prefix+string(filepath.Separator)) {
			return true
		}
	}
	lower := strings.ToLower(filepath.ToSlash(clean))
	for _, seg := range strings.Split(lower, "/") {
		switch seg {
		case "serviceaccount", ".ssh", ".aws", ".kube", ".gnupg":
			return true
		}
	}
	return false
}

// NormalizeLocalSource strips an optional file:// scheme from a local source.
func NormalizeLocalSource(source string) string {
	source = strings.TrimSpace(source)
	if strings.HasPrefix(source, "file://") {
		return strings.TrimPrefix(source, "file://")
	}
	return source
}

// LooksLikeLocalPath reports whether raw is intended as a router-local
// filesystem source rather than a remote URL.
func LooksLikeLocalPath(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	if strings.HasPrefix(s, "file://") || strings.HasPrefix(s, "/") ||
		strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../") ||
		strings.HasPrefix(s, "~") {
		return true
	}
	if strings.Contains(filepath.ToSlash(s), "../") {
		return true
	}
	if _, err := os.Lstat(NormalizeLocalSource(s)); err == nil {
		return true
	}
	return false
}

// ValidateLocalDir canonicalizes source and confirms it is a directory within
// one of the explicitly configured roots and is not a sensitive host path.
// It returns the canonical (symlink-resolved) path.
func ValidateLocalDir(source string, roots []string) (string, error) {
	raw := NormalizeLocalSource(source)
	if raw == "" {
		return "", fmt.Errorf("local source path is required")
	}
	if strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("local source path contains an invalid character")
	}
	if !filepath.IsAbs(raw) {
		return "", fmt.Errorf("local source path must be absolute")
	}
	clean := filepath.Clean(raw)
	if IsSensitivePath(clean) {
		return "", fmt.Errorf("local source path is not permitted")
	}
	resolved, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", fmt.Errorf("local source path is not accessible")
	}
	resolved = filepath.Clean(resolved)
	if IsSensitivePath(resolved) {
		return "", fmt.Errorf("local source path is not permitted")
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("local source path is not a directory")
	}
	if len(roots) == 0 {
		return "", fmt.Errorf("local filesystem path ingestion is disabled; configure --local-ingest-root or MONOFS_LOCAL_INGEST_ROOT")
	}
	for _, root := range roots {
		canonicalRoot, err := filepath.EvalSymlinks(filepath.Clean(root))
		if err != nil {
			continue
		}
		canonicalRoot = filepath.Clean(canonicalRoot)
		rel, err := filepath.Rel(canonicalRoot, resolved)
		if err != nil {
			continue
		}
		if rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
			return resolved, nil
		}
	}
	return "", fmt.Errorf("local source path is outside the configured local ingestion root")
}

// ValidateManagedUploadDir verifies that path is a router-created upload temp
// directory under the managed upload prefix. Uploads remain available even
// when no general local ingestion root is configured.
func ValidateManagedUploadDir(path string) (string, error) {
	if path == "" || strings.ContainsRune(path, 0) || !filepath.IsAbs(path) {
		return "", fmt.Errorf("invalid managed upload path")
	}
	resolved, err := filepath.EvalSymlinks(filepath.Clean(path))
	if err != nil {
		return "", fmt.Errorf("managed upload path is not accessible")
	}
	resolved = filepath.Clean(resolved)
	tempRoot, err := filepath.EvalSymlinks(filepath.Clean(os.TempDir()))
	if err != nil {
		tempRoot = filepath.Clean(os.TempDir())
	}
	if filepath.Dir(resolved) != tempRoot || !strings.HasPrefix(filepath.Base(resolved), "monofs-upload-") {
		return "", fmt.Errorf("upload path is outside the managed upload directory")
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("managed upload path is not a directory")
	}
	return resolved, nil
}
