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
	if cmd == "help" || cmd == "--help" || cmd == "-h" {
		if len(cmdArgs) == 0 {
			printUsage(out)
			return nil
		}
		if len(cmdArgs) > 1 {
			return usageErrorf("usage: keg help [command]")
		}
		return printCommandHelp(out, cmdArgs[0])
	}
	if hasHelpFlag(cmdArgs) {
		topic := cmd
		if cmd == "op" && len(cmdArgs) > 0 && cmdArgs[0] == "log" {
			topic = "oplog"
		}
		return printCommandHelp(out, topic)
	}
	switch cmd {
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
		if len(cmdArgs) > 0 && cmdArgs[0] == "prune" {
			return runOpPrune(opts, cmdArgs[1:], out, errOut)
		}
		return runOpLog(opts, cmdArgs, out, errOut)
	case "op":
		if len(cmdArgs) > 0 && cmdArgs[0] == "log" {
			return runOpLog(opts, cmdArgs[1:], out, errOut)
		}
		if len(cmdArgs) > 0 && cmdArgs[0] == "prune" {
			return runOpPrune(opts, cmdArgs[1:], out, errOut)
		}
		return usageErrorf("usage: keg op log | keg op prune [--keep N]")
	case "branch":
		return runBranch(opts, cmdArgs, out, errOut)
	case "switch", "checkout":
		return runSwitch(opts, cmdArgs, out, errOut)
	case "shelve":
		return runShelve(opts, cmdArgs, out, errOut)
	case "gc":
		return runGC(opts, cmdArgs, out, errOut)
	case "completion":
		return runCompletion(cmdArgs, out, errOut)
	case "monofs":
		return runMonofs(opts, cmdArgs, out, errOut)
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
	case "resolve":
		return runResolve(opts, cmdArgs, out, errOut)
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
