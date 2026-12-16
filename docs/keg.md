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
| `keg commit [-m msg] [--amend] [--no-stage]` | Create local virtual commit. Default auto-stages all pending source changes in the working scope. `--amend` updates the latest unpushed local commit. |
| `keg log [--upstream] [--oneline] [-n N]` | Local commit history; `--upstream` shows remote history. |
| `keg show <id>` | Details and file operations of a local commit. |
| `keg branch` | List branches; `create <name>` forks current state without switching; `delete [-f] <name>`. |
| `keg switch <name>` / `keg switch -c <name>` / `keg checkout` | Switch lightweight branch or create+switch. Uncommitted changes are carried when safe; overlapping changes are refused with a `keg shelve` suggestion. |
| `keg shelve [name]` / `keg unshelve [name]` | Save the working delta aside / restore it. |
| `keg undo` / `keg op log` | Undo the latest local operation / inspect operation history. |
| `keg pull` | Refresh workspace repositories from upstream; merges local changes and records conflicts. |
| `keg push [--push-mode squash|preserve]` | Publish pending local commits on the current branch upstream. |
| `keg refs` | Tracked branch/commit/backend source for mounted repositories. |
| `keg remote -v` | Synthesized remotes: `origin monofs://<mount>/<display-path>` and `backend <source-url>` (when present). |
| `keg clone <url> [dir]` | Ensure repository is available (ingesting through the router if needed and reloading the workspace), then create a symlink directory to the workspace repo. |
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
