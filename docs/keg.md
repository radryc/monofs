# keg — comfortable VCS CLI for MonoFS

`keg` is a human-friendly version control CLI for MonoFS mounts. It uses
git-familiar commands with MonoFS-native semantics: a mounted workspace, local
virtual commits, SSO-authenticated per-user mounts, lightweight delta branches,
shelving, and undo.

The legacy `monofs-session` binary remains available for low-level/session
commands and compatibility.

## Quick start

```bash
# 1. Sign in with SSO (device flow, or PKCE loopback fallback).
# --client-id defaults to "monofs" and --audience defaults to the client ID;
# --router defaults to localhost:9090. Once logged in, these values are saved
# in ~/.config/keg/config.json so later re-logins only need `keg login`.
keg login --issuer https://idp.example

# 2. Mount your per-user MonoFS workspace.
keg init /path/to/mount --client-binary /path/to/monofs-client

# 3. Work in a repository.
cd /path/to/mount/github.com/acme/repo
keg status
# ... edit files ...
keg diff
keg commit -m "Fix search path"      # auto-stages workspace changes by default
keg log
keg push
keg pull
```

## Core commands

| Command | Purpose |
|---|---|
| `keg login --issuer URL [--client-id ID] [--audience AUD] [--router addr]` | SSO login (device flow by default; `--auth-code --redirect-uri ...` forces PKCE loopback). Defaults: `--client-id monofs`, `--audience` = client ID, `--router localhost:9090`. Saves refreshable credentials under `~/.config/keg/credentials.json` (0600) and remembers settings in `~/.config/keg/config.json`. Use `--status` to inspect, `keg logout` to remove. |
| `keg init <path>` | Starts a per-user writable virtual-monorepo `monofs-client` mount, isolated state/overlay under `$XDG_STATE_HOME/keg/mounts/<hash>/`, registers it. Idempotent. |
| `keg unmount [path]` / `keg mounts` | Stop/list keg-managed mounts. |
| `keg status` / `keg summary` | Branch, mount, conflicts, staged/unstaged files, pending local commits (`--short`, `--deps`). |
| `keg diff [--staged] [path]` | Working diff, or staged diff with `--staged`; `--deps` includes dependency changes. |
| `keg add <paths...>` | Partial staging (paths/directories/`.`). |
| `keg rm <paths...>` | Delete paths and stage the deletion. |
| `keg mv <src> <dst>` | Move/rename files, symlinks, or directories. |
| `keg restore [--staged] [paths...]` | Discard local changes for paths (or all); `--staged` unstages only. |
| `keg unstage [paths...]` | Remove staged entries without touching working files. |
| `keg commit [-m msg] [--amend] [--no-stage] [paths...]` | Create local virtual commit. Default auto-stages all pending source changes in the working scope; explicit paths restrict scope (may span repositories). Opens `$EDITOR` when `-m` is omitted on a TTY. `--amend` updates the latest unpushed local commit. |
| `keg log [--upstream] [--oneline] [-n N]` | Local commit history; `--upstream` shows remote history. |
| `keg show <id>` | Details and file operations of a local commit. |
| `keg branch` | List branches; `create <name>` forks current state without switching; `rename <old> <new>` renames a non-current branch; `delete [-f] <name>`. |
| `keg switch <name>` / `keg switch -c <name>` / `keg switch -` / `keg checkout` | Switch lightweight branch or create+switch; `-` returns to the previous branch. Uncommitted changes are carried when safe; overlapping changes are refused with a `keg shelve` suggestion. |
| `keg shelve [name]` / `keg unshelve [name]` | Save the working delta aside / restore it. `keg shelve list` and `keg shelve delete <name>` manage shelves. |
| `keg undo` / `keg op log` / `keg op prune [--keep N]` | Undo the latest local operation / inspect or prune operation history (prune also runs blob GC). |
| `keg pull` | Refresh workspace repositories from upstream; merges local changes and records conflicts. |
| `keg push [--push-mode squash|preserve]` | Publish pending local commits on the current branch upstream. |
| `keg refs` | Tracked branch/commit/backend source for mounted repositories. |
| `keg remote -v` | Synthesized remotes: `origin monofs://<mount>/<display-path>` and `backend <source-url>` (when present). |
| `keg clone <url> [dir]` | Ensure repository is available (ingesting through the router if needed and reloading the workspace), then create a symlink directory to the workspace repo. |
| `keg gc` | Remove unreferenced content-addressed snapshot blobs (branches, shelves, and op log references are kept). |
| `keg completion bash|zsh|fish` | Print shell completion script. |
| `keg monofs <subcommand>` | MonoFS extras: `search`, `setup`, `blobs-info`, `push-deps`/`push-blobs`, `list`/`ls`, `stat`, `read`/`cat`, `write`, `mkdir`. Dependencies under `dependency/` remain visible and writable for builds. |
| `keg resolve --ours|--theirs [--base] [paths...]` | Resolve merge conflicts by choosing a side; writes the chosen content/deletion, clears the conflict, stages by default (`--no-stage` to review). `--list` lists conflicts. |
| `keg tags` / `keg blame <path>` / `keg conflicts` / `keg discard` | Upstream reads, conflicts, and session reset. |

## Global flags and environment

- `--mount <path>`: select a keg-managed mount explicitly.
- `--socket <path>`: talk to a specific session socket.
- `-C <dir>`: run as if started in `<dir>`.
- `KEG_CONFIG_DIR`: config/credentials/mount registry directory (default `~/.config/keg`).
- `KEG_STATE_DIR`: per-mount runtime state root (default `$XDG_STATE_HOME/keg/mounts`).
- `KEG_CREDENTIALS_FILE`: override credentials file (used by `monofs-client --token-file`).
- `KEG_CLIENT_BINARY`: `monofs-client` path for `keg init`.
- `KEG_OIDC_ISSUER`, `KEG_OIDC_CLIENT_ID`, `KEG_OIDC_CLIENT_SECRET`, `KEG_OIDC_AUDIENCE`: SSO defaults.
- `MONOFS_TOKEN`: break-glass bearer token.

## Lightweight branches and shelves

Branches store only local overlay deltas plus the per-repository base commits at
branch creation — never a full snapshot of the mounted monorepo. Switching
materializes only paths touched by the old or target branch, leaving everything
else live from the mount. If upstream moved a touched repository's base commit,
switching reports drift instead of silently applying stale content.

`keg shelve` snapshots the current working delta (content-addressed blobs) and
clears the working overlay; `keg unshelve` restores it if paths do not overlap.

On `keg pull`, base refs for untouched repositories are advanced, and branches
that touch refreshed paths are 3-way merged against stored base blobs (conflicts
are recorded on the branch snapshot and become visible on switch). Branch and
shelf records are included in the undo snapshot, so `keg undo` restores records
as well as working state.


## keg vs monofs-session

Both tools talk to the same MonoFS writable overlay session over the Unix
session socket and share the same server-side commit/push/pull protocol, but
they serve different layers:

| Area | keg | monofs-session |
|---|---|---|
| Focus | Human VCS workflow for day-to-day source changes | Low-level session/socket CLI and MonoFS-specific tools |
| Auth & mount | `keg login` (SSO, token refresh), `keg init /path`, `keg unmount`, `keg mounts` | Assumes a running writable `monofs-client` mount; no login or mount lifecycle |
| Scoping | Status/diff/log/commit/restore are scoped to cwd/repo by default | Commands operate on the whole mounted workspace |
| Staging | `commit` auto-stages all changes in scope; `add` for partial staging; `unstage` and `diff --staged` | Explicit `add`/`rm` snapshot whole files into the staged index; `commit` commits whatever is staged |
| Commit extras | `commit --amend`, `show <id>`, `oplog`, `undo` | No amend/show/undo; `log` local list and `--upstream` |
| Branches | Lightweight delta branches: `branch create`, `switch -c`, switch with safe dirty-change carry/refusal, base-drift detection, pull merges branch bases | Logical branch label only; `branch switch` changes the current label without rewriting the working tree |
| Shelves / recovery | `shelve`/`unshelve` (list/delete), `undo` across mutations and branch/shelf records, `gc` for snapshot blobs | `discard` resets the whole session; no shelves, undo, or gc |
| Diff | Working and staged diffs, scoped paths | Working diff only (plus blob deps) |
| Move/rename | `mv` for files/symlinks/directories | Not provided (use filesystem operations / explicit rm+write) |
| Sync | `pull` (skips non-refreshable managed repos, merges local changes and branch deltas), `push` | Same underlying `pull`/`push` actions, without branch-delta reconciliation |
| Remote/clone | `remote -v` synthesized monofs/backend remotes; `clone` ingests missing repos via router, reloads workspace, creates shortcut outside mount or reports mount path inside | No `remote`/`clone` |
| Monofs extras | Available under `keg monofs ...`: `search`, `setup`, `blobs-info`, `push-deps`/`push-blobs`, low-level `list`/`stat`/`read`/`write`/`mkdir` | Same commands directly as top-level commands |
| Help | `keg help` / `keg help <command>` / `keg <command> --help` | Basic usage text |

Practical notes:
- You can alternate between `keg` and `monofs-session` on the same mount: both
  use the same overlay database and local commits. However `monofs-session`
  does not understand keg-only metadata (lightweight branch records, shelves,
  operation log, content-addressed blobs), so prefer `keg` for branch/shelf/
  undo operations.
- `monofs-session` remains built as a legacy/compatibility CLI and for the
  MonoFS-specific extras listed above.
- Managed system namespaces (`doctor`, `guardian`, `guardian-system`, `atlas`)
  are hidden from the virtual monorepo workspace view; they are not user source
  repositories. Dependency data under `dependency/` stays visible and writable
  for builds. When access-policy enforcement is enabled, `atlas` and
  `guardian-system` reads are admin-only at the router and storage-node layers,
  including via the `.monofs/system` view.

## Automated end-to-end test

Run the keg workflow e2e test (compiles the real `keg` binary and drives it
against a real in-process session socket handler/overlay, no FUSE/root needed):

```bash
make test-keg-e2e
# or
go test -v -count=1 ./test -run TestKegE2EWorkflow
```

It covers scoped status/diff/partial staging/commit/log/show, remote -v,
lightweight branch create/switch, shelve/unshelve, undo, restore, move, clone
shortcut and operation log.

## Limitations (v1)

- Not a bit-for-bit git replacement: no plumbing commands, hooks, submodules,
  refspecs, or IDE/libgit2 `.git` compatibility.
- Push/pull are MonoFS workspace sync jobs to the backend source; push accepts
  optional `origin`/`--set-upstream`-style args and the current branch only.
- `clone` creates a symlink shortcut to the mounted workspace repository; it
  does not copy a working tree.
- `remote` is synthesized read-only (`-v`).
