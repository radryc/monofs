package kegcli

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/radryc/monofs/internal/sessionapi"
)

func resolveContext(opts globalOptions) (*MountContext, error) {
	return ResolveMountContext(ResolveOptions{MountFlag: opts.mount, SocketFlag: opts.socket, DirFlag: opts.dir})
}

func changeSymbol(changeType string) string {
	switch changeType {
	case "create":
		return "A"
	case "modify":
		return "M"
	case "delete":
		return "D"
	case "mkdir", "user_root_dir":
		return "A"
	case "rmdir", "remove_user_root_dir":
		return "D"
	case "symlink":
		return "A"
	default:
		return "?"
	}
}

func displayBranch(name string) string {
	if strings.TrimSpace(name) == "" {
		return "main"
	}
	return name
}

func workingScope(ctx *MountContext) string {
	p, err := ctx.MonofsPath(".")
	if err != nil {
		return ""
	}
	return strings.Trim(p, "/")
}

func runStart(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("start", flag.ContinueOnError)
	fs.SetOutput(errOut)
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	resp, err := ctx.Client().SendCommand("start")
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("start session: %s", resp.Error)
	}
	fmt.Fprintf(out, "Write session active (id: %s)\n", resp.SessionID)
	return nil
}

func runStatus(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(errOut)
	short := fs.Bool("short", false, "Short status output")
	shortS := fs.Bool("s", false, "Alias for --short")
	deps := fs.Bool("deps", false, "Show dependency/blob changes")
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	shortMode := *short || *shortS

	ctx, err := resolveContext(opts)
	if err != nil {
		// With no initialized mount, show login/mount summary instead of failing.
		if strings.Contains(err.Error(), "no keg mount found") {
			return printAuthStatus(out)
		}
		return err
	}
	resp, err := ctx.Client().SendRequest(sessionapi.SessionRequest{Action: "status", ShowBlobs: *deps, PathPrefix: workingScope(ctx)})
	if err != nil {
		return err
	}
	if !resp.Success {
		if resp.Error == "no active session" {
			fmt.Fprintf(out, "Mount: %s\n", displayMountRoot(ctx))
			fmt.Fprintln(out, "No active write session. Make a change or run 'keg start'.")
			return nil
		}
		return fmt.Errorf("status: %s", resp.Error)
	}

	// Best-effort current branch (status response does not carry it yet).
	currentBranch := ""
	if b, berr := ctx.Client().SendRequest(sessionapi.SessionRequest{Action: "branch", BranchOp: "show"}); berr == nil && b.Success {
		currentBranch = b.CurrentBranch
	}
	if shortMode {
		for _, c := range resp.StagedChangeList {
			fmt.Fprintf(out, "%s  %s\n", changeSymbol(c.Type), c.Path)
		}
		for _, c := range resp.ChangeList {
			fmt.Fprintf(out, " %s %s\n", changeSymbol(c.Type), c.Path)
		}
		for _, c := range resp.ConflictList {
			fmt.Fprintf(out, "UU %s\n", c.Path)
		}
		return nil
	}

	fmt.Fprintf(out, "On branch %s\n", displayBranch(currentBranch))
	fmt.Fprintf(out, "Mount: %s\n", displayMountRoot(ctx))
	if resp.Conflicts > 0 {
		fmt.Fprintf(out, "\nUnresolved conflicts (%d):\n", resp.Conflicts)
		for _, c := range resp.ConflictList {
			reason := ""
			if c.Reason != "" {
				reason = "  (" + c.Reason + ")"
			}
			fmt.Fprintf(out, "  UU %s%s\n", c.Path, reason)
		}
	}
	if len(resp.StagedChangeList) > 0 {
		fmt.Fprintf(out, "\nChanges to be committed (%d):\n", len(resp.StagedChangeList))
		printChanges(out, resp.StagedChangeList)
	}
	if len(resp.ChangeList) > 0 {
		fmt.Fprintf(out, "\nUnstaged changes (%d):\n", len(resp.ChangeList))
		printChanges(out, resp.ChangeList)
	}
	if len(resp.PendingCommitList) > 0 {
		fmt.Fprintf(out, "\nPending local commits (%d):\n", len(resp.PendingCommitList))
		for _, c := range resp.PendingCommitList {
			fmt.Fprintf(out, "  %s %s\n", c.ID, firstLine(c.Message))
		}
	}
	if resp.BlobChanges > 0 {
		fmt.Fprintf(out, "\nDependency/blob changes: %d (use '--deps' to list; 'keg push-deps' to upload)\n", resp.BlobChanges)
	}
	if len(resp.ChangeList) == 0 && len(resp.StagedChangeList) == 0 && len(resp.PendingCommitList) == 0 && resp.BlobChanges == 0 && resp.Conflicts == 0 {
		fmt.Fprintln(out, "\nWorking tree clean.")
	} else {
		fmt.Fprintln(out)
	}
	return nil
}

func displayMountRoot(ctx *MountContext) string {
	if ctx.Mount != nil && ctx.Mount.Path != "" {
		return ctx.Mount.Path
	}
	if ctx.MountRoot != "" {
		return ctx.MountRoot
	}
	return "(unknown)"
}

func printChanges(out io.Writer, changes []sessionapi.ChangeInfo) {
	for _, c := range changes {
		path := c.Path
		if c.Repository != "" {
			// Keep display compact: paths already include the repository prefix
			// in monofs; avoid duplicating it.
		}
		fmt.Fprintf(out, "  %s %s\n", changeSymbol(c.Type), path)
	}
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func runDiff(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("diff", flag.ContinueOnError)
	fs.SetOutput(errOut)
	deps := fs.Bool("deps", false, "Include dependency/blob diffs")
	staged := fs.Bool("staged", false, "Show staged changes")
	_ = fs.Bool("cached", false, "Alias for --staged")
	_ = fs.Bool("stat", false, "Show diffstat (not yet implemented)")
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	filter := workingScope(ctx)
	if fs.NArg() > 0 {
		p, err := ctx.MonofsPath(fs.Arg(0))
		if err != nil {
			return err
		}
		filter = p
	}
	resp, err := ctx.Client().SendRequest(sessionapi.SessionRequest{
		Action:     "diff",
		Path:       filter,
		PathPrefix: filter,
		ShowBlobs:  *deps,
		Staged:     *staged || fs.Lookup("cached").Value.String() == "true",
	})
	if err != nil {
		return err
	}
	if !resp.Success {
		if resp.Error == "no active session" {
			fmt.Fprintln(out, "No active write session.")
			return nil
		}
		return fmt.Errorf("%s", resp.Error)
	}
	if resp.Message != "" && len(resp.DiffData) == 0 {
		fmt.Fprintln(out, resp.Message)
		return nil
	}
	for i, fd := range resp.DiffData {
		if i > 0 {
			fmt.Fprintln(out)
		}
		if fd.Repository != "" && (i == 0 || resp.DiffData[i-1].Repository != fd.Repository) {
			fmt.Fprintf(out, "=== %s ===\n", fd.Repository)
		}
		fmt.Fprint(out, fd.Diff)
	}
	if *deps {
		for i, fd := range resp.BlobDiffData {
			if i > 0 || len(resp.DiffData) > 0 {
				fmt.Fprintln(out)
			}
			if fd.Repository != "" && (i == 0 || resp.BlobDiffData[i-1].Repository != fd.Repository) {
				fmt.Fprintf(out, "=== %s ===\n", fd.Repository)
			}
			fmt.Fprint(out, fd.Diff)
		}
	}
	if len(resp.DiffData) == 0 && len(resp.BlobDiffData) == 0 && resp.Message == "" {
		fmt.Fprintln(out, "No changes.")
	}
	return nil
}

func runLog(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("log", flag.ContinueOnError)
	fs.SetOutput(errOut)
	upstream := fs.Bool("upstream", false, "Show upstream commit history")
	repo := fs.String("repo", "", "Repository display path (upstream)")
	limit := fs.Int("limit", 50, "Maximum commits (upstream)")
	oneline := fs.Bool("oneline", false, "One line per commit")
	_ = fs.Int("n", 0, "Limit number of commits")
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	if *upstream {
		resp, err := ctx.Client().SendRequest(sessionapi.SessionRequest{Action: "log", Upstream: true, RepoFilter: *repo, Limit: *limit})
		if err != nil {
			return err
		}
		if !resp.Success {
			return fmt.Errorf("upstream log: %s", resp.Error)
		}
		for _, e := range resp.UpstreamLogList {
			if *oneline {
				fmt.Fprintf(out, "%s %s\n", shortHash(e.Hash), firstLine(e.Message))
				continue
			}
			fmt.Fprintf(out, "commit %s\n", e.Hash)
			if e.AuthorName != "" {
				fmt.Fprintf(out, "Author: %s <%s>\n", e.AuthorName, e.AuthorEmail)
			}
			if e.AuthoredAt != "" {
				fmt.Fprintf(out, "Date:   %s\n", e.AuthoredAt)
			}
			if e.Message != "" {
				fmt.Fprintf(out, "\n    %s\n", strings.ReplaceAll(e.Message, "\n", "\n    "))
			}
			fmt.Fprintln(out)
		}
		if len(resp.UpstreamLogList) == 0 {
			fmt.Fprintln(out, "No upstream commits.")
		}
		return nil
	}
	resp, err := ctx.Client().SendRequest(sessionapi.SessionRequest{Action: "log", PathPrefix: workingScope(ctx)})
	if err != nil {
		return err
	}
	if !resp.Success {
		if resp.Error == "no active session" {
			fmt.Fprintln(out, "No active write session.")
			return nil
		}
		return fmt.Errorf("log: %s", resp.Error)
	}
	list := resp.LocalCommitList
	if nArg := fs.Lookup("n").Value.String(); nArg != "" && nArg != "0" {
		var n int
		if _, err := fmt.Sscanf(nArg, "%d", &n); err == nil && n > 0 && len(list) > n {
			list = list[:n]
		}
	}
	if len(list) == 0 {
		fmt.Fprintln(out, "No local commits yet.")
		return nil
	}
	for i, c := range list {
		if *oneline {
			state := "pending"
			if c.Pushed {
				state = "pushed"
			}
			fmt.Fprintf(out, "%s %s [%s]\n", shortHash(c.ID), firstLine(c.Message), state)
			continue
		}
		if i > 0 {
			fmt.Fprintln(out)
		}
		fmt.Fprintf(out, "commit %s\n", c.ID)
		if c.AuthorName != "" || c.AuthorEmail != "" {
			fmt.Fprintf(out, "Author: %s <%s>\n", c.AuthorName, c.AuthorEmail)
		}
		if c.CreatedAt != "" {
			fmt.Fprintf(out, "Date:   %s\n", c.CreatedAt)
		}
		if c.LogicalBranch != "" {
			fmt.Fprintf(out, "Branch: %s\n", c.LogicalBranch)
		}
		state := "pending"
		if c.Pushed {
			state = "pushed"
		}
		fmt.Fprintf(out, "State:  %s\n", state)
		if c.Message != "" {
			fmt.Fprintf(out, "\n    %s\n", strings.ReplaceAll(c.Message, "\n", "\n    "))
		}
	}
	return nil
}

func shortHash(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

func requestPaths(ctx *MountContext, args []string, action string) ([]string, error) {
	paths := make([]string, 0, len(args))
	for _, a := range args {
		p, err := ctx.MonofsPath(a)
		if err != nil {
			return nil, err
		}
		if p != "" {
			paths = append(paths, p)
		}
	}
	if len(paths) == 0 {
		// Path resolved to the mount root: expand to all workspace changes.
		resp, err := ctx.Client().SendRequest(sessionapi.SessionRequest{Action: "status"})
		if err != nil {
			return nil, err
		}
		if resp.Success {
			for _, c := range resp.ChangeList {
				paths = append(paths, c.Path)
			}
			for _, c := range resp.StagedChangeList {
				paths = append(paths, c.Path)
			}
		}
	}
	return paths, nil
}

func runShow(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("show", flag.ContinueOnError)
	fs.SetOutput(errOut)
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return usageErrorf("usage: keg show <commit>")
	}
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	resp, err := ctx.Client().SendRequest(sessionapi.SessionRequest{Action: "show", CommitID: fs.Arg(0)})
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("show: %s", resp.Error)
	}
	d := resp.ShowData
	if d == nil {
		return fmt.Errorf("show: empty response")
	}
	fmt.Fprintf(out, "commit %s\n", d.ID)
	if d.ParentID != "" {
		fmt.Fprintf(out, "Parent: %s\n", d.ParentID)
	}
	if d.AuthorName != "" || d.AuthorEmail != "" {
		fmt.Fprintf(out, "Author: %s <%s>\n", d.AuthorName, d.AuthorEmail)
	}
	if d.CreatedAt != "" {
		fmt.Fprintf(out, "Date:   %s\n", d.CreatedAt)
	}
	if d.LogicalBranch != "" {
		fmt.Fprintf(out, "Branch: %s\n", d.LogicalBranch)
	}
	state := "pending"
	if d.Pushed {
		state = "pushed"
	}
	fmt.Fprintf(out, "State:  %s\n", state)
	if d.Message != "" {
		fmt.Fprintf(out, "\n    %s\n", strings.ReplaceAll(d.Message, "\n", "\n    "))
	}
	for _, repo := range d.Repositories {
		if repo.DisplayPath != "" {
			fmt.Fprintf(out, "\n%s\n", repo.DisplayPath)
		}
		for _, op := range repo.Operations {
			sym := "M"
			switch op.Kind {
			case "upsert":
				sym = "M"
			case "delete", "rmdir":
				sym = "D"
			case "mkdir", "symlink":
				sym = "A"
			}
			target := ""
			if op.Target != "" {
				target = " -> " + op.Target
			}
			fmt.Fprintf(out, "  %s %s%s\n", sym, op.Path, target)
		}
	}
	return nil
}

func runAdd(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("add", flag.ContinueOnError)
	fs.SetOutput(errOut)
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return usageErrorf("usage: keg add <paths...>")
	}
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	paths, err := requestPaths(ctx, fs.Args(), "add")
	if err != nil {
		return err
	}
	if len(paths) == 0 {
		return fmt.Errorf("no pending source changes to stage")
	}
	resp, err := ctx.Client().SendRequest(sessionapi.SessionRequest{Action: "add", Paths: paths})
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("add: %s", resp.Error)
	}
	if resp.Message != "" {
		fmt.Fprintln(out, resp.Message)
	} else {
		fmt.Fprintf(out, "staged %d change(s)\n", resp.StagedChanges)
	}
	return nil
}

func runRm(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("rm", flag.ContinueOnError)
	fs.SetOutput(errOut)
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return usageErrorf("usage: keg rm <paths...>")
	}
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	paths := make([]string, 0, fs.NArg())
	for _, a := range fs.Args() {
		p, err := ctx.MonofsPath(a)
		if err != nil {
			return err
		}
		if p != "" {
			paths = append(paths, p)
		}
	}
	if len(paths) == 0 {
		return fmt.Errorf("refusing to remove the mount root")
	}
	resp, err := ctx.Client().SendRequest(sessionapi.SessionRequest{Action: "rm", Paths: paths})
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("rm: %s", resp.Error)
	}
	if resp.Message != "" {
		fmt.Fprintln(out, resp.Message)
	}
	return nil
}

func runMv(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("mv", flag.ContinueOnError)
	fs.SetOutput(errOut)
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 2 {
		return usageErrorf("usage: keg mv <src> <dst>")
	}
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	src, err := ctx.MonofsPath(fs.Arg(0))
	if err != nil {
		return err
	}
	dst, err := ctx.MonofsPath(fs.Arg(1))
	if err != nil {
		return err
	}
	if src == "" || dst == "" {
		return fmt.Errorf("move requires paths inside the mount other than the mount root")
	}
	resp, err := ctx.Client().SendRequest(sessionapi.SessionRequest{Action: "mv", Path: src, Target: dst})
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("mv: %s", resp.Error)
	}
	if resp.Message != "" {
		fmt.Fprintln(out, resp.Message)
	}
	return nil
}

func runRestore(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	fs.SetOutput(errOut)
	staged := fs.Bool("staged", false, "Unstage entries only")
	_ = fs.Bool("cached", false, "Alias for --staged")
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	paths := make([]string, 0, fs.NArg())
	if fs.NArg() == 0 {
		paths = append(paths, workingScope(ctx))
	}
	for _, a := range fs.Args() {
		p, err := ctx.MonofsPath(a)
		if err != nil {
			return err
		}
		paths = append(paths, p)
	}
	isStaged := *staged || fs.Lookup("cached").Value.String() == "true"
	action := "restore"
	if isStaged {
		action = "unstage"
	}
	resp, err := ctx.Client().SendRequest(sessionapi.SessionRequest{Action: action, Paths: paths, Staged: isStaged})
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("%s: %s", action, resp.Error)
	}
	if resp.Message != "" {
		fmt.Fprintln(out, resp.Message)
	}
	return nil
}

func runUnstage(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("unstage", flag.ContinueOnError)
	fs.SetOutput(errOut)
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	paths := make([]string, 0, fs.NArg())
	if fs.NArg() == 0 {
		paths = append(paths, workingScope(ctx))
	}
	for _, a := range fs.Args() {
		p, err := ctx.MonofsPath(a)
		if err != nil {
			return err
		}
		paths = append(paths, p)
	}
	resp, err := ctx.Client().SendRequest(sessionapi.SessionRequest{Action: "unstage", Paths: paths})
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("unstage: %s", resp.Error)
	}
	if resp.Message != "" {
		fmt.Fprintln(out, resp.Message)
	}
	return nil
}

func runUndo(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("undo", flag.ContinueOnError)
	fs.SetOutput(errOut)
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	resp, err := ctx.Client().SendCommand("undo")
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("undo: %s", resp.Error)
	}
	if resp.Message != "" {
		fmt.Fprintln(out, resp.Message)
	} else {
		fmt.Fprintln(out, "Undone.")
	}
	return nil
}

func runOpPrune(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("op prune", flag.ContinueOnError)
	fs.SetOutput(errOut)
	keep := fs.Int("keep", 100, "Number of most recent operations to keep")
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return usageErrorf("usage: keg op prune [--keep N]")
	}
	if *keep < 0 {
		return usageErrorf("--keep must be >= 0")
	}
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	resp, err := ctx.Client().SendRequest(sessionapi.SessionRequest{Action: "oplog-prune", Limit: *keep})
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("op prune: %s", resp.Error)
	}
	if resp.Message != "" {
		fmt.Fprintln(out, resp.Message)
	}
	return nil
}

func runOpLog(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("oplog", flag.ContinueOnError)
	fs.SetOutput(errOut)
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	resp, err := ctx.Client().SendCommand("oplog")
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("op log: %s", resp.Error)
	}
	if len(resp.OperationList) == 0 {
		fmt.Fprintln(out, "No operations recorded.")
		return nil
	}
	for _, op := range resp.OperationList {
		fmt.Fprintf(out, "%s  %-8s %s  %s\n", op.ID, op.Kind, op.Timestamp, op.Description)
	}
	return nil
}

func runCommit(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("commit", flag.ContinueOnError)
	fs.SetOutput(errOut)
	message := fs.String("m", "", "Commit message")
	messageLong := fs.String("message", "", "Commit message")
	authorName := fs.String("author-name", firstEnv("KEG_AUTHOR_NAME", "MONOFS_AUTHOR_NAME", "GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"), "Author name")
	authorEmail := fs.String("author-email", firstEnv("KEG_AUTHOR_EMAIL", "MONOFS_AUTHOR_EMAIL", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"), "Author email")
	pushMode := fs.String("push-mode", "", "Push mode used by a later push: squash or preserve")
	branchStrategy := fs.String("branch-strategy", "direct", "Reserved branch strategy")
	noStage := fs.Bool("no-stage", false, "Commit only already-staged changes (do not auto-stage)")
	_ = fs.Bool("staged", false, "Alias for --no-stage")
	amend := fs.Bool("amend", false, "Amend the latest unpushed local commit")
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	msg := *messageLong
	if msg == "" {
		msg = *message
	}
	action := "commit"
	if *amend {
		action = "amend"
	}
	if msg == "" && !*amend && stdinIsTerminal() {
		edited, editErr := promptCommitMessage(out, errOut)
		if editErr != nil {
			return editErr
		}
		msg = edited
	}

	// Explicit paths restrict the commit scope to those paths (relative to
	// cwd); a path resolving to the mount root means workspace-wide.
	explicitPaths := make([]string, 0, fs.NArg())
	workspaceWide := false
	for _, arg := range fs.Args() {
		p, pathErr := ctx.MonofsPath(arg)
		if pathErr != nil {
			return pathErr
		}
		if p == "" {
			workspaceWide = true
			break
		}
		explicitPaths = append(explicitPaths, p)
	}
	if workspaceWide {
		explicitPaths = nil
	}
	scope := workingScope(ctx)
	autoStage := !*noStage && fs.Lookup("staged").Value.String() != "true"
	if autoStage {
		if len(explicitPaths) > 0 {
			addResp, addErr := ctx.Client().SendRequest(sessionapi.SessionRequest{Action: "add", Paths: explicitPaths})
			if addErr != nil {
				return addErr
			}
			if !addResp.Success && !strings.Contains(strings.ToLower(addResp.Error), "no pending source changes") {
				return fmt.Errorf("stage changes for commit: %s", addResp.Error)
			}
		} else {
			statusResp, err := ctx.Client().SendRequest(sessionapi.SessionRequest{Action: "status", PathPrefix: scope})
			if err != nil {
				return err
			}
			if statusResp.Success && len(statusResp.ChangeList) > 0 {
				paths := make([]string, 0, len(statusResp.ChangeList))
				for _, c := range statusResp.ChangeList {
					paths = append(paths, c.Path)
				}
				addResp, err := ctx.Client().SendRequest(sessionapi.SessionRequest{Action: "add", Paths: paths})
				if err != nil {
					return err
				}
				if !addResp.Success {
					return fmt.Errorf("stage changes for commit: %s", addResp.Error)
				}
			} else if statusResp.Success && len(statusResp.StagedChangeList) == 0 && len(statusResp.ChangeList) == 0 {
				if !*amend {
					return fmt.Errorf("nothing to commit")
				}
			} else if !statusResp.Success && statusResp.Error == "no active session" {
				return fmt.Errorf("nothing to commit (no active write session)")
			}
		}
	}

	req := sessionapi.SessionRequest{
		Action:                  action,
		LogicalCommitMessage:    msg,
		AuthorName:              *authorName,
		AuthorEmail:             *authorEmail,
		RequestedBranchStrategy: *branchStrategy,
		SourcePushMode:          strings.ToLower(strings.TrimSpace(*pushMode)),
	}
	if len(explicitPaths) > 0 {
		req.Paths = explicitPaths
	} else {
		req.PathPrefix = scope
	}
	resp, err := ctx.Client().SendRequest(req)
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("commit failed: %s", resp.Error)
	}
	if resp.Message != "" {
		fmt.Fprintln(out, resp.Message)
	} else {
		fmt.Fprintf(out, "Created commit\n")
	}
	return nil
}

func firstEnv(names ...string) string {
	for _, n := range names {
		if v := strings.TrimSpace(os.Getenv(n)); v != "" {
			return v
		}
	}
	return ""
}

func runPush(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("push", flag.ContinueOnError)
	fs.SetOutput(errOut)
	mode := fs.String("push-mode", "", "Push mode: squash or preserve")
	_ = fs.Bool("u", false, "Set upstream (accepted for compatibility)")
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		// Accept origin / branch arguments when they match the current model;
		// anything else needs refspec support that is not implemented yet.
		for _, a := range fs.Args() {
			if a == "origin" || a == "backend" || a == "-u" || a == "--set-upstream" {
				continue
			}
			return fmt.Errorf("push to branch/refspec %q is not supported yet; switch to the branch and run 'keg push'", a)
		}
	}
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	fmt.Fprintln(out, "Pushing local commits...")
	resp, err := ctx.Client().SendRequest(sessionapi.SessionRequest{Action: "push", SourcePushMode: strings.ToLower(strings.TrimSpace(*mode))})
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("push failed: %s", resp.Error)
	}
	if resp.Message != "" {
		fmt.Fprintln(out, resp.Message)
	} else {
		fmt.Fprintln(out, "Pushed local commits.")
	}
	return nil
}

func runPull(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("pull", flag.ContinueOnError)
	fs.SetOutput(errOut)
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	fmt.Fprintln(out, "Refreshing workspace...")
	resp, err := ctx.Client().SendCommand("pull")
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("pull failed: %s", resp.Error)
	}
	if resp.Message != "" {
		fmt.Fprintln(out, resp.Message)
	} else {
		fmt.Fprintln(out, "Workspace refreshed.")
	}
	return nil
}

func runBranch(opts globalOptions, args []string, out, errOut io.Writer) error {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		switch args[0] {
		case "list", "show":
			if len(args) > 1 {
				return usageErrorf("usage: keg branch [list]")
			}
			return showBranches(opts, out)
		case "create", "delete":
			op := args[0]
			name := ""
			force := false
			for _, a := range args[1:] {
				if a == "--force" || a == "-f" {
					force = true
					continue
				}
				name = a
			}
			if name == "" {
				return usageErrorf("usage: keg branch %s <name>", op)
			}
			return branchOpForce(opts, "keg-"+op, name, force, out)
		case "switch":
			if len(args) != 2 {
				return usageErrorf("usage: keg branch switch <name>")
			}
			return branchOp(opts, "keg-switch", args[1], out)
		case "rename":
			if len(args) != 3 {
				return usageErrorf("usage: keg branch rename <old> <new>")
			}
			return branchRename(opts, args[1], args[2], out)
		default:
			// Could be a branch name passed to `keg branch <name>`? Treat as create.
			if len(args) == 1 {
				return branchOp(opts, "keg-create", args[0], out)
			}
			return usageErrorf("usage: keg branch [list|create <name>|switch <name>|rename <old> <new>|delete <name>]")
		}
	}
	fs := flag.NewFlagSet("branch", flag.ContinueOnError)
	fs.SetOutput(errOut)
	fs.Bool("a", false, "Show all branches")
	fs.Bool("v", false, "Verbose")
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	return showBranches(opts, out)
}

func branchRename(opts globalOptions, oldName, newName string, out io.Writer) error {
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	resp, err := ctx.Client().SendRequest(sessionapi.SessionRequest{Action: "branch", BranchOp: "keg-rename", BranchName: oldName, Target: newName})
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("rename branch %q: %s", oldName, resp.Error)
	}
	if resp.Message != "" {
		fmt.Fprintln(out, resp.Message)
	}
	return nil
}

func branchOp(opts globalOptions, op, name string, out io.Writer) error {
	return branchOpForce(opts, op, name, false, out)
}

func branchOpForce(opts globalOptions, op, name string, force bool, out io.Writer) error {
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	resp, err := ctx.Client().SendRequest(sessionapi.SessionRequest{Action: "branch", BranchOp: op, BranchName: name, Force: force})
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("%s branch %q: %s", op, name, resp.Error)
	}
	if resp.Message != "" {
		fmt.Fprintln(out, resp.Message)
	} else {
		fmt.Fprintf(out, "%s branch %s\n", op, name)
	}
	return nil
}

func showBranches(opts globalOptions, out io.Writer) error {
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	resp, err := ctx.Client().SendRequest(sessionapi.SessionRequest{Action: "branch", BranchOp: "keg-list"})
	if err != nil {
		return err
	}
	if !resp.Success {
		if resp.Error == "no active session" {
			fmt.Fprintln(out, "No active write session.")
			return nil
		}
		return fmt.Errorf("branch: %s", resp.Error)
	}
	current := displayBranch(resp.CurrentBranch)
	if len(resp.BranchList) == 0 {
		fmt.Fprintf(out, "* %s\n", current)
		return nil
	}
	for _, b := range resp.BranchList {
		marker := " "
		if b.Current || displayBranch(b.Name) == current {
			marker = "*"
		}
		line := fmt.Sprintf("%s %s", marker, displayBranch(b.Name))
		if b.PendingCommits > 0 {
			line += fmt.Sprintf("  (%d pending)", b.PendingCommits)
		}
		fmt.Fprintln(out, line)
	}
	return nil
}

func runSwitch(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("switch", flag.ContinueOnError)
	fs.SetOutput(errOut)
	create := fs.Bool("c", false, "Create the branch (and switch to it)")
	_ = fs.Bool("create", false, "Alias for -c")
	force := fs.Bool("force", false, "Force switch, discarding uncommitted changes")
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	_ = force
	if fs.NArg() != 1 {
		return usageErrorf("usage: keg switch [-c] <branch>")
	}
	name := fs.Arg(0)
	op := "keg-switch"
	if *create || fs.Lookup("create").Value.String() == "true" {
		op = "keg-switch-create"
	}
	return branchOpForce(opts, op, name, *force, out)
}

func runShelve(opts globalOptions, args []string, out, errOut io.Writer) error {
	if len(args) > 0 {
		switch args[0] {
		case "list", "--list":
			if len(args) > 1 {
				return usageErrorf("usage: keg shelve list")
			}
			ctx, err := resolveContext(opts)
			if err != nil {
				return err
			}
			resp, err := ctx.Client().SendCommand("shelve-list")
			if err != nil {
				return err
			}
			if !resp.Success {
				return fmt.Errorf("shelve list: %s", resp.Error)
			}
			if len(resp.ShelfList) == 0 {
				fmt.Fprintln(out, "No shelves.")
				return nil
			}
			w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "NAME\tID\tCREATED\tFILES")
			for _, shelf := range resp.ShelfList {
				fmt.Fprintf(w, "%s\t%s\t%s\t%d\n", shelf.Name, shelf.ID, shelf.CreatedAt, shelf.FileCount)
			}
			return w.Flush()
		case "delete", "rm", "--delete":
			if len(args) != 2 || strings.TrimSpace(args[1]) == "" {
				return usageErrorf("usage: keg shelve delete <name>")
			}
			ctx, err := resolveContext(opts)
			if err != nil {
				return err
			}
			resp, err := ctx.Client().SendRequest(sessionapi.SessionRequest{Action: "shelve-delete", ShelfName: args[1]})
			if err != nil {
				return err
			}
			if !resp.Success {
				return fmt.Errorf("shelve delete: %s", resp.Error)
			}
			if resp.Message != "" {
				fmt.Fprintln(out, resp.Message)
			}
			return nil
		}
	}
	fs := flag.NewFlagSet("shelve", flag.ContinueOnError)
	fs.SetOutput(errOut)
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return usageErrorf("usage: keg shelve [name] | keg shelve list | keg shelve delete <name>")
	}
	name := ""
	if fs.NArg() == 1 {
		name = fs.Arg(0)
	}
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	resp, err := ctx.Client().SendRequest(sessionapi.SessionRequest{Action: "shelve", ShelfName: name})
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("shelve: %s", resp.Error)
	}
	if resp.Message != "" {
		fmt.Fprintln(out, resp.Message)
	}
	return nil
}

func runGC(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("gc", flag.ContinueOnError)
	fs.SetOutput(errOut)
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	resp, err := ctx.Client().SendCommand("gc")
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("gc: %s", resp.Error)
	}
	if resp.Message != "" {
		fmt.Fprintln(out, resp.Message)
	}
	return nil
}

func runUnshelve(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("unshelve", flag.ContinueOnError)
	fs.SetOutput(errOut)
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return usageErrorf("usage: keg unshelve [name]")
	}
	name := ""
	if fs.NArg() == 1 {
		name = fs.Arg(0)
	}
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	resp, err := ctx.Client().SendRequest(sessionapi.SessionRequest{Action: "unshelve", ShelfName: name})
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("unshelve: %s", resp.Error)
	}
	if resp.Message != "" {
		fmt.Fprintln(out, resp.Message)
	}
	return nil
}

func runRefs(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("refs", flag.ContinueOnError)
	fs.SetOutput(errOut)
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	resp, err := ctx.Client().SendCommand("refs")
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("refs: %s", resp.Error)
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "BRANCH\tCOMMIT\tREPOSITORY\tBACKEND")
	for _, r := range resp.WorkspaceRefs {
		commit := shortHash(r.CommitHash)
		if commit == "" {
			commit = "-"
		}
		branch := r.Ref
		if branch == "" {
			branch = "-"
		}
		src := r.Source
		if src == "" {
			src = "-"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", branch, commit, r.DisplayPath, src)
	}
	return w.Flush()
}

func runRemote(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("remote", flag.ContinueOnError)
	fs.SetOutput(errOut)
	verbose := fs.Bool("v", false, "Show remote URLs")
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("remote %s is not supported yet; remote -v shows synthesized monofs and backend remotes", strings.Join(fs.Args(), " "))
	}
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	resp, err := ctx.Client().SendCommand("refs")
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("remote: %s", resp.Error)
	}
	refs := resp.WorkspaceRefs
	// Scope to the current repository when cwd is inside one.
	currentRepo := ""
	if cwdRel, err := ctx.MonofsPath("."); err == nil && cwdRel != "" {
		for _, r := range refs {
			if cwdRel == r.DisplayPath || strings.HasPrefix(cwdRel, r.DisplayPath+"/") {
				if len(r.DisplayPath) > len(currentRepo) {
					currentRepo = r.DisplayPath
				}
			}
		}
	}
	selected := make([]sessionapi.WorkspaceRef, 0, len(refs))
	for _, r := range refs {
		if currentRepo == "" || r.DisplayPath == currentRepo {
			selected = append(selected, r)
		}
	}
	if len(selected) == 0 {
		fmt.Fprintln(out, "No repositories available.")
		return nil
	}
	for _, r := range selected {
		if !*verbose {
			fmt.Fprintln(out, "origin")
			if r.Source != "" {
				fmt.Fprintln(out, "backend")
			}
			continue
		}
		if len(selected) > 1 {
			fmt.Fprintf(out, "# %s\n", r.DisplayPath)
		}
		mountPath := ctx.MountRoot
		monofsURL := "monofs://" + r.DisplayPath
		if mountPath != "" {
			monofsURL = "monofs://" + filepath.Join(mountPath, r.DisplayPath)
		}
		fmt.Fprintf(out, "origin\t%s (fetch)\n", monofsURL)
		fmt.Fprintf(out, "origin\t%s (push)\n", monofsURL)
		if r.Source != "" {
			fmt.Fprintf(out, "backend\t%s (fetch)\n", r.Source)
			fmt.Fprintf(out, "backend\t%s (push)\n", r.Source)
		}
	}
	return nil
}

func runTags(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("tags", flag.ContinueOnError)
	fs.SetOutput(errOut)
	repo := fs.String("repo", "", "Repository display path")
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	resp, err := ctx.Client().SendRequest(sessionapi.SessionRequest{Action: "tags", RepoFilter: *repo})
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("tags: %s", resp.Error)
	}
	if len(resp.TagList) == 0 {
		fmt.Fprintln(out, "No tags.")
		return nil
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "TAG\tCOMMIT\tTAGGED")
	for _, t := range resp.TagList {
		fmt.Fprintf(w, "%s\t%s\t%s\n", t.Name, shortHash(t.CommitHash), t.TaggedAt)
	}
	return w.Flush()
}

func runBlame(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("blame", flag.ContinueOnError)
	fs.SetOutput(errOut)
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return usageErrorf("usage: keg blame <path>")
	}
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	p, err := ctx.MonofsPath(fs.Arg(0))
	if err != nil {
		return err
	}
	resp, err := ctx.Client().SendRequest(sessionapi.SessionRequest{Action: "blame", Path: p})
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("blame: %s", resp.Error)
	}
	for _, l := range resp.BlameLines {
		fmt.Fprintf(out, "%s %4d  %-20s %s\n", shortHash(l.Hash), l.LineNo, l.Author, l.Content)
	}
	return nil
}

func runResolve(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("resolve", flag.ContinueOnError)
	fs.SetOutput(errOut)
	ours := fs.Bool("ours", false, "Keep the local side")
	theirs := fs.Bool("theirs", false, "Keep the upstream/refreshed side")
	base := fs.Bool("base", false, "Keep the common base side (when recorded)")
	list := fs.Bool("list", false, "List unresolved conflicts")
	noStage := fs.Bool("no-stage", false, "Leave resolved files unstaged")
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	if *list {
		return runConflicts(opts, nil, out, errOut)
	}
	side := ""
	count := 0
	if *ours {
		side = "ours"
		count++
	}
	if *theirs {
		side = "theirs"
		count++
	}
	if *base {
		side = "base"
		count++
	}
	if count == 0 {
		return usageErrorf("usage: keg resolve --ours|--theirs [--base] [--no-stage] <paths...>")
	}
	if count > 1 {
		return usageErrorf("choose only one of --ours, --theirs, or --base")
	}
	if fs.NArg() == 0 {
		return usageErrorf("usage: keg resolve --%s <paths...>", side)
	}
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	paths := make([]string, 0, fs.NArg())
	for _, a := range fs.Args() {
		p, err := ctx.MonofsPath(a)
		if err != nil {
			return err
		}
		if p == "" {
			paths = nil
			break
		}
		paths = append(paths, p)
	}
	resp, err := ctx.Client().SendRequest(sessionapi.SessionRequest{
		Action: "resolve",
		Paths:  paths,
		Side:   side,
		Staged: !*noStage,
	})
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("resolve: %s", resp.Error)
	}
	if resp.Message != "" {
		fmt.Fprintln(out, resp.Message)
	}
	return nil
}

func runConflicts(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("conflicts", flag.ContinueOnError)
	fs.SetOutput(errOut)
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	resp, err := ctx.Client().SendCommand("conflicts")
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("conflicts: %s", resp.Error)
	}
	if len(resp.ConflictList) == 0 {
		fmt.Fprintln(out, "No unresolved conflicts.")
		return nil
	}
	for _, c := range resp.ConflictList {
		reason := ""
		if c.Reason != "" {
			reason = "  " + c.Reason
		}
		fmt.Fprintf(out, "UU %s%s\n", c.Path, reason)
	}
	return nil
}

func runDiscard(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("discard", flag.ContinueOnError)
	fs.SetOutput(errOut)
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	resp, err := ctx.Client().SendCommand("discard")
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("discard: %s", resp.Error)
	}
	if resp.Message != "" {
		fmt.Fprintln(out, resp.Message)
	} else {
		fmt.Fprintln(out, "Session discarded.")
	}
	return nil
}

// sortedKeys is a small helper for deterministic output in future commands.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
