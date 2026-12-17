package kegcli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/kegauth"
	"github.com/radryc/monofs/internal/sessionapi"
	"github.com/radryc/monofs/internal/transport"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

type monofsSetupEntry struct {
	envVar string
	dir    string
}

func runMonofs(opts globalOptions, args []string, out, errOut io.Writer) error {
	if len(args) == 0 {
		return usageErrorf("usage: keg monofs <search|setup|blobs-info|push-deps|list|stat|read|write|mkdir>")
	}
	sub := args[0]
	subArgs := args[1:]
	switch sub {
	case "help", "--help", "-h":
		return printCommandHelp(out, "monofs")
	case "search":
		return runMonofsSearch(subArgs, out, errOut)
	case "setup":
		return runMonofsSetup(opts, subArgs, out, errOut)
	case "blobs-info":
		return runMonofsBlobsInfo(opts, subArgs, out, errOut)
	case "push-deps", "push-blobs":
		return runMonofsPushDeps(opts, subArgs, out, errOut)
	case "list", "ls":
		return runMonofsList(opts, subArgs, out, errOut)
	case "stat":
		return runMonofsStat(opts, subArgs, out, errOut)
	case "read", "cat":
		return runMonofsRead(opts, subArgs, out, errOut)
	case "write":
		return runMonofsWrite(opts, subArgs, out, errOut)
	case "mkdir":
		return runMonofsMkdir(opts, subArgs, out, errOut)
	default:
		return usageErrorf("unknown monofs subcommand %q (run 'keg help monofs')", sub)
	}
}

func runMonofsList(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("monofs list", flag.ContinueOnError)
	fs.SetOutput(errOut)
	jsonOut := fs.Bool("json", false, "Emit entries as JSON")
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	target := "."
	if fs.NArg() > 1 {
		return usageErrorf("usage: keg monofs list [path] [--json]")
	}
	if fs.NArg() == 1 {
		target = fs.Arg(0)
	}
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	p, err := ctx.MonofsPath(target)
	if err != nil {
		return err
	}
	resp, err := ctx.Client().SendRequest(sessionapi.SessionRequest{Action: "list", Path: p})
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("list: %s", resp.Error)
	}
	if *jsonOut {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(resp.Entries)
	}
	if len(resp.Entries) == 0 {
		fmt.Fprintln(out, "(empty)")
		return nil
	}
	for _, entry := range resp.Entries {
		suffix := ""
		if entry.IsDir {
			suffix = "/"
		}
		size := ""
		if !entry.IsDir && entry.Size > 0 {
			size = fmt.Sprintf("  (%d bytes)", entry.Size)
		}
		fmt.Fprintf(out, "%s%s%s\n", entry.Name, suffix, size)
	}
	return nil
}

func runMonofsStat(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("monofs stat", flag.ContinueOnError)
	fs.SetOutput(errOut)
	jsonOut := fs.Bool("json", false, "Emit metadata as JSON")
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return usageErrorf("usage: keg monofs stat <path> [--json]")
	}
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	p, err := ctx.MonofsPath(fs.Arg(0))
	if err != nil {
		return err
	}
	if p == "" {
		return fmt.Errorf("stat requires a path other than the mount root")
	}
	resp, err := ctx.Client().SendRequest(sessionapi.SessionRequest{Action: "stat", Path: p})
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("stat: %s", resp.Error)
	}
	stat := resp.Stat
	if stat == nil {
		return fmt.Errorf("no metadata returned for %q", fs.Arg(0))
	}
	if *jsonOut {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(stat)
	}
	mtime := "-"
	if stat.Mtime > 0 {
		mtime = time.Unix(stat.Mtime, 0).Format(time.RFC3339)
	}
	line := fmt.Sprintf("%s %d %s %s", os.FileMode(stat.Mode), stat.Size, mtime, stat.Path)
	if stat.SymlinkTarget != "" {
		line += " -> " + stat.SymlinkTarget
	}
	fmt.Fprintln(out, line)
	return nil
}

func runMonofsRead(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("monofs read", flag.ContinueOnError)
	fs.SetOutput(errOut)
	output := fs.String("output", "-", "Write to a file instead of stdout ('-' for stdout)")
	offset := fs.Int64("offset", 0, "Byte offset to start reading")
	size := fs.Int64("size", 0, "Number of bytes to read (0 = to EOF)")
	maxBytes := fs.Int64("max-bytes", 0, "Cap the response size (0 = unlimited)")
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return usageErrorf("usage: keg monofs read <path> [--output FILE] [--offset N] [--size N]")
	}
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	p, err := ctx.MonofsPath(fs.Arg(0))
	if err != nil {
		return err
	}
	requestedSize := *size
	if *maxBytes > 0 && (requestedSize <= 0 || *maxBytes < requestedSize) {
		requestedSize = *maxBytes
	}
	resp, err := ctx.Client().SendRequest(sessionapi.SessionRequest{
		Action: "read",
		Path:   p,
		Offset: *offset,
		Size:   requestedSize,
	})
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("read: %s", resp.Error)
	}
	if *output == "" || *output == "-" {
		_, err := out.Write(resp.Content)
		return err
	}
	if err := os.WriteFile(*output, resp.Content, 0o644); err != nil {
		return err
	}
	fmt.Fprintf(errOut, "wrote %d bytes to %s\n", len(resp.Content), *output)
	return nil
}

func runMonofsWrite(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("monofs write", flag.ContinueOnError)
	fs.SetOutput(errOut)
	fromFile := fs.String("file", "", "Read content from a file ('-' for stdin)")
	content := fs.String("content", "", "Literal content to write")
	mode := fs.Uint("mode", 0, "File permissions in octal (e.g. 0644)")
	parents := fs.Bool("parents", false, "Create a missing top-level workspace directory")
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return usageErrorf("usage: keg monofs write <path> [--file FILE|--content TEXT] [--parents]")
	}
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	p, err := ctx.MonofsPath(fs.Arg(0))
	if err != nil {
		return err
	}
	if p == "" {
		return fmt.Errorf("write requires a path other than the mount root")
	}
	if *fromFile != "" && *content != "" {
		return usageErrorf("use either --file or --content, not both")
	}
	var data []byte
	switch {
	case *fromFile == "-":
		data, err = io.ReadAll(os.Stdin)
	case *fromFile != "":
		data, err = os.ReadFile(*fromFile)
	case *content != "":
		data = []byte(*content)
	default:
		data, err = io.ReadAll(os.Stdin)
	}
	if err != nil {
		return fmt.Errorf("read write payload: %w", err)
	}
	resp, err := ctx.Client().SendRequest(sessionapi.SessionRequest{
		Action:        "write",
		Path:          p,
		Content:       data,
		Mode:          uint32(*mode),
		CreateParents: *parents,
	})
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("write: %s", resp.Error)
	}
	if resp.Message != "" {
		fmt.Fprintln(out, resp.Message)
	}
	return nil
}

func runMonofsMkdir(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("monofs mkdir", flag.ContinueOnError)
	fs.SetOutput(errOut)
	mode := fs.Uint("mode", 0, "Directory permissions in octal (e.g. 0755)")
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return usageErrorf("usage: keg monofs mkdir <path> [--mode 0755]")
	}
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	p, err := ctx.MonofsPath(fs.Arg(0))
	if err != nil {
		return err
	}
	if p == "" {
		return fmt.Errorf("mkdir requires a path other than the mount root")
	}
	resp, err := ctx.Client().SendRequest(sessionapi.SessionRequest{Action: "mkdir", Path: p, Mode: uint32(*mode)})
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("mkdir: %s", resp.Error)
	}
	if resp.Message != "" {
		fmt.Fprintln(out, resp.Message)
	}
	return nil
}

func runMonofsBlobsInfo(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("monofs blobs-info", flag.ContinueOnError)
	fs.SetOutput(errOut)
	format := fs.String("format", "table", "Output format: table or json")
	detailed := fs.Bool("detailed", false, "Show individual file listings")
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	resp, err := ctx.Client().SendCommand("blobs-info")
	if err != nil {
		return err
	}
	if !resp.Success {
		if resp.Error == "no active session" {
			fmt.Fprintln(out, "No active write session.")
			return nil
		}
		return fmt.Errorf("blobs-info failed: %s", resp.Error)
	}
	if resp.DepsInfo == nil || resp.DepsInfo.TotalFiles == 0 {
		fmt.Fprintln(out, "No blob files in current session.")
		return nil
	}
	info := resp.DepsInfo
	if strings.EqualFold(*format, "json") {
		data, _ := json.MarshalIndent(info, "", "  ")
		fmt.Fprintln(out, string(data))
		return nil
	}
	fmt.Fprintln(out, "Dependency Files")
	fmt.Fprintln(out, "================")
	fmt.Fprintf(out, "Session:     %s\n", resp.SessionID)
	fmt.Fprintf(out, "Total Files: %d\n", info.TotalFiles)
	fmt.Fprintf(out, "Total Size:  %s\n\n", formatBytes(info.TotalBytes))
	for _, tool := range info.Tools {
		fmt.Fprintf(out, "  %-10s  %4d files  %s\n", tool.Tool, tool.Files, formatBytes(tool.Bytes))
		if *detailed {
			for _, f := range tool.FileList {
				fmt.Fprintf(out, "    %-60s %s\n", f.Path, formatBytes(f.Size))
			}
		}
	}
	return nil
}

func formatBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}

func runMonofsPushDeps(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("monofs push-deps", flag.ContinueOnError)
	fs.SetOutput(errOut)
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return usageErrorf("usage: keg monofs push-deps")
	}
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	resp, err := ctx.Client().SendCommand("push-blobs")
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("push-deps failed: %s", resp.Error)
	}
	if resp.Message != "" {
		fmt.Fprintln(out, resp.Message)
	}
	if resp.Changes > 0 {
		fmt.Fprintf(out, "files: %d\n", resp.Changes)
	}
	return nil
}

func runMonofsSetup(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("monofs setup", flag.ContinueOnError)
	fs.SetOutput(errOut)
	shell := fs.String("shell", "posix", "Shell format: posix, fish, json")
	tools := fs.String("tools", "all", "Comma-separated tools: go,npm,pip,bazel,cargo (default all)")
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return usageErrorf("usage: keg [--mount <path>] monofs setup [--tools go,npm] [--shell posix|fish|json]")
	}
	mountPath := ""
	if ctx, err := resolveContext(opts); err == nil && ctx.MountRoot != "" {
		mountPath = ctx.MountRoot
	} else if strings.TrimSpace(opts.mount) != "" {
		mountPath = CanonicalPath(opts.mount)
	}
	if mountPath == "" {
		return fmt.Errorf("monofs setup requires an initialized keg mount (or --mount <path>)")
	}
	if fi, err := os.Stat(mountPath); err != nil || !fi.IsDir() {
		return fmt.Errorf("mount point %s does not exist or is not a directory", mountPath)
	}
	enabled := map[string]bool{"go": true, "npm": true, "pip": true, "bazel": true, "cargo": true}
	if strings.TrimSpace(*tools) != "all" {
		enabled = map[string]bool{}
		for _, t := range strings.Split(*tools, ",") {
			if t = strings.TrimSpace(strings.ToLower(t)); t != "" {
				enabled[t] = true
			}
		}
	}
	depsBase := filepath.Join(mountPath, "dependency")
	entries := make([]monofsSetupEntry, 0, 10)
	add := func(env, rel string) {
		entries = append(entries, monofsSetupEntry{env, filepath.Join(depsBase, rel)})
	}
	if enabled["go"] {
		add("GOMODCACHE", "go/mod")
		add("GOPATH", "go/path")
	}
	if enabled["npm"] {
		add("npm_config_cache", "npm/cache")
		add("NPM_CONFIG_PREFIX", "npm/global")
		add("YARN_CACHE_FOLDER", "npm/yarn-cache")
		add("PNPM_HOME", "npm/pnpm")
	}
	if enabled["pip"] {
		add("PIP_CACHE_DIR", "pip/cache")
		add("PYTHONUSERBASE", "pip/user")
	}
	if enabled["bazel"] {
		add("BAZEL_REPOSITORY_CACHE", "bazel/repo-cache")
		add("BAZEL_OUTPUT_BASE", "bazel/output-base")
	}
	if enabled["cargo"] {
		add("CARGO_HOME", "cargo")
	}
	if len(entries) == 0 {
		return fmt.Errorf("no valid tools specified; choose from: go, npm, pip, bazel, cargo")
	}
	created := 0
	for _, e := range entries {
		if _, err := os.Stat(e.dir); err == nil {
			continue
		}
		if err := os.MkdirAll(e.dir, 0o755); err != nil {
			return fmt.Errorf("failed to create %s: %w", e.dir, err)
		}
		created++
	}
	switch strings.ToLower(*shell) {
	case "posix":
		for _, e := range entries {
			fmt.Fprintf(out, "export %s=%q\n", e.envVar, e.dir)
		}
	case "fish":
		for _, e := range entries {
			fmt.Fprintf(out, "set -gx %s %q;\n", e.envVar, e.dir)
		}
	case "json":
		m := make(map[string]string, len(entries))
		for _, e := range entries {
			m[e.envVar] = e.dir
		}
		data, _ := json.MarshalIndent(m, "", "  ")
		fmt.Fprintln(out, string(data))
	default:
		return fmt.Errorf("unknown shell format %q; use posix, fish, or json", *shell)
	}
	if created > 0 {
		fmt.Fprintf(errOut, "keg: created %d cache dirs under %s\n", created, depsBase)
	} else {
		fmt.Fprintf(errOut, "keg: %d cache dirs ready under %s\n", len(entries), depsBase)
	}
	return nil
}

func runMonofsSearch(args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("monofs search", flag.ContinueOnError)
	fs.SetOutput(errOut)
	query := fs.String("query", "", "Search query")
	defaultSearchAddr := strings.TrimSpace(os.Getenv("MONOFS_SEARCH_ADDR"))
	if defaultSearchAddr == "" {
		defaultSearchAddr = "localhost:9100"
	}
	searchAddr := fs.String("search", defaultSearchAddr, "MonoFS search service address")
	token := fs.String("token", strings.TrimSpace(os.Getenv("MONOFS_TOKEN")), "Bearer token for the search service")
	storageID := fs.String("storage-id", "", "Limit search to specific repository")
	maxResults := fs.Int("max-results", 50, "Maximum number of results")
	caseSensitive := fs.Bool("case-sensitive", false, "Case-sensitive search")
	regex := fs.Bool("regex", false, "Treat query as regular expression")
	filePattern := fs.String("file-pattern", "", "File glob pattern (e.g. *.go)")
	symbol := fs.String("symbol", "", "Search for a symbol (maps to sym: query)")
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	if strings.TrimSpace(*query) == "" && strings.TrimSpace(*symbol) == "" {
		return usageErrorf("--query or --symbol is required")
	}
	effectiveQuery := *query
	if *symbol != "" {
		effectiveQuery = "sym:" + *symbol
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	bearer := strings.TrimSpace(*token)
	if bearer == "" {
		if credPath, err := CredentialsPath(); err == nil {
			if creds, err := kegauth.LoadCredentials(credPath); err == nil && creds.Token != nil {
				bearer = strings.TrimSpace(creds.Token.AccessToken)
			}
		}
	}
	if bearer != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+bearer)
	}
	tr, err := transport.Load()
	if err != nil {
		return fmt.Errorf("load transport config: %w", err)
	}
	dialOpt, err := tr.DialOption()
	if err != nil {
		return fmt.Errorf("configure transport: %w", err)
	}
	conn, err := grpc.NewClient(*searchAddr, dialOpt)
	if err != nil {
		return fmt.Errorf("connect to search service at %s: %w", *searchAddr, err)
	}
	defer conn.Close()
	client := pb.NewMonoFSSearchClient(conn)
	req := &pb.SearchRequest{
		Query:         effectiveQuery,
		MaxResults:    int32(*maxResults),
		CaseSensitive: *caseSensitive,
		Regex:         *regex,
	}
	if *storageID != "" {
		req.StorageId = *storageID
	}
	if *filePattern != "" {
		req.FilePatterns = []string{*filePattern}
	}
	resp, err := client.Search(ctx, req)
	if err != nil {
		return fmt.Errorf("search failed: %w", err)
	}
	if len(resp.Results) == 0 {
		fmt.Fprintf(out, "No results found for: %s\n", effectiveQuery)
		return nil
	}
	fmt.Fprintf(out, "Found %d results (searched %d files in %dms)\n\n", resp.TotalMatches, resp.FilesSearched, resp.DurationMs)
	if resp.Truncated {
		fmt.Fprintln(out, "Results truncated. Use --max-results to see more.")
		fmt.Fprintln(out)
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	for i, result := range resp.Results {
		fmt.Fprintf(w, "[%d] %s:%s:%d\n", i+1, result.DisplayPath, result.FilePath, result.LineNumber)
		if result.BeforeContext != "" {
			fmt.Fprintf(w, "    %s\n", result.BeforeContext)
		}
		fmt.Fprintf(w, "  > %s\n", result.LineContent)
		if result.AfterContext != "" {
			fmt.Fprintf(w, "    %s\n", result.AfterContext)
		}
		fmt.Fprintln(w)
	}
	return w.Flush()
}
