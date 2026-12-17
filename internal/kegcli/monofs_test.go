package kegcli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/radryc/monofs/internal/sessionapi"
)

func TestMonofsExtrasSessionCommands(t *testing.T) {
	setupCommandsEnv(t)
	mountDir := filepath.Join(t.TempDir(), "mnt")
	repoDir := filepath.Join(mountDir, "github.com", "acme", "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	var seen []sessionapi.SessionRequest
	server := startFakeSessionServer(t, func(req sessionapi.SessionRequest) sessionapi.SessionResponse {
		seen = append(seen, req)
		switch req.Action {
		case "read":
			return sessionapi.SessionResponse{Success: true, Content: []byte("hello\n")}
		case "write":
			return sessionapi.SessionResponse{Success: true, Message: "wrote 6 bytes"}
		case "list":
			return sessionapi.SessionResponse{Success: true, Entries: []sessionapi.FileStat{
				{Name: "file.txt", Path: req.Path + "/file.txt", Mode: 0o100644, Size: 6},
				{Name: "sub", Path: req.Path + "/sub", Mode: 0o040755, IsDir: true},
			}}
		case "stat":
			return sessionapi.SessionResponse{Success: true, Stat: &sessionapi.FileStat{Path: req.Path, Name: "file.txt", Mode: 0o100644, Size: 6}}
		case "mkdir":
			return sessionapi.SessionResponse{Success: true, Message: "created directory"}
		case "blobs-info":
			return sessionapi.SessionResponse{Success: true, SessionID: "s1", DepsInfo: &sessionapi.BlobsInfoData{
				TotalFiles: 1, TotalBytes: 10, Tools: []sessionapi.BlobsToolInfo{{Tool: "go", Files: 1, Bytes: 10}},
			}}
		case "push-blobs":
			return sessionapi.SessionResponse{Success: true, Message: "uploaded deps", Changes: 1}
		default:
			return sessionapi.SessionResponse{Success: false, Error: "unexpected action " + req.Action}
		}
	})
	registerFakeMount(t, server.socket, mountDir)

	run := func(args ...string) string {
		t.Helper()
		var out, errOut bytes.Buffer
		full := append([]string{"-C", repoDir, "monofs"}, args...)
		if err := Run(full, &out, &errOut); err != nil {
			t.Fatalf("keg %v: %v\n%s", full, err, errOut.String())
		}
		return out.String()
	}

	if got := run("read", "file.txt"); got != "hello\n" {
		t.Fatalf("read = %q", got)
	}
	if got := run("write", "file.txt", "--content", "hello\n"); !strings.Contains(got, "wrote 6 bytes") {
		t.Fatalf("write = %q", got)
	}
	if got := run("list"); !strings.Contains(got, "file.txt") || !strings.Contains(got, "sub/") {
		t.Fatalf("list = %q", got)
	}
	if got := run("stat", "file.txt"); !strings.Contains(got, "file.txt") {
		t.Fatalf("stat = %q", got)
	}
	if got := run("mkdir", "sub"); !strings.Contains(got, "created directory") {
		t.Fatalf("mkdir = %q", got)
	}
	if got := run("blobs-info"); !strings.Contains(got, "Total Files: 1") {
		t.Fatalf("blobs-info = %q", got)
	}
	if got := run("push-deps"); !strings.Contains(got, "uploaded deps") {
		t.Fatalf("push-deps = %q", got)
	}

	for _, req := range seen {
		if req.Action == "write" && req.Path != "github.com/acme/repo/file.txt" {
			t.Fatalf("write path = %q, want repo-scoped monofs path", req.Path)
		}
		if req.Action == "read" && req.Path != "github.com/acme/repo/file.txt" {
			t.Fatalf("read path = %q, want repo-scoped monofs path", req.Path)
		}
	}
}

func TestMonofsSetupCreatesDependencyDirs(t *testing.T) {
	setupCommandsEnv(t)
	mountDir := filepath.Join(t.TempDir(), "mnt")
	if err := os.MkdirAll(mountDir, 0o755); err != nil {
		t.Fatal(err)
	}
	server := startFakeSessionServer(t, func(req sessionapi.SessionRequest) sessionapi.SessionResponse {
		return sessionapi.SessionResponse{Success: true}
	})
	registerFakeMount(t, server.socket, mountDir)

	var out, errOut bytes.Buffer
	if err := Run([]string{"--mount", mountDir, "monofs", "setup", "--tools", "go", "--shell", "json"}, &out, &errOut); err != nil {
		t.Fatalf("monofs setup: %v\n%s", err, errOut.String())
	}
	text := out.String()
	if !strings.Contains(text, "GOMODCACHE") || !strings.Contains(text, "GOPATH") {
		t.Fatalf("setup output = %s", text)
	}
	for _, rel := range []string{"dependency/go/mod", "dependency/go/path"} {
		if st, err := os.Stat(filepath.Join(mountDir, rel)); err != nil || !st.IsDir() {
			t.Fatalf("expected cache dir %s: %v", rel, err)
		}
	}
}
