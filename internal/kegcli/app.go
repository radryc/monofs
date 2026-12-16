// Package kegcli implements the keg human-friendly VCS command line.
package kegcli

import (
	"errors"
	"fmt"
	"io"
	"strings"
)

// Version is injected at build time via -ldflags.
var Version = "dev"

type usageError string

func (e usageError) Error() string { return string(e) }

func usageErrorf(format string, args ...any) error {
	return usageError(fmt.Sprintf(format, args...))
}

type globalOptions struct {
	mount  string
	socket string
	dir    string
}

// Run executes a keg invocation and returns an error. main translates usage
// errors into exit code 2 and operational errors into exit code 1.
func Run(args []string, out, errOut io.Writer) error {
	opts, rest, err := parseGlobalFlags(args)
	if err != nil {
		return err
	}
	if len(rest) == 0 {
		printUsage(out)
		return nil
	}
	cmd := rest[0]
	cmdArgs := rest[1:]
	switch cmd {
	case "help", "--help", "-h":
		printUsage(out)
		return nil
	case "version", "--version", "-v":
		fmt.Fprintf(out, "keg %s\n", Version)
		return nil
	case "login":
		return runLogin(cmdArgs, out, errOut)
	case "logout":
		return runLogout(cmdArgs, out, errOut)
	case "auth":
		if len(cmdArgs) == 0 || cmdArgs[0] == "status" {
			return printAuthStatus(out)
		}
		if cmdArgs[0] == "logout" {
			return runLogout(cmdArgs[1:], out, errOut)
		}
		return usageErrorf("usage: keg auth status | keg auth logout")
	case "init":
		return runInit(cmdArgs, out, errOut)
	case "clone":
		return runClone(opts, cmdArgs, out, errOut)
	case "unmount":
		return runUnmount(cmdArgs, out, errOut)
	case "mounts":
		return runMounts(cmdArgs, out, errOut)
	case "start":
		return runStart(opts, cmdArgs, out, errOut)
	case "status", "summary":
		return runStatus(opts, cmdArgs, out, errOut)
	case "diff":
		return runDiff(opts, cmdArgs, out, errOut)
	case "log":
		return runLog(opts, cmdArgs, out, errOut)
	case "show":
		return runShow(opts, cmdArgs, out, errOut)
	case "add":
		return runAdd(opts, cmdArgs, out, errOut)
	case "rm":
		return runRm(opts, cmdArgs, out, errOut)
	case "mv":
		return runMv(opts, cmdArgs, out, errOut)
	case "restore":
		return runRestore(opts, cmdArgs, out, errOut)
	case "unstage":
		return runUnstage(opts, cmdArgs, out, errOut)
	case "commit":
		return runCommit(opts, cmdArgs, out, errOut)
	case "push":
		return runPush(opts, cmdArgs, out, errOut)
	case "pull":
		return runPull(opts, cmdArgs, out, errOut)
	case "undo":
		return runUndo(opts, cmdArgs, out, errOut)
	case "oplog":
		return runOpLog(opts, cmdArgs, out, errOut)
	case "op":
		if len(cmdArgs) > 0 && cmdArgs[0] == "log" {
			return runOpLog(opts, cmdArgs[1:], out, errOut)
		}
		return usageErrorf("usage: keg op log")
	case "branch":
		return runBranch(opts, cmdArgs, out, errOut)
	case "switch", "checkout":
		return runSwitch(opts, cmdArgs, out, errOut)
	case "shelve":
		return runShelve(opts, cmdArgs, out, errOut)
	case "unshelve":
		return runUnshelve(opts, cmdArgs, out, errOut)
	case "refs":
		return runRefs(opts, cmdArgs, out, errOut)
	case "remote":
		return runRemote(opts, cmdArgs, out, errOut)
	case "tags":
		return runTags(opts, cmdArgs, out, errOut)
	case "blame":
		return runBlame(opts, cmdArgs, out, errOut)
	case "conflicts":
		return runConflicts(opts, cmdArgs, out, errOut)
	case "discard":
		return runDiscard(opts, cmdArgs, out, errOut)
	default:
		return usageErrorf("unknown command %q (run 'keg help')", cmd)
	}
}

func parseGlobalFlags(args []string) (globalOptions, []string, error) {
	var opts globalOptions
	rest := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		takeValue := func() (string, error) {
			if i+1 >= len(args) {
				return "", usageErrorf("missing value for %s", arg)
			}
			i++
			return args[i], nil
		}
		switch {
		case arg == "--":
			rest = append(rest, args[i+1:]...)
			return opts, rest, nil
		case arg == "-C":
			v, err := takeValue()
			if err != nil {
				return opts, nil, err
			}
			opts.dir = v
		case strings.HasPrefix(arg, "-C") && len(arg) > 2:
			opts.dir = arg[2:]
		case arg == "--mount":
			v, err := takeValue()
			if err != nil {
				return opts, nil, err
			}
			opts.mount = v
		case strings.HasPrefix(arg, "--mount="):
			opts.mount = strings.TrimPrefix(arg, "--mount=")
		case arg == "--socket":
			v, err := takeValue()
			if err != nil {
				return opts, nil, err
			}
			opts.socket = v
		case strings.HasPrefix(arg, "--socket="):
			opts.socket = strings.TrimPrefix(arg, "--socket=")
		case strings.HasPrefix(arg, "-"):
			// Stop global parsing and let the command report unknown flags,
			// except for a bare -h/--help which shows keg help.
			if arg == "-h" || arg == "--help" {
				return opts, append([]string{"help"}, rest...), nil
			}
			return opts, append(rest, args[i:]...), nil
		default:
			rest = append(rest, arg)
		}
	}
	return opts, rest, nil
}

// ExitCode maps an error to a process exit code.
func ExitCode(err error) int {
	if err == nil {
		return 0
	}
	var ue usageError
	if errors.As(err, &ue) {
		return 2
	}
	return 1
}

func printUsage(w io.Writer) {
	fmt.Fprint(w, `keg - a comfortable VCS for MonoFS

Usage:
  keg [--mount <path>] [--socket <path>] [-C <dir>] <command> [args]

Getting started:
  login          Sign in with SSO and store refreshable credentials
  init <path>    Initialize and mount your MonoFS workspace at <path>
  clone <url>    Ingest/select a repository and create a shortcut directory
  unmount        Stop a keg-managed mount
  mounts         List keg-managed mounts
  logout         Remove stored credentials

Daily workflow:
  status         Show session status and changed files
  summary        Alias for status
  diff [path]    Show pending source changes (--deps, --staged)
  add <paths>    Stage source changes for the next commit
  rm <paths>     Remove paths and stage the deletion
  mv <src> <dst> Move/rename a path and stage the change
  restore [path] Discard local changes for paths (--staged to unstage)
  unstage [path] Remove staged entries without discarding changes
  commit         Create a local commit (auto-stages changes by default)
  commit --amend Amend the latest unpushed local commit
  undo           Undo the most recent local operation
  op log         Show the undoable operation log
  log            Show local commit history (--upstream, -n N, --oneline)
  show <id>      Show local commit details
  pull           Refresh the workspace from upstream
  push           Publish pending local commits upstream
  branch         List/create/switch/delete logical branches
  switch         Switch lightweight branch (alias: checkout)
  shelve         Save local changes aside and clean the working tree
  unshelve       Restore shelved changes
  discard        Abandon all local changes
  conflicts      List unresolved merge conflicts
  refs           Show tracked refs for mounted repositories
  remote -v      Show monofs and backend repository paths
  tags           List upstream tags (--repo <display-path>)
  blame <path>   Show line-level authorship for a file
  start          Start a write session explicitly

Global flags:
  --mount <path>   Select a keg mount explicitly
  --socket <path>  Talk to a specific session socket
  -C <dir>         Run as if started in <dir>

Environment:
  KEG_CONFIG_DIR          Config/registry directory (default ~/.config/keg)
  KEG_STATE_DIR           Per-mount runtime state root
  KEG_SOCKET              Session socket override
  KEG_MOUNT               Reserved; use --mount
  KEG_CLIENT_BINARY       monofs-client path used by 'keg init'
  KEG_OIDC_ISSUER         OIDC issuer for login
  KEG_OIDC_CLIENT_ID      OIDC client ID for login
  KEG_OIDC_CLIENT_SECRET  OIDC client secret (if confidential client)
  MONOFS_TOKEN            Break-glass bearer token
`)
}
