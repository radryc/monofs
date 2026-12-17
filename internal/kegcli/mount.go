package kegcli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/radryc/monofs/internal/kegauth"
	"github.com/radryc/monofs/internal/sessionapi"
)

// MountContext is the resolved workspace context for a keg command.
type MountContext struct {
	Mount     *MountRecord
	Socket    string
	MountRoot string // canonical mount root (empty if invoked with --socket only)
	Cwd       string // canonical current working directory (or -C directory)
}

// ResolveOptions carries global invocation flags.
type ResolveOptions struct {
	MountFlag  string
	SocketFlag string
	DirFlag    string
}

// ResolveMountContext locates the mount and session socket for a command.
func ResolveMountContext(opts ResolveOptions) (*MountContext, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("determine working directory: %w", err)
	}
	if strings.TrimSpace(opts.DirFlag) != "" {
		dir := opts.DirFlag
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(cwd, dir)
		}
		abs, err := filepath.Abs(dir)
		if err != nil {
			return nil, fmt.Errorf("resolve -C directory: %w", err)
		}
		cwd = abs
	}
	cctx := &MountContext{Cwd: cwd}

	reg, err := LoadMounts()
	if err != nil {
		return nil, err
	}

	if strings.TrimSpace(opts.MountFlag) != "" {
		abs, err := NormalizePath(opts.MountFlag)
		if err != nil {
			return nil, err
		}
		if rec := reg.FindMountByPath(abs); rec != nil {
			cctx.Mount = rec
			cctx.MountRoot = CanonicalPath(rec.Path)
		} else {
			// Allow --mount with an explicit --socket even if unregistered.
			if strings.TrimSpace(opts.SocketFlag) == "" {
				return nil, fmt.Errorf("no keg mount initialized at %s (run 'keg init %s')", abs, abs)
			}
			cctx.MountRoot = CanonicalPath(abs)
		}
	} else if rec := reg.FindMountByPrefix(cwd); rec != nil {
		cctx.Mount = rec
		cctx.MountRoot = CanonicalPath(rec.Path)
	} else if strings.TrimSpace(opts.SocketFlag) == "" {
		if rec := reg.FindMountByPath(reg.DefaultMount); rec != nil {
			cctx.Mount = rec
			cctx.MountRoot = CanonicalPath(rec.Path)
		}
	}

	switch {
	case strings.TrimSpace(opts.SocketFlag) != "":
		cctx.Socket = opts.SocketFlag
	case cctx.Mount != nil && strings.TrimSpace(cctx.Mount.Socket) != "":
		cctx.Socket = cctx.Mount.Socket
	case strings.TrimSpace(os.Getenv("KEG_SOCKET")) != "":
		cctx.Socket = os.Getenv("KEG_SOCKET")
	default:
		return nil, fmt.Errorf("no keg mount found for %s (run 'keg login' then 'keg init <path>')", cwd)
	}
	return cctx, nil
}

// Client returns a session socket client for this context.
func (c *MountContext) Client() *sessionapi.Client {
	return &sessionapi.Client{SocketPath: c.Socket}
}

// MonofsPath converts a user-supplied path (relative to cwd or absolute) into
// a mount-relative monofs path. "." is allowed and yields the cwd-relative
// prefix (possibly empty at the mount root).
func (c *MountContext) MonofsPath(arg string) (string, error) {
	if c.MountRoot == "" {
		return strings.Trim(strings.TrimPrefix(arg, "./"), "/"), nil
	}
	cwd := CanonicalPath(c.Cwd)
	root := c.MountRoot
	relCwd, err := filepath.Rel(root, cwd)
	if err != nil || strings.HasPrefix(relCwd, ".."+string(filepath.Separator)) || relCwd == ".." {
		return "", fmt.Errorf("current directory %s is outside keg mount %s", cwd, root)
	}
	if relCwd == "." {
		relCwd = ""
	}
	arg = strings.TrimSpace(arg)
	if arg == "" || arg == "." {
		return filepath.ToSlash(relCwd), nil
	}
	if filepath.IsAbs(arg) || strings.HasPrefix(arg, "/") {
		resolved := CanonicalPath(arg)
		rel, err := filepath.Rel(root, resolved)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("path %s is outside keg mount %s", arg, root)
		}
		if rel == "." {
			return "", nil
		}
		return filepath.ToSlash(rel), nil
	}
	joined := filepath.Clean(filepath.Join(cwd, arg))
	rel, err := filepath.Rel(root, joined)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %s is outside keg mount %s", arg, root)
	}
	if rel == "." {
		return "", nil
	}
	return filepath.ToSlash(rel), nil
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	if err != nil && !errors.Is(err, syscall.EPERM) {
		return false
	}
	// On Linux, treat zombies as exited (they cannot be unmounted and would
	// otherwise block unmount until reaped).
	if data, readErr := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); readErr == nil {
		if i := strings.LastIndex(string(data), ")"); i >= 0 && i+1 < len(data) {
			fields := strings.Fields(string(data)[i+1:])
			if len(fields) > 0 && fields[0] == "Z" {
				return false
			}
		}
	}
	return true
}

func waitForSocket(socketPath string, pid int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	client := sessionapi.Client{SocketPath: socketPath}
	var lastErr error
	for time.Now().Before(deadline) {
		if pid > 0 && !processAlive(pid) {
			return fmt.Errorf("monofs-client exited before the session socket became ready")
		}
		if _, err := client.SendRequest(sessionapi.SessionRequest{Action: "status"}); err == nil {
			return nil
		} else {
			lastErr = err
		}
		time.Sleep(150 * time.Millisecond)
	}
	if lastErr != nil {
		return fmt.Errorf("timed out waiting for session socket %s: %w", socketPath, lastErr)
	}
	return fmt.Errorf("timed out waiting for session socket %s", socketPath)
}

func tailFile(path string, maxBytes int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return ""
	}
	size := st.Size()
	offset := int64(0)
	if size > maxBytes {
		offset = size - maxBytes
	}
	buf := make([]byte, size-offset)
	n, _ := f.ReadAt(buf, offset)
	return strings.TrimSpace(string(buf[:n]))
}

func findClientBinary(flagValue string) (string, error) {
	if v := strings.TrimSpace(flagValue); v != "" {
		return v, nil
	}
	if v := strings.TrimSpace(os.Getenv("KEG_CLIENT_BINARY")); v != "" {
		return v, nil
	}
	if p, err := exec.LookPath("monofs-client"); err == nil {
		return p, nil
	}
	if exe, err := os.Executable(); err == nil {
		candidate := filepath.Join(filepath.Dir(exe), "monofs-client")
		if _, statErr := os.Stat(candidate); statErr == nil {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("monofs-client binary not found in PATH (use --client-binary or KEG_CLIENT_BINARY)")
}

func runInit(args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(errOut)
	router := fs.String("router", "", "MonoFS router address (default from config/credentials)")
	clientBinary := fs.String("client-binary", "", "Path to monofs-client binary")
	overlayFlag := fs.String("overlay", "", "Override overlay directory (default per-mount state dir)")
	useExternal := fs.Bool("use-external-addrs", false, "Request router-advertised external node addresses")
	waitTimeout := fs.Duration("wait", 30*time.Second, "How long to wait for the mount/session socket")
	force := fs.Bool("force", false, "Allow using a non-empty mount directory")
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return usageError("usage: keg init <mount-path> [--router addr] [--client-binary path]")
	}
	mountPath, err := NormalizePath(fs.Arg(0))
	if err != nil {
		return err
	}
	cfg, err := LoadConfig()
	if err != nil {
		return err
	}

	// Already initialized?
	reg, err := LoadMounts()
	if err != nil {
		return err
	}
	if existing := reg.FindMountByPath(mountPath); existing != nil {
		if existing.PID > 0 && processAlive(existing.PID) {
			if _, pingErr := (&sessionapi.Client{SocketPath: existing.Socket}).SendRequest(sessionapi.SessionRequest{Action: "status"}); pingErr == nil {
				fmt.Fprintf(out, "Mount already initialized at %s (pid %d)\n", existing.Path, existing.PID)
				fmt.Fprintf(out, "Socket: %s\n", existing.Socket)
				return nil
			}
		}
		// Stale record; remove it so init can proceed.
		_ = UpdateMounts(func(r *MountRegistry) error {
			filtered := r.Mounts[:0]
			for _, m := range r.Mounts {
				if CanonicalPath(m.Path) != CanonicalPath(mountPath) {
					filtered = append(filtered, m)
				}
			}
			r.Mounts = filtered
			if CanonicalPath(r.DefaultMount) == CanonicalPath(mountPath) {
				r.DefaultMount = ""
			}
			return nil
		})
	}

	// Resolve router.
	effectiveRouter := strings.TrimSpace(*router)
	if effectiveRouter == "" {
		effectiveRouter = strings.TrimSpace(cfg.Router)
	}
	credsPath, err := CredentialsPath()
	if err != nil {
		return err
	}
	var creds *kegauth.Credentials
	if c, err := kegauth.LoadCredentials(credsPath); err == nil {
		creds = c
		if effectiveRouter == "" {
			effectiveRouter = strings.TrimSpace(c.Router)
		}
	}
	if effectiveRouter == "" {
		effectiveRouter = strings.TrimSpace(os.Getenv("KEG_ROUTER"))
	}
	if effectiveRouter == "" {
		effectiveRouter = "localhost:9090"
	}
	staticToken := strings.TrimSpace(os.Getenv("MONOFS_TOKEN"))
	if creds == nil && staticToken == "" {
		return fmt.Errorf("not logged in: run 'keg login' first (or set MONOFS_TOKEN for break-glass access)")
	}

	// Prepare mountpoint.
	if err := os.MkdirAll(mountPath, 0o755); err != nil {
		return fmt.Errorf("create mountpoint %s: %w", mountPath, err)
	}
	if entries, err := os.ReadDir(mountPath); err == nil && len(entries) > 0 && !*force {
		// A mounted directory can appear non-empty via its virtual entries;
		// if it is actually a mountpoint or has a stale synthetic manifest we
		// only allow empty directories for fresh init.
		return fmt.Errorf("mountpoint %s is not empty (use --force to override)", mountPath)
	}

	stateDir, err := MountStateDir(mountPath)
	if err != nil {
		return err
	}
	overlayDir := filepath.Join(stateDir, "overlay")
	if strings.TrimSpace(*overlayFlag) != "" {
		overlayDir, err = NormalizePath(*overlayFlag)
		if err != nil {
			return err
		}
	}
	cacheDir := filepath.Join(stateDir, "cache")
	logFile := filepath.Join(stateDir, "client.log")
	pidFile := filepath.Join(stateDir, "client.pid")
	socketPath := filepath.Join(overlayDir, "session.sock")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}
	if err := os.MkdirAll(overlayDir, 0o700); err != nil {
		return fmt.Errorf("create overlay dir: %w", err)
	}

	bin, err := findClientBinary(*clientBinary)
	if err != nil {
		return err
	}
	argsList := []string{
		"--mount", mountPath,
		"--router", effectiveRouter,
		"--writable",
		"--virtual-monorepo",
		"--overlay", overlayDir,
		"--cache", cacheDir,
	}
	if creds != nil {
		argsList = append(argsList, "--token-file", credsPath)
	} else if staticToken != "" {
		argsList = append(argsList, "--token", staticToken)
	}
	if *useExternal || cfg.UseExternalAddrs {
		argsList = append(argsList, "--use-external-addrs")
	}
	for _, inc := range cfg.Include {
		argsList = append(argsList, "--include", inc)
	}
	for _, exc := range cfg.Exclude {
		argsList = append(argsList, "--exclude", exc)
	}

	logHandle, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("open client log: %w", err)
	}
	cmd := exec.Command(bin, argsList...)
	cmd.Stdout = logHandle
	cmd.Stderr = logHandle
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		logHandle.Close()
		return fmt.Errorf("start monofs-client: %w", err)
	}
	pid := cmd.Process.Pid
	_ = os.WriteFile(pidFile, []byte(fmt.Sprintf("%d\n", pid)), 0o600)

	readyErr := waitForSocket(socketPath, pid, *waitTimeout)
	if readyErr != nil {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		logHandle.Close()
		_ = os.Remove(pidFile)
		if tail := tailFile(logFile, 4096); tail != "" {
			return fmt.Errorf("%w\n--- monofs-client log (%s) ---\n%s", readyErr, logFile, tail)
		}
		return fmt.Errorf("%w (log: %s)", readyErr, logFile)
	}
	// Reap the child if this process stays alive long enough (e.g. tests);
	// normal CLI invocations exit immediately and the child is reparented.
	go func() { _ = cmd.Wait() }()
	logHandle.Close()

	record := MountRecord{
		Path:         mountPath,
		Router:       effectiveRouter,
		Overlay:      overlayDir,
		Socket:       socketPath,
		PID:          pid,
		ClientBinary: bin,
		LogFile:      logFile,
		StartedAt:    time.Now().UTC(),
	}
	if err := UpdateMounts(func(r *MountRegistry) error {
		r.Mounts = append(r.Mounts, record)
		if r.DefaultMount == "" {
			r.DefaultMount = mountPath
		}
		return nil
	}); err != nil {
		_ = syscall.Kill(pid, syscall.SIGTERM)
		return err
	}
	if cfg.DefaultMount == "" {
		cfg.DefaultMount = mountPath
		_ = SaveConfig(cfg)
	}

	fmt.Fprintf(out, "Initialized keg mount at %s\n", mountPath)
	fmt.Fprintf(out, "  router: %s\n", effectiveRouter)
	fmt.Fprintf(out, "  socket: %s\n", socketPath)
	fmt.Fprintf(out, "  pid:    %d\n", pid)
	fmt.Fprintf(out, "  log:    %s\n", logFile)
	fmt.Fprintf(out, "\nNext: cd %s && keg status\n", mountPath)
	return nil
}

func runUnmount(args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("unmount", flag.ContinueOnError)
	fs.SetOutput(errOut)
	force := fs.Bool("force", false, "Force kill the client if it does not exit")
	timeout := fs.Duration("wait", 10*time.Second, "How long to wait for the client to exit")
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	reg, err := LoadMounts()
	if err != nil {
		return err
	}
	var rec *MountRecord
	switch fs.NArg() {
	case 0:
		cwd, _ := os.Getwd()
		rec = reg.FindMountByPrefix(cwd)
		if rec == nil {
			rec = reg.FindMountByPath(reg.DefaultMount)
		}
	case 1:
		abs, err := NormalizePath(fs.Arg(0))
		if err != nil {
			return err
		}
		rec = reg.FindMountByPath(abs)
		if rec == nil {
			rec = reg.FindMountByPrefix(abs)
		}
	default:
		return usageError("usage: keg unmount [mount-path] [--force]")
	}
	if rec == nil {
		return fmt.Errorf("no keg mount found to unmount")
	}
	recCopy := *rec
	if recCopy.PID > 0 && processAlive(recCopy.PID) {
		_ = syscall.Kill(recCopy.PID, syscall.SIGTERM)
		deadline := time.Now().Add(*timeout)
		for processAlive(recCopy.PID) && time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
		}
		if processAlive(recCopy.PID) {
			if !*force {
				return fmt.Errorf("monofs-client pid %d did not exit within %s (use --force to kill)", recCopy.PID, *timeout)
			}
			_ = syscall.Kill(recCopy.PID, syscall.SIGKILL)
			time.Sleep(200 * time.Millisecond)
		}
	}
	if err := UpdateMounts(func(r *MountRegistry) error {
		filtered := r.Mounts[:0]
		for _, m := range r.Mounts {
			if CanonicalPath(m.Path) != CanonicalPath(recCopy.Path) {
				filtered = append(filtered, m)
			}
		}
		r.Mounts = filtered
		if CanonicalPath(r.DefaultMount) == CanonicalPath(recCopy.Path) {
			r.DefaultMount = ""
			if len(r.Mounts) > 0 {
				r.DefaultMount = r.Mounts[0].Path
			}
		}
		return nil
	}); err != nil {
		return err
	}
	fmt.Fprintf(out, "Unmounted %s\n", recCopy.Path)
	return nil
}

func runMounts(args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("mounts", flag.ContinueOnError)
	fs.SetOutput(errOut)
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	reg, err := LoadMounts()
	if err != nil {
		return err
	}
	if len(reg.Mounts) == 0 {
		fmt.Fprintln(out, "No keg mounts initialized. Run 'keg login' then 'keg init <path>'.")
		return nil
	}
	for _, m := range reg.Mounts {
		state := "stale"
		if m.PID > 0 && processAlive(m.PID) {
			state = "running"
		}
		marker := " "
		if CanonicalPath(m.Path) == CanonicalPath(reg.DefaultMount) {
			marker = "*"
		}
		fmt.Fprintf(out, "%s %s  [%s]  pid=%d  socket=%s\n", marker, m.Path, state, m.PID, m.Socket)
	}
	return nil
}

// printAuthStatus prints credential and mount summary.
func printAuthStatus(out io.Writer) error {
	credPath, err := CredentialsPath()
	if err != nil {
		return err
	}
	creds, loadErr := kegauth.LoadCredentials(credPath)
	fmt.Fprintf(out, "Credentials: %s\n", credPath)
	if loadErr != nil {
		fmt.Fprintln(out, "  status: not logged in")
	} else {
		status := "valid"
		if creds.Token != nil && creds.Token.IsExpired(time.Now()) {
			status = "expired"
			if creds.Token.CanRefresh() {
				status = "expired (refresh available)"
			}
		}
		fmt.Fprintf(out, "  status: %s\n", status)
		if creds.Router != "" {
			fmt.Fprintf(out, "  router: %s\n", creds.Router)
		}
		if creds.Issuer != "" {
			fmt.Fprintf(out, "  issuer: %s\n", creds.Issuer)
		}
		if creds.ClientID != "" {
			fmt.Fprintf(out, "  client: %s\n", creds.ClientID)
		}
		if creds.Token != nil && creds.Token.ExpiresIn > 0 && creds.Token.ObtainedAt > 0 {
			expires := time.Unix(creds.Token.ObtainedAt, 0).Add(time.Duration(creds.Token.ExpiresIn) * time.Second)
			fmt.Fprintf(out, "  expires: %s\n", expires.Format(time.RFC3339))
		}
	}
	reg, _ := LoadMounts()
	fmt.Fprintln(out, "Mounts:")
	if reg == nil || len(reg.Mounts) == 0 {
		fmt.Fprintln(out, "  (none)")
	} else {
		for _, m := range reg.Mounts {
			state := "stale"
			if processAlive(m.PID) {
				state = "running"
			}
			fmt.Fprintf(out, "  %s [%s]\n", m.Path, state)
		}
	}
	return nil
}
