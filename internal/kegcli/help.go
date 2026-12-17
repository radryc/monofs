package kegcli

import (
	"fmt"
	"io"
	"sort"
	"strings"
)

type helpEntry struct {
	section string
	usage   string
	summary string
	body    string
}

// commandHelp holds curated per-command help. Keeping it separate from flag
// parsing lets us present readable, consistent help for every subcommand,
// including those that have no flags or use multi-word forms (shelve list).
var commandHelp = map[string]helpEntry{
	"login": {
		section: "Setup",
		usage:   "keg login [--issuer URL] [--client-id ID] [--audience AUD] [--router ADDR] [--client-secret SECRET] [--auth-code] [--redirect-uri URL] [--no-browser] [--status]",
		summary: "Sign in with SSO and store refreshable credentials",
		body: `Runs the OIDC Authorization Code flow via the Authentik browser page.
By default keg uses the OAuth 2.0 device flow and prints a short code and URL
to approve in a browser. Use --auth-code to force the Authorization Code +
PKCE loopback flow instead (requires a registered redirect URI, e.g.
http://127.0.0.1:18081/auth/callback).

The password is entered only in the Authentik browser page; keg has no
username/password flags. For confidential OIDC clients pass the client secret
via the KEG_OIDC_CLIENT_SECRET environment variable to keep it out of shell
history and process arguments.

On success, credentials are stored in ~/.config/keg/credentials.json (0600)
and non-secret defaults (issuer, client id, audience, router) are remembered
in config.json, so later invocations can simply run 'keg login'.

Flags:
  --issuer URL          OIDC issuer (application URL, e.g. https://idp/application/o/monofs/)
  --client-id ID        OIDC client id
  --client-secret SEC   OIDC client secret (prefer KEG_OIDC_CLIENT_SECRET)
  --audience AUD        Expected token audience
  --scopes SCOPES       Space/comma separated scopes (default openid profile email offline_access)
  --router ADDR         MonoFS router gRPC address (default localhost:9090)
  --auth-code           Force PKCE authorization-code flow instead of device flow
  --redirect-uri URL    Loopback redirect URI for PKCE (must be registered with the IdP)
  --no-browser          Do not try to open a browser automatically
  --status              Show stored credential and mount status instead of logging in
  --timeout DURATION    Maximum time to wait for browser approval (default 5m)

Examples:
  keg login
  keg login --issuer http://authentik.strata.local/application/o/monofs/ \
    --client-id monofs --audience monofs --router localhost:9090
  keg login --auth-code --redirect-uri http://127.0.0.1:18081/auth/callback`,
	},
	"logout": {
		section: "Setup",
		usage:   "keg logout",
		summary: "Remove stored SSO credentials",
		body: `Deletes ~/.config/keg/credentials.json. Running mounts are left alone
and may keep their in-memory tokens until they expire; use 'keg unmount' to
stop them. Non-secret config (issuer, router, client id, secret) is retained.`,
	},
	"auth": {
		section: "Setup",
		usage:   "keg auth status | keg auth logout",
		summary: "Inspect or clear stored credentials",
		body:    `Alias for 'keg login --status' and 'keg logout'.`,
	},
	"init": {
		section: "Setup",
		usage:   "keg init <mount-path> [--router ADDR] [--client-binary PATH] [--wait DURATION] [--force] [--use-external-addrs]",
		summary: "Initialize and mount a per-user MonoFS workspace",
		body: `Creates the mount point if needed, starts monofs-client in the
background with --writable --virtual-monorepo and isolated overlay/cache state
under $XDG_STATE_HOME/keg/mounts/<hash>/, then waits for the session socket.

Requires 'keg login' first (or MONOFS_TOKEN). The mount uses the stored
credentials file and refreshes tokens automatically; re-running 'keg login'
updates a running mount without restarting it.

The mount is registered in ~/.config/keg/mounts.json and becomes the default
mount. Running 'keg init' again for the same path is idempotent and replaces a
stale mount record. A non-empty directory is refused unless --force is given.

Flags:
  --router ADDR         Override router address
  --client-binary PATH  Path to monofs-client (default: PATH or sibling binary)
  --wait DURATION       Wait for the session socket (default 30s)
  --force               Allow a non-empty mount directory
  --use-external-addrs  Request router-advertised external node addresses

Example:
  keg init /home/user/monofs`,
	},
	"unmount": {
		section: "Setup",
		usage:   "keg unmount [mount-path] [--wait DURATION] [--force]",
		summary: "Stop a keg-managed mount",
		body: `Stops the monofs-client process for the current mount, or the mount at
the given path, and removes its entry from mounts.json. Overlay data is kept
under the state directory so local changes are not lost.

If the mount point is busy (for example a shell has its cwd inside it), cd out
first. If monofs-client does not exit within --wait, --force kills it; a stale
FUSE mount may then need 'fusermount3 -u <mount-path>'.`,
	},
	"mounts": {
		section: "Setup",
		usage:   "keg mounts",
		summary: "List keg-managed mounts and their status",
		body:    `Shows each registered mount, whether its client process is running, its PID and session socket. The default mount is marked with '*'.`,
	},

	"start": {
		section: "Daily workflow",
		usage:   "keg start",
		summary: "Start the write session explicitly (optional)",
		body: `The overlay write session starts automatically on the first file write;
'keg start' is only needed if you want to force it before any edit.`,
	},
	"status": {
		section: "Daily workflow",
		usage:   "keg status [--short|-s] [--deps]",
		summary: "Show session status and changed files in the current scope",
		body: `Displays the current branch, mount path, unresolved conflicts, staged
changes, unstaged changes, pending local commits and dependency changes.

Scope is derived from the current directory: inside a repository or directory,
only changes under that path are shown; at the mount root all repositories are
shown. --short prints compact status lines (A/M/D/UU). --deps includes
dependency/blob changes. 'keg summary' is an alias.`,
	},
	"summary": {
		section: "Daily workflow",
		usage:   "keg summary [--short] [--deps]",
		summary: "Alias for keg status",
		body:    `See 'keg help status'.`,
	},
	"diff": {
		section: "Daily workflow",
		usage:   "keg diff [--staged|--cached] [--deps] [path]",
		summary: "Show pending source changes",
		body: `Prints unified diffs for changes in the current scope.

By default shows working-tree changes; --staged shows the staged snapshot
against the base. 'path' narrows the diff to a file or directory. --deps
includes dependency/blob diffs.

If the scoped repository is clean, prints a short no-changes message.`,
	},
	"add": {
		section: "Daily workflow",
		usage:   "keg add <paths...>",
		summary: "Stage source changes for the next commit",
		body: `Stages pending workspace changes under the given paths. Paths are
relative to the current directory, may be files, directories, or '.', and must
be inside the keg mount. Staging snapshots whole files for the next commit.

'keg commit' auto-stages all pending changes in scope by default, so 'add' is
only needed for partial commits (then use 'keg commit --no-stage') or to
resolve a conflict.`,
	},
	"rm": {
		section: "Daily workflow",
		usage:   "keg rm <paths...>",
		summary: "Remove paths and stage the deletion",
		body:    `Removes files or directories from the mounted workspace and stages the deletion/removal changes for the next commit.`,
	},
	"mv": {
		section: "Daily workflow",
		usage:   "keg mv <src> <dst>",
		summary: "Move/rename a path and stage the change",
		body: `Moves a file, symlink, or directory inside the mount. The source is
recorded as deleted and the destination as created; both are left unstaged for
the next commit. Moving dependency paths is not supported.`,
	},
	"restore": {
		section: "Daily workflow",
		usage:   "keg restore [--staged|--cached] [paths...]",
		summary: "Discard local changes or unstage entries",
		body: `Without --staged, restores the given paths (or the current directory
scope if omitted) to upstream state: created files are removed, modified files
revert to the backend version, deleted files are restored, and staged entries
for those paths are cleared.

With --staged, removes staged index entries only, leaving working files
unchanged. The operation is recorded in the op log and can be undone.`,
	},
	"unstage": {
		section: "Daily workflow",
		usage:   "keg unstage [paths...]",
		summary: "Remove staged entries without touching working files",
		body:    `Removes staged entries matching the given paths, or the current directory scope if omitted.`,
	},
	"commit": {
		section: "Daily workflow",
		usage:   "keg commit [-m MESSAGE | --message MESSAGE] [--amend] [--no-stage] [--author-name NAME] [--author-email EMAIL] [--push-mode squash|preserve] [paths...]",
		summary: "Create a local virtual commit (auto-stages changes by default)",
		body: `Stages all pending workspace changes in the current scope, unless
--no-stage is given, and creates a local virtual commit from the staged index.
Nothing is pushed upstream; use 'keg push' for that.

Optional paths restrict the commit to those files/directories (relative to
cwd; they may span multiple repositories). With explicit paths only changes
under those paths are auto-staged and only staged entries under those paths are
committed. Without -m on an interactive terminal, commit opens $KEG_EDITOR /
$GIT_EDITOR / $VISUAL / $EDITOR (fallback vi) for the message.

Commits are scoped to the current directory/repo and record the author and
message. --amend updates the latest unpushed local commit on the current
branch, folding in any staged/auto-staged changes and/or updating its message
and author.

Author defaults come from KEG_AUTHOR_*, MONOFS_AUTHOR_*, GIT_AUTHOR_*, and
GIT_COMMITTER_* environment variables.

Flags:
  -m, --message MSG     Commit message
  --amend               Amend the latest unpushed local commit
  --no-stage, --staged  Commit only already-staged entries
  --author-name NAME    Author name
  --author-email EMAIL  Author email
  --push-mode MODE      Preferred later push mode: squash or preserve
  --branch-strategy S   Reserved compatibility flag (ignored)

Examples:
  keg commit -m "Fix search path"
  keg add a.go && keg commit --no-stage -m "Only a.go"
  keg commit --amend -m "Better message"
  keg commit -m "span repos" ../repo-a ../repo-b`,
	},
	"log": {
		section: "Daily workflow",
		usage:   "keg log [--oneline] [-n N] [--upstream] [--repo PATH] [--limit N]",
		summary: "Show local commit history (or upstream history)",
		body: `Lists local virtual commits, newest first, filtered to the current
repository/path scope when run inside a repository. --oneline prints one line
per commit; -n limits local entries.

With --upstream, queries remote commit history via the router/fetcher; use
--repo to select a repository display path and --limit to cap entries.`,
	},
	"show": {
		section: "Daily workflow",
		usage:   "keg show <commit>",
		summary: "Show details of a local commit",
		body:    `Prints commit metadata and the file operations it contains. Accepts a full local commit id or an unambiguous prefix.`,
	},
	"branch": {
		section: "Branches",
		usage:   "keg branch [list] | keg branch create <name> | keg branch rename <old> <new> | keg branch delete [-f] <name>",
		summary: "List, create, or delete lightweight branches",
		body: `Branches are lightweight delta layers over the live mount: each
branch stores only files/overlay state touched locally plus the upstream base
commit per repository, never a whole-monorepo snapshot.

'keg branch' lists branches with pending local commit counts. 'create' forks
the current working state into a new branch without switching to it (equivalent
to switch -c followed by switching back). 'delete' removes a branch; it refuses
the current branch and refuses branches with unpushed commits unless -f is
given. Branch operations are undoable.

Subcommands:
  list                  Show branches
  create <name>         Create a branch at current state without switching
  rename <old> <new>    Rename a non-current branch (also updates commits/mappings)
  delete [-f] <name>    Delete a branch

Examples:
  keg branch
  keg branch create feature-x
  keg branch delete feature-x`,
	},
	"switch": {
		section: "Branches",
		usage:   "keg switch <name> | keg switch -c <name> | keg switch -",
		summary: "Switch lightweight branch (alias: checkout)",
		body: `Switches the working overlay to another branch's delta.

Uncommitted changes that are safe to move are carried to the target branch.
New changes that would overwrite branch-specific content are refused with a
message suggesting 'keg shelve' or committing first. If the target branch's
base commit drifted upstream for touched repositories, switching reports drift
instead of applying stale content.

-c creates a new branch from the current state and switches to it. '-' switches
back to the previously active branch. 'keg checkout' is an alias.`,
	},
	"checkout": {
		section: "Branches",
		usage:   "keg checkout [-c] <name>",
		summary: "Alias for keg switch",
		body:    `See 'keg help switch'.`,
	},
	"shelve": {
		section: "Branches",
		usage:   "keg shelve [name] | keg shelve list | keg shelve delete <name>",
		summary: "Save local changes aside or manage shelves",
		body: `Snapshots the current working delta into a content-addressed shelf
and clears the working overlay, leaving the branch and commits intact. Use it
to test something on a clean tree or before a conflicting switch.

'unshelve' restores a shelf if current changes do not overlap its paths.
'Shelve list' shows shelves with name, id, timestamp and file count; 'shelve
delete <name>' removes one. Shelve/unshelve/delete are recorded in the op log
and undoable.

Examples:
  keg shelve experiment-1
  keg shelve list
  keg unshelve experiment-1
  keg shelve delete experiment-1`,
	},
	"unshelve": {
		section: "Branches",
		usage:   "keg unshelve [name|latest]",
		summary: "Restore shelved changes",
		body: `Restores the named shelf, or the most recent shelf when no name is
given. Refuses if current local changes overlap the shelf's paths. The shelf is
removed after a successful restore; 'keg undo' restores both the shelf and the
previous working state.`,
	},
	"undo": {
		section: "Recovery",
		usage:   "keg undo",
		summary: "Undo the most recent local operation",
		body: `Restores the overlay, staged entries, conflicts, logical branch,
local commit ids, branch records, and shelf records to the state before the
most recent undoable operation (add, rm, mv, restore, commit, amend, branch
create/switch/delete, shelve, unshelve, ...).

Irreversible operations (such as push) cannot be undone. Repeated 'keg undo'
walks backward through the operation history.`,
	},
	"oplog": {
		section: "Recovery",
		usage:   "keg oplog | keg oplog prune [--keep N]",
		summary: "Show or prune the undoable operation log (alias: keg op log)",
		body: `Lists recorded operations newest first with id, kind, timestamp and
description. 'keg op log' is an alias.

'keg oplog prune [--keep N]' (or 'keg op prune [--keep N]') removes older
operation-log entries, keeping the N most recent operations (default 100), then
runs blob garbage collection. Pruning discards the ability to undo the pruned
operations; the kept operations remain undoable.`,
	},
	"op": {
		section: "Recovery",
		usage:   "keg op log | keg op prune [--keep N]",
		summary: "Operation log subcommands",
		body:    `'keg op log' shows the operation log; 'keg op prune [--keep N]' keeps only the N most recent operations and runs blob GC.`,
	},
	"gc": {
		section: "Recovery",
		usage:   "keg gc",
		summary: "Remove unreferenced snapshot blobs",
		body: `Garbage-collects content-addressed blobs under the overlay that are
not referenced by any branch, branch base blob, shelf, or operation-log
snapshot. Referenced blobs are retained. Prints the removed blob count and
bytes reclaimed.`,
	},
	"discard": {
		section: "Recovery",
		usage:   "keg discard",
		summary: "Abandon all local session changes",
		body: `Discards the current overlay write session and all local changes,
including branches/shelves/op log for that session. Use with care; unlike
restore/undo this is not reversible.`,
	},

	"pull": {
		section: "Sync",
		usage:   "keg pull",
		summary: "Refresh workspace repos from upstream and merge local changes",
		body: `Refreshes Git-backed workspace repositories from their upstream
sources via the router/fetcher. Repositories without an upstream source,
branch, or base commit (for example managed KVS namespaces) are skipped with a
notice.

Local working changes are 3-way merged onto refreshed content; conflicts are
recorded and shown by 'keg status'/'keg conflicts'. Pending unpushed local
commits block pull (push first). Stored lightweight branches are also
reconciled: untouched repository bases advance, touched files are 3-way merged
against stored base blobs, and conflicts are recorded on the branch snapshot.

Dependency/blob changes block pull; push or discard them first ('keg push-deps').`,
	},
	"push": {
		section: "Sync",
		usage:   "keg push [--push-mode squash|preserve] [-u] [origin|backend]",
		summary: "Publish pending local commits upstream",
		body: `Sends pending local virtual commits on the current logical branch to
the router/fetcher workspace push path. --push-mode squash combines commits per
repository; preserve replays each commit with provenance trailers. If omitted,
the mode chosen at commit time or router configuration is used.

Positional arguments are accepted only for 'origin'/'backend' or the current
branch name; arbitrary refspecs/other branches are not supported in v1.
Push is not undoable.`,
	},
	"clone": {
		section: "Sync",
		usage:   "keg clone <url> [dir] [--ref BRANCH] [--source-id PATH] [--wait DURATION]",
		summary: "Ingest a repository if needed and make it available",
		body: `Resolves the URL to a workspace repository. If the repository is not
present in MonoFS, keg ingests it through the router (with streaming progress),
reloads the workspace manifest, and waits for the repository to appear.

If run outside the mount, creates a symlink shortcut dir -> <mount>/<display
path>. If run inside the mounted workspace, the repo is already exposed at its
display path; keg prints that path instead of trying to create a symlink under
the read-only workspace root.

Examples:
  cd ~/work && keg clone https://github.com/acme/repo
  keg clone https://github.com/acme/repo my-local-name
  keg clone https://github.com/acme/repo --ref release/1`,
	},
	"refs": {
		section: "Inspect",
		usage:   "keg refs",
		summary: "Show tracked refs and backend sources for mounted repos",
		body:    `Lists each included workspace repository with its tracked branch, base commit, display path and backend source URL (or '-' when none), e.g. managed/KVS repositories without a Git branch.`,
	},
	"remote": {
		section: "Inspect",
		usage:   "keg remote -v",
		summary: "Show synthesized monofs and backend remotes",
		body: `Shows remotes for the current repository scope (or all repositories
when run at the mount root):

  origin   monofs://<mount>/<display-path>   (fetch/push)
  backend  <repository source URL>           (fetch/push, when present)

Remotes are read-only/synthesized; remote add/remove/set-url is not supported.`,
	},
	"tags": {
		section: "Inspect",
		usage:   "keg tags [--repo PATH]",
		summary: "List upstream tags",
		body:    `Queries upstream tags for a workspace repository (defaults to the current repository/source when available).`,
	},
	"blame": {
		section: "Inspect",
		usage:   "keg blame <path>",
		summary: "Show line-level authorship for a file",
		body:    `Fetches upstream blame information for a file in a workspace repository. The path may be relative to the current directory or a workspace-relative monofs path.`,
	},
	"resolve": {
		section: "Sync",
		usage:   "keg resolve --ours|--theirs [--base] [--no-stage] <paths...>\n  keg resolve --list",
		summary: "Resolve merge conflicts by choosing one side",
		body: `Resolves recorded pull/branch merge conflicts by writing a chosen
side into the working overlay and clearing the conflict record. Paths may be
files or directories (relative to cwd) and may span repositories; '.' resolves
conflicts in the current scope.

Sides:
  --ours     Keep the local version
  --theirs   Keep the upstream/refreshed version
  --base     Keep the common base version (when recorded)

Delete/modify conflicts are handled by creating or deleting the overlay file as
appropriate. By default the resolved path is staged automatically; use
--no-stage to review first (then run 'keg add' or 'keg commit'). Resolution is
recorded in the operation log and can be undone.

Examples:
  keg conflicts
  keg resolve --ours path/to/file.go
  keg resolve --theirs . --no-stage
  keg resolve --list`,
	},
	"conflicts": {
		section: "Inspect",
		usage:   "keg conflicts",
		summary: "List unresolved merge conflicts",
		body:    `Lists unresolved conflicts from pull/branch merges. Resolve by editing the file to the desired content; 'keg add <path>' clears the conflict marker so the file can be committed.`,
	},
	"completion": {
		section: "Inspect",
		usage:   "keg completion bash|zsh|fish",
		summary: "Print a shell completion script",
		body: `Prints a completion script to stdout. Install it with:
  bash: source <(keg completion bash)
  zsh:  keg completion zsh > ~/.zfunc/_keg
  fish: keg completion fish | source`,
	},
	"monofs": {
		section: "MonoFS extras",
		usage:   "keg monofs <search|setup|blobs-info|push-deps|list|stat|read|write|mkdir> ...",
		summary: "MonoFS-specific tools (search, deps, setup, low-level FS)",
		body: `Exposes MonoFS-specific features that are outside the git-like
workflow, equivalent to the legacy monofs-session commands. Alternatively run
the monofs-session binary directly.

Subcommands:
  search [--query Q|--symbol NAME] [--max-results N] [--regex] [--case-sensitive]
         [--file-pattern GLOB] [--storage-id ID] [--search ADDR] [--token TOKEN]
         Query the MonoFS search service. Defaults: $MONOFS_SEARCH_ADDR or
         localhost:9100.
  setup [--tools go,npm,pip,bazel,cargo|all] [--shell posix|fish|json]
         Create dependency cache directories under <mount>/dependency and print
         environment exports for eval. Run as:
           eval $(keg monofs setup)
         (mount resolved from current keg mount or --mount).
  blobs-info [--format table|json] [--detailed]
         Summarize dependency/blob files tracked in the current session.
  push-deps | push-blobs
         Upload dependency blobs to the storage backend and clear them from the
         overlay. Source changes use 'keg push' instead.
  list [path] [--json]
         List a directory (alias: ls). Paths are relative to cwd/mount.
  stat <path> [--json]
         Show file/directory metadata.
  read <path> [--output FILE] [--offset N] [--size N] [--max-bytes N]
         Read a file to stdout or --output (alias: cat).
  write <path> [--file FILE|--content TEXT] [--mode 0644] [--parents]
         Write a file (content from --file, --content, or stdin).
  mkdir <path> [--mode 0755]
         Create a directory.

Note: '--mount <path>' is a global keg flag and must be given before the
subcommand, e.g. 'keg --mount /path/mount monofs setup'.`,
	},
	"help": {
		section: "Inspect",
		usage:   "keg help [command]",
		summary: "Show general help or help for one command",
		body:    `Run 'keg help' for grouped command overview, or 'keg help <command>' for detailed usage, flags and examples. 'keg <command> --help' is equivalent.`,
	},
}

var helpAliases = map[string]string{
	"summary":  "summary",
	"checkout": "switch",
	"oplog":    "oplog",
	"ls":       "status",
	"cat":      "show",
}

const generalHelp = `keg - a comfortable VCS CLI for MonoFS

Usage:
  keg [--mount <path>] [--socket <path>] [-C <dir>] <command> [args]
  keg help [<command>]

Run 'keg help <command>' (or 'keg <command> --help') for detailed help on any
command.

Setup:
  login          Sign in with SSO and store refreshable credentials
  logout         Remove stored credentials
  auth           Inspect or clear credentials (auth status|logout)
  init <path>    Initialize and mount a per-user MonoFS workspace
  unmount        Stop a keg-managed mount
  mounts         List keg-managed mounts

Daily workflow:
  start          Start the write session explicitly (optional)
  status         Show status and changed files in the current scope (alias: summary)
  diff           Show changes (--staged, --deps, [path])
  add <paths>    Stage source changes (optional; commit auto-stages by default)
  rm <paths>     Remove paths and stage deletion
  mv <src> <dst> Move/rename a path and stage the change
  restore        Discard local changes or unstage (--staged)
  unstage        Remove staged entries only
  commit         Create a local virtual commit (--amend, --no-stage, -m)
  log            Show local commit history (--upstream, --oneline, -n N)
  show <id>      Show local commit details
  discard        Abandon all local session changes

Branches and recovery:
  branch         List/create/delete lightweight branches
  switch         Switch branch (alias: checkout; -c create+switch)
  shelve         Save changes aside / list / delete shelves
  unshelve       Restore shelved changes
  undo           Undo the most recent local operation
  oplog          Show or prune operation log (alias: op log/prune)
  gc             Garbage-collect unreferenced snapshot blobs

Sync and inspect:
  pull           Refresh workspace from upstream with 3-way branch merge
  push           Publish pending local commits upstream
  clone <url>    Ingest a repository if needed and make it available
  remote -v      Show synthesized monofs and backend remotes
  refs           Show tracked workspace repositories and refs
  tags           List upstream tags
  blame <path>   Show line-level authorship
  conflicts      List unresolved merge conflicts
  resolve        Resolve conflicts (--ours / --theirs / --base)

Misc:
  completion     Print shell completion (bash|zsh|fish)
  monofs         MonoFS extras: search, setup, blobs/deps, low-level FS
  help           Show this help or help for a command

Global flags:
  --mount <path>   Select a keg mount explicitly
  --socket <path>  Talk to a specific session socket
  -C <dir>         Run as if started in <dir>

Environment:
  KEG_CONFIG_DIR          Config/registry directory (default ~/.config/keg)
  KEG_STATE_DIR           Per-mount runtime state root
  KEG_SOCKET              Session socket override
  KEG_CLIENT_BINARY       monofs-client path used by 'keg init'
  KEG_OIDC_ISSUER         OIDC issuer for login
  KEG_OIDC_CLIENT_ID      OIDC client ID for login
  KEG_OIDC_CLIENT_SECRET  OIDC client secret (if confidential client)
  MONOFS_TOKEN            Break-glass bearer token

Difference from monofs-session:
  keg is the high-level human VCS workflow (SSO login/init, scoped status and
  commits, auto-staging, lightweight delta branches, shelves, undo/oplog, gc,
  remote -v, clone). monofs-session is the lower-level session/socket CLI for
  MonoFS-specific features that keg does not expose yet (search, setup, blob
  deps, low-level list/stat/read/write/mkdir) and legacy session commands.
  Both use the same overlay/session socket and stored commits.
`

func printCommandHelp(w io.Writer, topic string) error {
	topic = strings.ToLower(strings.TrimSpace(topic))
	if alias, ok := helpAliases[topic]; ok {
		topic = alias
	}
	entry, ok := commandHelp[topic]
	if !ok {
		return usageErrorf("unknown help topic %q (run 'keg help' for commands)", topic)
	}
	fmt.Fprintf(w, "%s\n\n", entry.summary)
	fmt.Fprintf(w, "Usage:\n  %s\n\n", entry.usage)
	if strings.TrimSpace(entry.body) != "" {
		fmt.Fprintln(w, entry.body)
	}
	return nil
}

func printUsage(w io.Writer) {
	fmt.Fprint(w, generalHelp)
}

// helpTopics returns sorted command names (used in tests/documentation).
func helpTopics() []string {
	topics := make([]string, 0, len(commandHelp))
	for name := range commandHelp {
		topics = append(topics, name)
	}
	sort.Strings(topics)
	return topics
}

func hasHelpFlag(args []string) bool {
	for _, arg := range args {
		if arg == "-h" || arg == "--help" {
			return true
		}
	}
	return false
}
