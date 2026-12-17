package kegcli

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/kegauth"
	"github.com/radryc/monofs/internal/sessionapi"
	"github.com/radryc/monofs/pkg/authz"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// fakeSessionServer serves a programmable subset of session socket actions.
type fakeSessionServer struct {
	t      *testing.T
	ln     net.Listener
	socket string
	handle func(req sessionapi.SessionRequest) sessionapi.SessionResponse
}

func startFakeSessionServer(t *testing.T, handle func(sessionapi.SessionRequest) sessionapi.SessionResponse) *fakeSessionServer {
	t.Helper()
	dir := t.TempDir()
	socket := filepath.Join(dir, "session.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &fakeSessionServer{t: t, ln: ln, socket: socket, handle: handle}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				var req sessionapi.SessionRequest
				if err := json.NewDecoder(c).Decode(&req); err != nil {
					return
				}
				resp := s.handle(req)
				_ = json.NewEncoder(c).Encode(resp)
			}(conn)
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return s
}

func registerFakeMount(t *testing.T, socket, mountDir string) {
	t.Helper()
	if err := UpdateMounts(func(r *MountRegistry) error {
		r.Mounts = append(r.Mounts, MountRecord{Path: mountDir, Socket: socket, PID: 999999})
		r.DefaultMount = mountDir
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func setupCommandsEnv(t *testing.T) {
	t.Helper()
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("KEG_CONFIG_DIR", filepath.Join(base, "config"))
	t.Setenv("KEG_STATE_DIR", filepath.Join(base, "state"))
	credPath := filepath.Join(base, "credentials.json")
	t.Setenv("KEG_CREDENTIALS_FILE", credPath)
	now := time.Now()
	if err := kegauth.SaveCredentials(credPath, &kegauth.Credentials{
		Router: "router.test:9090",
		Token:  &authz.TokenResponse{AccessToken: "token", TokenType: "Bearer", ExpiresIn: 3600, ObtainedAt: now.Unix()},
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRemoteVerboseShowsMonofsAndBackend(t *testing.T) {
	setupCommandsEnv(t)
	mountDir := filepath.Join(t.TempDir(), "mnt")
	server := startFakeSessionServer(t, func(req sessionapi.SessionRequest) sessionapi.SessionResponse {
		if req.Action == "refs" {
			return sessionapi.SessionResponse{Success: true, WorkspaceRefs: []sessionapi.WorkspaceRef{
				{DisplayPath: "github.com/acme/repo", Ref: "main", CommitHash: "abcdef1234567890", Source: "https://github.com/acme/repo"},
				{DisplayPath: "github.com/acme/other", Ref: "main", CommitHash: "1111111111111111"},
			}}
		}
		return sessionapi.SessionResponse{Success: false, Error: "unknown action"}
	})
	registerFakeMount(t, server.socket, mountDir)

	// At the mount root, all repos are shown.
	var out, errOut bytes.Buffer
	if err := Run([]string{"-C", mountDir, "remote", "-v"}, &out, &errOut); err != nil {
		t.Fatalf("remote -v: %v", err)
	}
	text := out.String()
	if !strings.Contains(text, "origin\tmonofs://"+filepath.Join(mountDir, "github.com/acme/repo")+" (fetch)") {
		t.Fatalf("missing origin line: %s", text)
	}
	if !strings.Contains(text, "backend\thttps://github.com/acme/repo (fetch)") {
		t.Fatalf("missing backend line: %s", text)
	}
	if strings.Contains(text, "backend\thttps://github.com/acme/other") {
		t.Fatalf("unexpected backend for repo without source: %s", text)
	}

	// From inside a repository only that repo is shown.
	out.Reset()
	if err := Run([]string{"-C", filepath.Join(mountDir, "github.com/acme/repo"), "remote", "-v"}, &out, &errOut); err != nil {
		t.Fatalf("remote -v in repo: %v", err)
	}
	if strings.Contains(out.String(), "acme/other") || !strings.Contains(out.String(), "acme/repo") {
		t.Fatalf("repo scoping wrong: %s", out.String())
	}
}

func TestStatusAndAutoStageCommit(t *testing.T) {
	setupCommandsEnv(t)
	mountDir := filepath.Join(t.TempDir(), "mnt")
	repoDir := filepath.Join(mountDir, "github.com/acme/repo")
	subDir := filepath.Join(repoDir, "pkg")
	calls := make([]string, 0)
	staged := false
	server := startFakeSessionServer(t, func(req sessionapi.SessionRequest) sessionapi.SessionResponse {
		calls = append(calls, req.Action)
		switch req.Action {
		case "status":
			if req.PathPrefix != "github.com/acme/repo/pkg" {
				t.Errorf("status PathPrefix = %q, want github.com/acme/repo/pkg", req.PathPrefix)
			}
			resp := sessionapi.SessionResponse{Success: true, SessionID: "s1"}
			if !staged {
				resp.ChangeList = []sessionapi.ChangeInfo{{Type: "modify", Path: "github.com/acme/repo/pkg/a.go"}}
			} else {
				resp.StagedChangeList = []sessionapi.ChangeInfo{{Type: "modify", Path: "github.com/acme/repo/pkg/a.go"}}
			}
			return resp
		case "add":
			staged = true
			if len(req.Paths) != 1 || req.Paths[0] != "github.com/acme/repo/pkg/a.go" {
				t.Errorf("add paths = %v", req.Paths)
			}
			return sessionapi.SessionResponse{Success: true, StagedChanges: 1}
		case "commit":
			if req.LogicalCommitMessage != "fix tests" {
				t.Errorf("commit message = %q", req.LogicalCommitMessage)
			}
			if req.PathPrefix != "github.com/acme/repo/pkg" {
				t.Errorf("commit PathPrefix = %q, want github.com/acme/repo/pkg", req.PathPrefix)
			}
			return sessionapi.SessionResponse{Success: true, Message: "created local commit local-abc with 1 staged change(s)"}
		case "branch":
			return sessionapi.SessionResponse{Success: true, CurrentBranch: "feature"}
		default:
			return sessionapi.SessionResponse{Success: false, Error: "unknown"}
		}
	})
	registerFakeMount(t, server.socket, mountDir)

	var out, errOut bytes.Buffer
	if err := Run([]string{"-C", subDir, "status"}, &out, &errOut); err != nil {
		t.Fatalf("status: %v", err)
	}
	if !strings.Contains(out.String(), "On branch feature") || !strings.Contains(out.String(), "M github.com/acme/repo/pkg/a.go") {
		t.Fatalf("status output: %s", out.String())
	}

	out.Reset()
	calls = nil
	if err := Run([]string{"-C", subDir, "commit", "-m", "fix tests"}, &out, &errOut); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if !strings.Contains(out.String(), "local-abc") {
		t.Fatalf("commit output: %s", out.String())
	}
	if len(calls) < 3 || calls[0] != "status" || calls[1] != "add" || calls[2] != "commit" {
		t.Fatalf("unexpected call sequence: %v", calls)
	}
}

func TestMonofsPathScoping(t *testing.T) {
	setupCommandsEnv(t)
	mountDir := filepath.Join(t.TempDir(), "mnt")
	ctx := &MountContext{
		MountRoot: CanonicalPath(mountDir),
		Cwd:       CanonicalPath(filepath.Join(mountDir, "github.com/acme/repo/pkg")),
	}
	cases := []struct {
		arg  string
		want string
	}{
		{".", "github.com/acme/repo/pkg"},
		{"a.go", "github.com/acme/repo/pkg/a.go"},
		{"..", "github.com/acme/repo"},
		{filepath.Join(mountDir, "github.com/acme/repo/x.txt"), "github.com/acme/repo/x.txt"},
	}
	for _, tc := range cases {
		got, err := ctx.MonofsPath(tc.arg)
		if err != nil {
			t.Fatalf("MonofsPath(%q): %v", tc.arg, err)
		}
		if got != tc.want {
			t.Fatalf("MonofsPath(%q) = %q, want %q", tc.arg, got, tc.want)
		}
	}
	if _, err := ctx.MonofsPath("../../../../../etc/passwd"); err == nil {
		t.Fatal("expected outside-mount path to fail")
	}
}

type fakeCloneRouter struct {
	pb.UnimplementedMonoFSRouterServer
	source string
	ref    string
	auth   string
}

func (s *fakeCloneRouter) IngestRepository(req *pb.IngestRequest, stream pb.MonoFSRouter_IngestRepositoryServer) error {
	s.source = req.Source
	s.ref = req.Ref
	if md, ok := metadata.FromIncomingContext(stream.Context()); ok {
		if vals := md.Get("authorization"); len(vals) > 0 {
			s.auth = vals[0]
		}
	}
	_ = stream.Send(&pb.IngestProgress{Stage: pb.IngestProgress_CLONING, Message: "cloning repo"})
	_ = stream.Send(&pb.IngestProgress{Stage: pb.IngestProgress_COMPLETED, Message: "ingested", FilesProcessed: 3, Success: true})
	return nil
}

func startFakeCloneRouter(t *testing.T, srv *fakeCloneRouter) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := grpc.NewServer()
	pb.RegisterMonoFSRouterServer(s, srv)
	go func() { _ = s.Serve(ln) }()
	t.Cleanup(func() {
		s.Stop()
		ln.Close()
	})
	return ln.Addr().String()
}

func TestCloneExistingRepoCreatesShortcut(t *testing.T) {
	setupCommandsEnv(t)
	mountDir := filepath.Join(t.TempDir(), "mnt")
	workDir := filepath.Join(t.TempDir(), "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	server := startFakeSessionServer(t, func(req sessionapi.SessionRequest) sessionapi.SessionResponse {
		if req.Action == "refs" {
			return sessionapi.SessionResponse{Success: true, WorkspaceRefs: []sessionapi.WorkspaceRef{
				{DisplayPath: "github.com/acme/repo", Ref: "main", CommitHash: "abc", Source: "https://github.com/acme/repo.git"},
			}}
		}
		return sessionapi.SessionResponse{Success: true}
	})
	registerFakeMount(t, server.socket, mountDir)

	var out, errOut bytes.Buffer
	if err := Run([]string{"-C", workDir, "clone", "https://github.com/acme/repo"}, &out, &errOut); err != nil {
		t.Fatalf("clone: %v\nstdout=%s\nstderr=%s", err, out.String(), errOut.String())
	}
	link := filepath.Join(workDir, "repo")
	target, err := os.Readlink(link)
	if err != nil {
		t.Fatalf("Readlink: %v", err)
	}
	want := filepath.Join(CanonicalPath(mountDir), "github.com", "acme", "repo")
	if filepath.Clean(target) != filepath.Clean(want) {
		t.Fatalf("symlink target = %q, want %q", target, want)
	}
	if !strings.Contains(out.String(), "Cloned github.com/acme/repo") {
		t.Fatalf("output = %s", out.String())
	}
	// Second clone of same dir must refuse.
	if err := Run([]string{"-C", workDir, "clone", "https://github.com/acme/repo"}, &bytes.Buffer{}, &errOut); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("second clone err = %v", err)
	}
}

func TestCloneMissingRepoIngestsAndReloads(t *testing.T) {
	setupCommandsEnv(t)
	mountDir := filepath.Join(t.TempDir(), "mnt")
	workDir := filepath.Join(t.TempDir(), "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	router := &fakeCloneRouter{}
	routerAddr := startFakeCloneRouter(t, router)
	// Point credentials at the fake router.
	credPath, _ := CredentialsPath()
	creds, err := kegauth.LoadCredentials(credPath)
	if err != nil {
		t.Fatal(err)
	}
	creds.Router = routerAddr
	if err := kegauth.SaveCredentials(credPath, creds); err != nil {
		t.Fatal(err)
	}

	reloaded := false
	server := startFakeSessionServer(t, func(req sessionapi.SessionRequest) sessionapi.SessionResponse {
		switch req.Action {
		case "refs":
			if !reloaded {
				return sessionapi.SessionResponse{Success: true, WorkspaceRefs: []sessionapi.WorkspaceRef{
					{DisplayPath: "github.com/acme/other", Ref: "main", CommitHash: "abc"},
				}}
			}
			return sessionapi.SessionResponse{Success: true, WorkspaceRefs: []sessionapi.WorkspaceRef{
				{DisplayPath: "github.com/acme/other", Ref: "main", CommitHash: "abc"},
				{DisplayPath: "github.com/acme/repo", Ref: "main", CommitHash: "def", Source: "https://github.com/acme/repo.git"},
			}}
		case "reload":
			reloaded = true
			return sessionapi.SessionResponse{Success: true, Message: "reloaded"}
		default:
			return sessionapi.SessionResponse{Success: true}
		}
	})
	registerFakeMount(t, server.socket, mountDir)
	if err := UpdateMounts(func(r *MountRegistry) error {
		for i := range r.Mounts {
			if CanonicalPath(r.Mounts[i].Path) == CanonicalPath(mountDir) {
				r.Mounts[i].Router = routerAddr
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	if err := Run([]string{"-C", workDir, "clone", "https://github.com/acme/repo/tree/feature/x", "myrepo"}, &out, &errOut); err != nil {
		t.Fatalf("clone missing: %v\nstdout=%s\nstderr=%s", err, out.String(), errOut.String())
	}
	if router.source != "https://github.com/acme/repo.git" || router.ref != "feature/x" {
		t.Fatalf("ingest request source=%q ref=%q", router.source, router.ref)
	}
	if router.auth != "Bearer token" {
		t.Fatalf("ingest auth = %q", router.auth)
	}
	if !reloaded {
		t.Fatal("expected workspace reload after ingest")
	}
	link := filepath.Join(workDir, "myrepo")
	target, err := os.Readlink(link)
	if err != nil {
		t.Fatalf("Readlink: %v", err)
	}
	if !strings.HasSuffix(target, filepath.Join("github.com", "acme", "repo")) {
		t.Fatalf("symlink target = %q", target)
	}
	if !strings.Contains(out.String(), "not in the workspace") {
		t.Fatalf("output = %s", out.String())
	}
	_ = context.Background()
}

func TestCloneInsideMountReportsExistingPath(t *testing.T) {
	setupCommandsEnv(t)
	mountDir := filepath.Join(t.TempDir(), "mnt")
	if err := os.MkdirAll(filepath.Join(mountDir, "github.com", "acme", "repo"), 0o755); err != nil {
		t.Fatal(err)
	}
	server := startFakeSessionServer(t, func(req sessionapi.SessionRequest) sessionapi.SessionResponse {
		if req.Action == "refs" {
			return sessionapi.SessionResponse{Success: true, WorkspaceRefs: []sessionapi.WorkspaceRef{
				{DisplayPath: "github.com/acme/repo", Ref: "main", CommitHash: "abc", Source: "https://github.com/acme/repo.git"},
			}}
		}
		return sessionapi.SessionResponse{Success: true}
	})
	registerFakeMount(t, server.socket, mountDir)
	var out, errOut bytes.Buffer
	if err := Run([]string{"-C", mountDir, "clone", "https://github.com/acme/repo"}, &out, &errOut); err != nil {
		t.Fatalf("clone in mount: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "already available at") {
		t.Fatalf("clone output = %s", out.String())
	}
	if _, err := os.Lstat(filepath.Join(mountDir, "repo")); !os.IsNotExist(err) {
		t.Fatalf("unexpected symlink created inside mount: %v", err)
	}
}

func TestCommitWithExplicitPathsAndEditorHelpers(t *testing.T) {
	setupCommandsEnv(t)
	mountDir := filepath.Join(t.TempDir(), "mnt")
	for _, d := range []string{"github.com/acme/a", "github.com/acme/b"} {
		if err := os.MkdirAll(filepath.Join(mountDir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var addReq, commitReq *sessionapi.SessionRequest
	server := startFakeSessionServer(t, func(req sessionapi.SessionRequest) sessionapi.SessionResponse {
		r := req
		switch req.Action {
		case "add":
			addReq = &r
			return sessionapi.SessionResponse{Success: true, StagedChanges: len(req.Paths)}
		case "commit":
			commitReq = &r
			return sessionapi.SessionResponse{Success: true, Message: "created local commit"}
		default:
			return sessionapi.SessionResponse{Success: true}
		}
	})
	registerFakeMount(t, server.socket, mountDir)
	var out, errOut bytes.Buffer
	if err := Run([]string{"-C", mountDir, "commit", "github.com/acme/a/a.go", "github.com/acme/b/b.go", "-m", "multi"}, &out, &errOut); err != nil {
		t.Fatalf("commit paths: %v\n%s", err, out.String())
	}
	if addReq == nil || len(addReq.Paths) != 2 {
		t.Fatalf("add request = %+v", addReq)
	}
	if commitReq == nil || len(commitReq.Paths) != 2 || commitReq.PathPrefix != "" {
		t.Fatalf("commit request = %+v", commitReq)
	}
	if got := stripCommitComments("\n# comment\nhello\nworld\n# tail\n"); got != "hello\nworld" {
		t.Fatalf("stripCommitComments = %q", got)
	}
	if got := stripCommitComments("# only comments\n"); got != "" {
		t.Fatalf("strip comments empty = %q", got)
	}
}

func TestResolveCommandSendsSide(t *testing.T) {
	setupCommandsEnv(t)
	mountDir := filepath.Join(t.TempDir(), "mnt")
	repoDir := filepath.Join(mountDir, "github.com", "acme", "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	var resolveReq *sessionapi.SessionRequest
	server := startFakeSessionServer(t, func(req sessionapi.SessionRequest) sessionapi.SessionResponse {
		if req.Action == "resolve" {
			r := req
			resolveReq = &r
			return sessionapi.SessionResponse{Success: true, Message: "resolved 1 conflict(s) using ours"}
		}
		return sessionapi.SessionResponse{Success: true}
	})
	registerFakeMount(t, server.socket, mountDir)
	var out, errOut bytes.Buffer
	if err := Run([]string{"-C", repoDir, "resolve", "--ours", "file.go", "--no-stage"}, &out, &errOut); err != nil {
		t.Fatalf("resolve: %v\n%s", err, out.String())
	}
	if resolveReq == nil || resolveReq.Side != "ours" || resolveReq.Staged || len(resolveReq.Paths) != 1 || resolveReq.Paths[0] != "github.com/acme/repo/file.go" {
		t.Fatalf("resolve request = %+v", resolveReq)
	}
	if !strings.Contains(out.String(), "resolved 1 conflict") {
		t.Fatalf("resolve output = %s", out.String())
	}
	if err := Run([]string{"-C", repoDir, "resolve", "file.go"}, &bytes.Buffer{}, &errOut); err == nil || !strings.Contains(err.Error(), "--ours") {
		t.Fatalf("expected missing side error, got %v", err)
	}
}
