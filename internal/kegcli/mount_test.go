package kegcli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/radryc/monofs/internal/kegauth"
	"github.com/radryc/monofs/pkg/authz"
)

func setupKegTestEnv(t *testing.T) {
	t.Helper()
	base := t.TempDir()
	t.Setenv("KEG_CONFIG_DIR", filepath.Join(base, "config"))
	t.Setenv("KEG_STATE_DIR", filepath.Join(base, "state"))
	credPath := filepath.Join(base, "credentials.json")
	t.Setenv("KEG_CREDENTIALS_FILE", credPath)
	now := time.Now()
	creds := &kegauth.Credentials{
		Router: "router.test:9090",
		Token:  &authz.TokenResponse{AccessToken: "token", TokenType: "Bearer", ExpiresIn: 3600, ObtainedAt: now.Unix()},
	}
	if err := kegauth.SaveCredentials(credPath, creds); err != nil {
		t.Fatalf("save creds: %v", err)
	}
}

// fakeClientScript is a tiny standalone session socket server used as a
// monofs-client stand-in for mount lifecycle tests.
const fakeClientScript = `#!/usr/bin/env python3
import json, os, signal, socket, sys, time
args = sys.argv[1:]
def arg(name):
    try:
        i = args.index(name)
        return args[i+1]
    except Exception:
        return None
overlay = arg("--overlay")
pidfile = os.environ.get("KEG_FAKE_PIDFILE", "")
if pidfile:
    with open(pidfile, "w") as f:
        f.write(str(os.getpid()))
sockpath = os.path.join(overlay, "session.sock")
try:
    os.unlink(sockpath)
except FileNotFoundError:
    pass
s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
s.bind(sockpath)
s.listen(16)
stop = False
def on_term(signum, frame):
    global stop
    stop = True
signal.signal(signal.SIGTERM, on_term)
s.settimeout(0.2)
while not stop:
    try:
        conn, _ = s.accept()
    except socket.timeout:
        continue
    except OSError:
        break
    try:
        data = b""
        conn.settimeout(1.0)
        while b"\n" not in data:
            chunk = conn.recv(65536)
            if not chunk:
                break
            data += chunk
        resp = {"success": True, "message": "ok"}
        conn.sendall((json.dumps(resp) + "\n").encode())
    finally:
        conn.close()
try:
    s.close()
except Exception:
    pass
try:
    os.unlink(sockpath)
except Exception:
    pass
`

func writeFakeClient(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "monofs-client-fake")
	if err := os.WriteFile(path, []byte(fakeClientScript), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestInitAndUnmountLifecycle(t *testing.T) {
	setupKegTestEnv(t)
	bin := writeFakeClient(t)
	mountDir := filepath.Join(t.TempDir(), "mnt")

	var out, errOut bytes.Buffer
	if err := Run([]string{"init", mountDir, "--client-binary", bin, "--wait", "5s"}, &out, &errOut); err != nil {
		t.Fatalf("init: %v\nstdout=%s\nstderr=%s", err, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "Initialized keg mount") {
		t.Fatalf("unexpected init output: %s", out.String())
	}
	reg, err := LoadMounts()
	if err != nil {
		t.Fatal(err)
	}
	if len(reg.Mounts) != 1 || reg.Mounts[0].Path != CanonicalPath(mountDir) {
		t.Fatalf("registry = %+v", reg)
	}
	rec := reg.Mounts[0]
	if rec.Socket == "" {
		t.Fatal("socket path not recorded")
	}
	if _, err := os.Stat(rec.Socket); err != nil {
		t.Fatalf("socket missing: %v", err)
	}

	// Idempotent init.
	out.Reset()
	if err := Run([]string{"init", mountDir, "--client-binary", bin, "--wait", "5s"}, &out, &errOut); err != nil {
		t.Fatalf("second init: %v", err)
	}
	if !strings.Contains(out.String(), "already initialized") {
		t.Fatalf("expected already initialized: %s", out.String())
	}

	// Mounts listing.
	out.Reset()
	if err := Run([]string{"mounts"}, &out, &errOut); err != nil {
		t.Fatalf("mounts: %v", err)
	}
	if !strings.Contains(out.String(), "running") {
		t.Fatalf("mounts output: %s", out.String())
	}

	// Resolve mount from inside the mount tree (directory need not exist yet).
	sub := filepath.Join(mountDir, "github.com", "acme", "repo")
	ctx, err := ResolveMountContext(ResolveOptions{DirFlag: sub})
	if err != nil {
		t.Fatalf("ResolveMountContext: %v", err)
	}
	if ctx.Mount == nil || CanonicalPath(ctx.Mount.Path) != CanonicalPath(mountDir) {
		t.Fatalf("resolved mount = %+v", ctx.Mount)
	}

	// Status in fake server should succeed.
	out.Reset()
	if err := Run([]string{"-C", sub, "status"}, &out, &errOut); err != nil {
		t.Fatalf("status: %v", err)
	}

	// Unmount.
	out.Reset()
	if err := Run([]string{"unmount", mountDir, "--wait", "5s"}, &out, &errOut); err != nil {
		t.Fatalf("unmount: %v", err)
	}
	reg, err = LoadMounts()
	if err != nil {
		t.Fatal(err)
	}
	if len(reg.Mounts) != 0 {
		t.Fatalf("mounts remaining after unmount: %+v", reg.Mounts)
	}
	if err := Run([]string{"unmount", mountDir}, &out, &errOut); err == nil {
		t.Fatal("expected error unmounting absent mount")
	}
}

func TestInitRequiresLogin(t *testing.T) {
	t.Setenv("KEG_CONFIG_DIR", filepath.Join(t.TempDir(), "config"))
	t.Setenv("KEG_STATE_DIR", filepath.Join(t.TempDir(), "state"))
	t.Setenv("KEG_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "missing.json"))
	t.Setenv("MONOFS_TOKEN", "")
	var out, errOut bytes.Buffer
	err := Run([]string{"init", filepath.Join(t.TempDir(), "mnt")}, &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "keg login") {
		t.Fatalf("err = %v, want login hint", err)
	}
}

func TestInitRefusesNonEmptyDir(t *testing.T) {
	setupKegTestEnv(t)
	bin := writeFakeClient(t)
	mountDir := filepath.Join(t.TempDir(), "mnt")
	if err := os.MkdirAll(mountDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mountDir, "keep.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if err := Run([]string{"init", mountDir, "--client-binary", bin, "--wait", "1s"}, &out, &errOut); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("err = %v, want not empty", err)
	}
}
