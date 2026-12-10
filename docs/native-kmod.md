# Native kernel module (read-only path)

`monofs-kmod/` is an out-of-tree Linux filesystem that serves the MonoFS
namespace directly from the kernel. It speaks the framed native protocol to the
router's optional TCP gateway, so reads bypass FUSE and land in the normal page
cache.

The kmod is **read-only by design**. It is the fast lower layer for a normal
workspace; writes go to an overlayfs upper directory. The upper is ordinary
local scratch and is **not** tracked by MonoFS. Use the FUSE or headless client
when changes must be staged and pushed through a session.

## What it replaces

| Concern | FUSE client | Native kmod |
|---|---|---|
| Namespace reads | `internal/fuse` node lookup/readdir | kernel dentry/inode cache + native gateway |
| File reads | userspace read + copy into FUSE | page cache, one request per page/fault |
| Local writes | client-side overlay DB + local files | untracked overlayfs upper directory |
| Commit/push | `monofs-session`, headless client | not provided by the kmod; use FUSE/headless |
| Mount privileges | `/dev/fuse` + `SYS_ADMIN` | `CAP_SYS_ADMIN`, no `/dev/fuse` |
| Synthetic projection | virtual monorepo, doctor files, filters | not implemented in the kmod |

Use the kmod when the workload is read-dominated (builds, grep, IDE indexing,
artifact consumers) and you can keep local changes in an overlayfs upper. Use
the FUSE client when you need its synthetic/virtual namespace, tracked overlay
writes, or the full session socket behavior at the mount point.

## Build and load

The module needs matching kernel headers:

```bash
# Debian/Ubuntu
sudo apt install linux-headers-"$(uname -r)"

# Build against the running kernel
make build-kmod

# Or point at a specific tree
make -C monofs-kmod KDIR=/usr/src/linux-headers-6.8.0-31-generic

sudo insmod monofs-kmod/monofs.ko
# or: sudo modprobe monofs
grep monofs /proc/filesystems
```

The module is GPL-2.0-only. It does not set `FS_USERNS_MOUNT`: mounting requires
real `CAP_SYS_ADMIN` because the kernel connects to the cluster with the
mounter's token.

## Start the gateway

The native listener is opt-in and refuses to start without a token:

```bash
export MONOFS_TOKEN=...            # shared cluster token
monofs-router --native-addr=127.0.0.1:9091 \
              --native-auth-token="$MONOFS_TOKEN"
```

`--native-addr` is plain TCP. Put it behind a local terminator or a trusted
network; the kmod does not implement TLS.

## Mount

Read-only:

```bash
sudo scripts/mount-monofs-kmod.sh \
  --mount=/mnt/mono \
  --gateway=127.0.0.1:9091 \
  --auth-token="$MONOFS_TOKEN"
```

Writable local workspace using overlayfs:

```bash
sudo scripts/mount-monofs-kmod.sh \
  --mount=/mnt/mono \
  --gateway=127.0.0.1:9091 \
  --auth-token="$MONOFS_TOKEN" \
  --upper=/var/lib/monofs/overlay-upper
```

This mounts:

- `monofs` read-only at `<mount>.monofs-lower` (or `--lower=PATH`)
- `overlay` at `--mount`, with `lowerdir` = the kmod mount and `upperdir` /
  `workdir` under `--upper`

Writes land in the upper and are visible to tools running against the mount,
but MonoFS does not track them. To publish changes, either use the FUSE client
for the edit, or replay the changed files into a running
`monofs-client --headless` session (`monofs-session write --file ...`,
`monofs-session rm ...`, then `add`/`commit`/`push`). Deletions in overlayfs are
whiteouts and are not visible to the headless replay unless you translate them
to `monofs-session rm`.

Unmount both layers with:

```bash
sudo scripts/umount-monofs-kmod.sh --mount=/mnt/mono
```

The equivalent Make targets are `make mount-kmod MOUNT_POINT=... GATEWAY=...`
and `make umount-kmod MOUNT_POINT=...`; set `UPPER=DIR` for the writable form.

### Mount options

| Option | Default | Meaning |
|---|---|---|
| `gateway=HOST:PORT` | required | Native gateway address. IPv4 literals, bracketed IPv6 literals, and `localhost` are accepted; no DNS resolution. |
| `auth_token=TOKEN` | `$MONOFS_TOKEN` in the helper | Shared gateway token. |
| `overlay=PATH` | unset | Absolute path of the overlayfs upper directory. Published through `/sys/fs/monofs/<id>/overlay`; the kmod does not use it. |
| `entry_ttl_ms=N` | gateway value (1s) | Dentry and negative-dentry validity. |
| `attr_ttl_ms=N` | gateway value (1s) | Attribute refresh interval for `stat(2)`. |
| `dir_ttl_ms=N` | gateway value (1s) | Server-side directory listing cache. |
| `timeout_ms=N` | `15000` | Per-request socket timeout, 1000..300000ms. |
| `debug` | off | One-line mount summary and rate-limited request errors in `dmesg`. |

`ro` is forced. `rw` mount requests are still served read-only; writes return
`EROFS`.

## Semantics

- **Identity.** Object IDs are the first 16 bytes of
  `SHA-256("monofs-native-path:" + path)`. Inode numbers are FNV-1a hashes of
  the path, so they are stable across gateway nodes and avoid backend-local
  inode collisions.
- **Caching.** Lookup/attr/readdir TTLs come from the mount handshake. The
  transport caches the namespace generation PING for `entry_ttl_ms`, so walking
  a tree does not issue one PING per dentry.
- **Negative dentries.** A failed lookup is cached as a negative dentry with the
  entry TTL. Missing files do not hammer the gateway.
- **Readdir.** Pages are fetched until the server reports EOF. The kmod does not
  cap a directory at the first page (the old scaffold stopped at 256 entries).
- **Page cache.** File data is fetched a folio at a time into the page cache.
  Reads past EOF are zero-filled. `mmap` and `splice_read` use the same path.
- **Generation changes.** When the router's namespace generation changes, stale
  dentries are revalidated and the inode's read handle is dropped. Pages already
  in an open file remain valid until the next open/generation check.
- **Reconnect.** A dropped TCP connection is re-established transparently:
  HELLO + MOUNT are replayed, the session ID is refreshed, and a local
  `native_epoch` invalidates cached dentries. Requests that need a path after a
  restart carry the path in addition to the object ID. The gateway accepts the
  path only if its deterministic object ID matches.
- **Read-only inode types.** Directories and regular files are supported.
  Symlinks, device nodes, xattrs, POSIX ACLs, and hard links are not part of the
  native namespace contract.

## Protocol summary

All integers are little-endian. A frame is a 52-byte header plus a body:

| Field | Size | Notes |
|---|---|---|
| magic | 4 | `0x53464e4d` (`"MNFS"` little-endian) |
| version | 2 | `1` |
| opcode | 2 | see below |
| flags | 4 | reserved |
| header_len | 4 | `52` |
| body_len | 4 | capped at 1 MiB |
| request_id | 8 | echoed by the server; the kmod rejects mismatches |
| session_id | 8 | assigned by `MOUNT`; validated on every other opcode |
| status | 4 | 0 = OK |
| reserved | 4 | |
| generation | 8 | namespace generation |

Opcodes: `HELLO 0x01`, `MOUNT 0x02`, `UNMOUNT 0x03`, `LOOKUP 0x10`,
`GETATTR 0x11`, `READDIR 0x12`, `STATFS 0x14`, `OPEN_READ 0x20`, `READ 0x21`,
`CLOSE 0x22`, `WATCH 0x30`, `PING 0x31`.

Request bodies are append-only. `LOOKUP`, `GETATTR`, `READDIR`, `OPEN_READ`, and
`READ` end with an optional path string; older clients that omit it still work.
The gateway uses the object ID when it is bound in the session and the path
otherwise.

Server-side hard limits: 1 MiB frame bodies, 256 KiB per read, 4096 entries per
readdir page, and a body-size bound on readdir pages. `LOOKUP` rejects `.`,
`..`, embedded NUL, and `/` in names.

## Observability

```bash
cat /mnt/mono/.monofs/status
dmesg | grep monofs
```

`status` reports the negotiated TTLs, session ID, reconnect count, I/O error
count, local epoch, and the advertised frame/read limits. It never prints the
token.

### Sysfs session interface

Every mount creates `/sys/fs/monofs/monofs<id>/` with three attributes:

| Attribute | Mode | Meaning |
|---|---|---|
| `overlay` | `0644` | Absolute path of the overlayfs upper directory. Set by the mount helper via `overlay=PATH`, or written directly by root. |
| `reset` | `0200` | Write anything (for example `1`) to start a new statistics window. |
| `stats` | `0444` | Mount identity and request telemetry in `key=value` form. |

```bash
# Point a mount at its overlay upper (root only)
echo /var/lib/monofs/overlay-upper > /sys/fs/monofs/monofs0/overlay

# Start a fresh stats window
echo 1 > /sys/fs/monofs/monofs0/reset

# Read telemetry; monofs-session uses "overlay" to find the upper
grep -E '^(overlay|session_generation|request_count|bytes_read)=' \
    /sys/fs/monofs/monofs0/stats
```

`stats` reports `filesystem`, `gateway`, `overlay`, `mounted_unix`,
`session_generation`, `session_started_unix`, `session_uptime_seconds`,
`native_connected`, `native_session_id`, `cluster_version`,
`namespace_generation`, `native_epoch`, `reconnect_count`, `io_error_count`,
and per-opcode counters (`request_count`, `ping_count`, `lookup_count`,
`getattr_count`, `readdir_count`, `statfs_count`, `open_count`, `read_count`,
`close_count`, `bytes_read`).

The kmod still does **not** track overlay writes. `stats` gives
`monofs-session` the upper path and mount identity; the session tool must walk
the upper directory itself to discover changes and build commits.

## Security notes

- Mounting needs `CAP_SYS_ADMIN`; unprivileged user namespaces cannot trigger
  the connection.
- The gateway token is a shared read credential. There is no per-principal
  authorization on the native path; anyone with the token can read the
  namespace.
- The socket is plaintext. Deploy the listener on loopback or behind a trusted
  terminator.
- Tokens appear in `mount(8)` arguments when the helper is used; keep them out
  of shell history and process listings where that matters.
- The kernel client validates reply magic, version, header length, opcode,
  request ID, session ID, and body length before decoding. A desynchronized
  connection is torn down and re-established.

## Limitations

- No writes, creates, unlinks, renames, truncates, or setattr in the kmod;
  overlayfs provides those.
- No synthetic virtual monorepo projection, doctor query files, or display-path
  include/exclude filters. Those remain FUSE/headless features.
- No TLS/mTLS and no DNS. Use an IP literal or `localhost`.
- No NFS export support, quotas, or inotify from the gateway. Sysfs telemetry
  exists under `/sys/fs/monofs/`, but there is no `/proc` statistics file.
- `statfs` falls back to a generic view if the gateway is unreachable.
- A mount uses one framed TCP connection and serializes requests on it. This is
  fine for a co-located/loopback gateway and page-cache hits, but small random
  reads across a high-RTT link do not get FUSE-style request concurrency.
- overlayfs may cache lower dentries past the kmod TTL; after a large namespace
  refresh, remount the overlay (or drop caches) to pick up changes reliably.
