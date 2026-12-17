package test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"

	pb "github.com/radryc/monofs/api/proto"
	monoclient "github.com/radryc/monofs/internal/client"
	"github.com/radryc/monofs/internal/fsstat"
	"github.com/radryc/monofs/internal/fuse"
	"github.com/radryc/monofs/internal/kegcli"
	"github.com/radryc/monofs/internal/sessionapi"
	"github.com/radryc/monofs/internal/workspacebundle"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// kegE2EBackend is a minimal in-process MonoFS backend for keg end-to-end tests.
type kegE2EBackend struct {
	mu    sync.Mutex
	repos []monoclient.WorkspaceRepository
	files map[string]string
}

func (b *kegE2EBackend) fileContent(path string) (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	c, ok := b.files[path]
	return c, ok
}

func (b *kegE2EBackend) isDir(path string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	prefix := strings.Trim(path, "/")
	if prefix == "" {
		return true
	}
	for repo := range b.dirsLocked() {
		if repo == prefix || strings.HasPrefix(repo, prefix+"/") {
			return true
		}
	}
	for f := range b.files {
		if strings.HasPrefix(f, prefix+"/") {
			return true
		}
	}
	return false
}

func (b *kegE2EBackend) dirsLocked() map[string]struct{} {
	dirs := make(map[string]struct{})
	addPath := func(p string) {
		parts := strings.Split(strings.Trim(p, "/"), "/")
		for i := 1; i < len(parts); i++ {
			dirs[strings.Join(parts[:i], "/")] = struct{}{}
		}
	}
	for _, r := range b.repos {
		addPath(r.DisplayPath)
	}
	for f := range b.files {
		addPath(f)
	}
	return dirs
}

func (b *kegE2EBackend) Lookup(ctx context.Context, path string) (*pb.LookupResponse, error) {
	resp := &pb.LookupResponse{}
	if _, ok := b.fileContent(strings.Trim(path, "/")); ok {
		resp.Found = true
		resp.Mode = 0644 | uint32(syscall.S_IFREG)
		return resp, nil
	}
	if b.isDir(path) {
		resp.Found = true
		resp.Mode = 0755 | uint32(syscall.S_IFDIR)
	}
	return resp, nil
}

func (b *kegE2EBackend) GetAttr(ctx context.Context, path string) (*pb.GetAttrResponse, error) {
	p := strings.Trim(path, "/")
	resp := &pb.GetAttrResponse{}
	if c, ok := b.fileContent(p); ok {
		resp.Found = true
		resp.Mode = 0644 | uint32(syscall.S_IFREG)
		resp.Size = uint64(len(c))
		return resp, nil
	}
	if b.isDir(p) {
		resp.Found = true
		resp.Mode = 0755 | uint32(syscall.S_IFDIR)
	}
	return resp, nil
}

func (b *kegE2EBackend) ReadDir(ctx context.Context, path string) ([]*pb.DirEntry, error) {
	return nil, nil
}

func (b *kegE2EBackend) Read(ctx context.Context, path string, offset, size int64) ([]byte, error) {
	if c, ok := b.fileContent(strings.Trim(path, "/")); ok {
		data := []byte(c)
		if size > 0 && offset+size < int64(len(data)) {
			return data[offset : offset+size], nil
		}
		if offset > 0 && offset < int64(len(data)) {
			return data[offset:], nil
		}
		return data, nil
	}
	return nil, status.Error(codes.NotFound, "not found: "+path)
}

func (b *kegE2EBackend) StatFS(ctx context.Context) (fsstat.Snapshot, error) {
	return fsstat.FromUsage(0, 0), nil
}
func (b *kegE2EBackend) QueryLogs(ctx context.Context, query string) ([]byte, error) { return nil, nil }
func (b *kegE2EBackend) WriteQueryLogs(ctx context.Context, query string, w io.Writer) error {
	return nil
}
func (b *kegE2EBackend) Close() error            { return nil }
func (b *kegE2EBackend) RecordOperation()        {}
func (b *kegE2EBackend) RecordBytesRead(n int64) {}
func (b *kegE2EBackend) RecordError()            {}
func (b *kegE2EBackend) IsGuardianVisible() bool { return true }

func (b *kegE2EBackend) ListWorkspaceRepositories(ctx context.Context) ([]monoclient.WorkspaceRepository, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]monoclient.WorkspaceRepository(nil), b.repos...), nil
}

func (b *kegE2EBackend) ResolveWorkspacePath(ctx context.Context, path string) (*monoclient.WorkspaceRepository, error) {
	trimmed := strings.Trim(path, "/")
	b.mu.Lock()
	defer b.mu.Unlock()
	var match *monoclient.WorkspaceRepository
	for i := range b.repos {
		r := b.repos[i]
		if trimmed != r.DisplayPath && !strings.HasPrefix(trimmed, r.DisplayPath+"/") {
			continue
		}
		if match == nil || len(r.DisplayPath) > len(match.DisplayPath) {
			c := r
			match = &c
		}
	}
	if match == nil {
		return nil, monoclient.ErrWorkspacePathNotFound
	}
	return match, nil
}

func (b *kegE2EBackend) PushWorkspaceCommitBundle(ctx context.Context, bundle *workspacebundle.SourceCommitBundle, pushMode pb.SourcePushMode) (*monoclient.WorkspaceSourcePushResult, error) {
	return nil, status.Error(codes.Unimplemented, "push not configured in e2e test")
}

func buildKegBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "keg")
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/keg")
	cmd.Dir = ".."
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("build keg binary: %v\n%s", err, out)
	}
	return bin
}

func runKeg(t *testing.T, bin, cwd string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = cwd
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	return buf.String(), err
}

func mustKeg(t *testing.T, bin, cwd string, args ...string) string {
	t.Helper()
	out, err := runKeg(t, bin, cwd, args...)
	if err != nil {
		t.Fatalf("keg %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func sessionWrite(t *testing.T, socket, monofsPath, content string) {
	t.Helper()
	client := &sessionapi.Client{SocketPath: socket}
	resp, err := client.SendRequest(sessionapi.SessionRequest{
		Action:  "write",
		Path:    monofsPath,
		Content: []byte(content),
		Mode:    0o644,
	})
	if err != nil {
		t.Fatalf("session write %s: %v", monofsPath, err)
	}
	if !resp.Success {
		t.Fatalf("session write %s: %s", monofsPath, resp.Error)
	}
}

func TestKegE2EWorkflow(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("KEG_CONFIG_DIR", filepath.Join(base, "config"))
	t.Setenv("KEG_STATE_DIR", filepath.Join(base, "state"))
	t.Setenv("KEG_CREDENTIALS_FILE", filepath.Join(base, "credentials.json"))

	files := map[string]string{
		"github.com/acme/repo/main.go":    "line1\nline2\nline3\n",
		"github.com/acme/repo/keep.txt":   "keep\n",
		"github.com/acme/other/readme.md": "other\n",
	}
	backend := &kegE2EBackend{
		repos: []monoclient.WorkspaceRepository{
			{StorageID: "repo-monofs", DisplayPath: "github.com/acme/repo", Source: "https://github.com/acme/repo.git", Ref: "main", CommitHash: "aaaa1111"},
			{StorageID: "repo-other", DisplayPath: "github.com/acme/other", Source: "https://github.com/acme/other.git", Ref: "main", CommitHash: "bbbb2222"},
		},
		files: files,
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	overlayBase := filepath.Join(base, "overlay")
	sessionMgr, err := fuse.NewSessionManager(overlayBase, logger)
	if err != nil {
		t.Fatalf("NewSessionManager: %v", err)
	}
	root := fuse.NewRootWithSession(backend, nil, sessionMgr, logger)
	if err := root.EnableVirtualMonorepo(); err != nil {
		t.Fatalf("EnableVirtualMonorepo: %v", err)
	}
	commitMgr := fuse.NewCommitManager(sessionMgr, backend, logger)
	commitMgr.SetWorkspaceManifest(root.WorkspaceManifest())
	commitMgr.SetPrincipalID("principal-e2e")
	handler, err := fuse.NewSessionSocketHandler(overlayBase, sessionMgr, commitMgr, logger)
	if err != nil {
		t.Fatalf("NewSessionSocketHandler: %v", err)
	}
	handler.SetPrincipalID("principal-e2e")
	handler.SetRootNode(root)
	handler.SetWorkspaceFS(fuse.NewWorkspaceFS(backend, sessionMgr, root.WorkspaceManifest(), logger))
	handler.SetDiffReader(fuse.DiffReaderFunc(func(ctx context.Context, path string) ([]byte, error) {
		if c, ok := backend.fileContent(path); ok {
			return []byte(c), nil
		}
		return nil, status.Error(codes.NotFound, "not found: "+path)
	}))
	handler.SetWorkspaceRefresher(fuse.WorkspaceRefresherFunc(func(ctx context.Context, repos []monoclient.WorkspaceRepository) (*monoclient.WorkspaceRefreshResult, error) {
		return &monoclient.WorkspaceRefreshResult{Requested: len(repos), Refreshed: len(repos)}, nil
	}))
	handler.Start()
	defer handler.Stop()
	socketPath := filepath.Join(overlayBase, "session.sock")

	mountDir := filepath.Join(base, "mnt")
	repoCwd := filepath.Join(mountDir, "github.com", "acme", "repo")
	otherCwd := filepath.Join(mountDir, "github.com", "acme", "other")
	for _, d := range []string{repoCwd, otherCwd} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := kegcli.UpdateMounts(func(reg *kegcli.MountRegistry) error {
		reg.Mounts = append(reg.Mounts, kegcli.MountRecord{
			Path: mountDir, Socket: socketPath, Overlay: overlayBase,
		})
		reg.DefaultMount = mountDir
		return nil
	}); err != nil {
		t.Fatalf("register mount: %v", err)
	}

	kegBin := buildKegBinary(t)

	// Clean initial status.
	if out := mustKeg(t, kegBin, repoCwd, "status"); !strings.Contains(out, "No active write session") && !strings.Contains(out, "Working tree clean") {
		t.Fatalf("initial status: %s", out)
	}

	// Simulate edits through the session socket (what FUSE writes produce).
	sessionWrite(t, socketPath, "github.com/acme/repo/main.go", "line1\nLOCAL\nline3\n")
	sessionWrite(t, socketPath, "github.com/acme/repo/new.go", "package main\n// new\n")
	sessionWrite(t, socketPath, "github.com/acme/other/readme.md", "other LOCAL\n")

	// Scoped status: repo status hides other repo's change.
	out := mustKeg(t, kegBin, repoCwd, "status", "--short")
	if !strings.Contains(out, "M github.com/acme/repo/main.go") || !strings.Contains(out, "A github.com/acme/repo/new.go") {
		t.Fatalf("repo status output: %s", out)
	}
	if strings.Contains(out, "other") {
		t.Fatalf("repo status leaked other repo changes: %s", out)
	}
	out = mustKeg(t, kegBin, otherCwd, "status", "--short")
	if !strings.Contains(out, "M github.com/acme/other/readme.md") {
		t.Fatalf("other status output: %s", out)
	}

	// Scoped diff.
	out = mustKeg(t, kegBin, repoCwd, "diff")
	if !strings.Contains(out, "+LOCAL") || strings.Contains(out, "other LOCAL") {
		t.Fatalf("repo diff output: %s", out)
	}

	// Partial staging and staged diff.
	mustKeg(t, kegBin, repoCwd, "add", "main.go")
	out = mustKeg(t, kegBin, repoCwd, "diff", "--staged")
	if !strings.Contains(out, "+LOCAL") || strings.Contains(out, "new.go") {
		t.Fatalf("staged diff output: %s", out)
	}

	// Commit within repo scope: commits main.go + auto-staged new.go, leaves
	// other repo changes alone.
	out = mustKeg(t, kegBin, repoCwd, "commit", "-m", "scoped commit")
	if !strings.Contains(out, "local commit") {
		t.Fatalf("commit output: %s", out)
	}
	out = mustKeg(t, kegBin, repoCwd, "status", "--short")
	if strings.TrimSpace(out) != "" {
		t.Fatalf("status after scoped commit = %q, want clean", out)
	}
	out = mustKeg(t, kegBin, otherCwd, "status", "--short")
	if !strings.Contains(out, "M github.com/acme/other/readme.md") {
		t.Fatalf("other repo changes should remain after scoped commit: %s", out)
	}

	// Scoped log and show.
	out = mustKeg(t, kegBin, repoCwd, "log", "--oneline")
	if !strings.Contains(out, "scoped commit") {
		t.Fatalf("repo log: %s", out)
	}
	fields := strings.Fields(out)
	if len(fields) == 0 {
		t.Fatalf("empty log: %s", out)
	}
	commitShort := fields[0]
	out = mustKeg(t, kegBin, repoCwd, "show", commitShort)
	if !strings.Contains(out, "scoped commit") || !strings.Contains(out, "main.go") || !strings.Contains(out, "new.go") {
		t.Fatalf("show output: %s", out)
	}
	out = mustKeg(t, kegBin, otherCwd, "log", "--oneline")
	if strings.Contains(out, "scoped commit") {
		t.Fatalf("other repo log should not include monofs commit (scoped): %s", out)
	}

	// Remote -v.
	out = mustKeg(t, kegBin, repoCwd, "remote", "-v")
	if !strings.Contains(out, "origin\tmonofs://"+filepath.Join(mountDir, "github.com/acme/repo")+" (fetch)") {
		t.Fatalf("remote origin output: %s", out)
	}
	if !strings.Contains(out, "backend\thttps://github.com/acme/repo.git (fetch)") {
		t.Fatalf("remote backend output: %s", out)
	}

	// Clean the other repo so branch operations see a clean workspace aside
	// from the committed repo delta.
	mustKeg(t, kegBin, otherCwd, "restore")

	// Lightweight branch create/switch, shelve/unshelve, undo.
	mustKeg(t, kegBin, repoCwd, "branch", "create", "feature")
	out = mustKeg(t, kegBin, repoCwd, "branch")
	if !strings.Contains(out, "feature") {
		t.Fatalf("branch list output: %s", out)
	}
	mustKeg(t, kegBin, repoCwd, "switch", "feature")
	sessionWrite(t, socketPath, "github.com/acme/repo/feature.go", "package main\n// feature\n")
	out = mustKeg(t, kegBin, repoCwd, "status", "--short")
	if !strings.Contains(out, "A github.com/acme/repo/feature.go") {
		t.Fatalf("feature status: %s", out)
	}
	mustKeg(t, kegBin, repoCwd, "shelve", "exp")
	out = mustKeg(t, kegBin, repoCwd, "status", "--short")
	if strings.TrimSpace(out) != "" {
		t.Fatalf("status after shelve = %q, want clean", out)
	}
	mustKeg(t, kegBin, repoCwd, "unshelve", "exp")
	out = mustKeg(t, kegBin, repoCwd, "status", "--short")
	if !strings.Contains(out, "A github.com/acme/repo/feature.go") {
		t.Fatalf("status after unshelve: %s", out)
	}
	// Undo unshelve -> feature.go gone and shelf restored.
	mustKeg(t, kegBin, repoCwd, "undo")
	out = mustKeg(t, kegBin, repoCwd, "status", "--short")
	if strings.Contains(out, "feature.go") {
		t.Fatalf("status after undo unshelve: %s", out)
	}
	mustKeg(t, kegBin, repoCwd, "unshelve", "exp")

	// Restore removes the restored feature file.
	mustKeg(t, kegBin, repoCwd, "restore", "feature.go")
	out = mustKeg(t, kegBin, repoCwd, "status", "--short")
	if strings.Contains(out, "feature.go") {
		t.Fatalf("status after restore: %s", out)
	}

	// Move/rename committed file new.go -> renamed.go and undo.
	mustKeg(t, kegBin, repoCwd, "mv", "new.go", "renamed.go")
	out = mustKeg(t, kegBin, repoCwd, "status", "--short")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	sort.Strings(lines)
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "renamed.go") || !strings.Contains(joined, "D  github.com/acme/repo/new.go") && !strings.Contains(joined, "D github.com/acme/repo/new.go") {
		t.Fatalf("status after mv: %s", out)
	}
	mustKeg(t, kegBin, repoCwd, "undo")
	out = mustKeg(t, kegBin, repoCwd, "status", "--short")
	if strings.Contains(out, "renamed.go") {
		t.Fatalf("status after undo mv: %s", out)
	}

	// Clone existing repo creates a symlink shortcut.
	workDir := filepath.Join(base, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	out = mustKeg(t, kegBin, workDir, "clone", "https://github.com/acme/repo")
	link := filepath.Join(workDir, "repo")
	target, err := os.Readlink(link)
	if err != nil {
		t.Fatalf("clone did not create symlink: %v\n%s", err, out)
	}
	wantTarget := filepath.Join(mountDir, "github.com", "acme", "repo")
	if filepath.Clean(target) != filepath.Clean(wantTarget) {
		t.Fatalf("clone target = %q, want %q", target, wantTarget)
	}

	// Op log lists operations.
	out = mustKeg(t, kegBin, repoCwd, "oplog")
	if !strings.Contains(out, "commit") || !strings.Contains(out, "shelve") {
		t.Fatalf("oplog output: %s", out)
	}

}
