#!/usr/bin/env bash
set -euo pipefail

usage() {
	cat <<'EOF'
Usage:
  scripts/mount-monofs-kmod.sh --mount=PATH --gateway=HOST:PORT [options]

Mounts the MonoFS read-only kernel module. With --upper, it additionally mounts
an overlayfs on top of it so a normal writable workspace can be used without
FUSE. Commit the overlay contents with monofs-session or monofs-client
--headless, exactly like the FUSE overlay.

Options:
  --mount=PATH             Target mount point (required)
  --gateway=HOST:PORT      Router native gateway address (required)
  --auth-token=TOKEN       Native gateway token (defaults to MONOFS_TOKEN)
  --upper=DIR              Enable overlayfs; DIR stores local changes (required
                           to be writable and empty on first mount)
  --work=DIR               Overlayfs workdir (default: <upper>.work)
  --lower=PATH             Directory used for the read-only lower mount
                           (default: <mount>.monofs-lower)
  --entry-ttl-ms=N         Dentry/negative-entry TTL (default: gateway value)
  --attr-ttl-ms=N          Attribute TTL (default: gateway value)
  --dir-ttl-ms=N           Directory cache TTL (default: gateway value)
  --timeout-ms=N           Per-request socket timeout, 1000..300000 (default 15000)
  --debug                  Enable kmod debug logging (dmesg)
  -h, --help               Show this help text

Examples:
  # Read-only mount
  scripts/mount-monofs-kmod.sh --mount=/mnt/mono --gateway=127.0.0.1:9091

  # Writable workspace over the read-only namespace
  scripts/mount-monofs-kmod.sh --mount=/mnt/mono --gateway=127.0.0.1:9091 \
      --upper=$HOME/.monofs/overlay-upper
EOF
}

mount_point=""
gateway=""
auth_token="${MONOFS_TOKEN:-}"
upper=""
work=""
lower=""
entry_ttl_ms=""
attr_ttl_ms=""
dir_ttl_ms=""
timeout_ms=""
debug=0

for arg in "$@"; do
	case "$arg" in
	--mount=*)
		mount_point="${arg#*=}"
		;;
	--gateway=*)
		gateway="${arg#*=}"
		;;
	--auth-token=*)
		auth_token="${arg#*=}"
		;;
	--upper=*)
		upper="${arg#*=}"
		;;
	--work=*)
		work="${arg#*=}"
		;;
	--lower=*)
		lower="${arg#*=}"
		;;
	--entry-ttl-ms=*)
		entry_ttl_ms="${arg#*=}"
		;;
	--attr-ttl-ms=*)
		attr_ttl_ms="${arg#*=}"
		;;
	--dir-ttl-ms=*)
		dir_ttl_ms="${arg#*=}"
		;;
	--timeout-ms=*)
		timeout_ms="${arg#*=}"
		;;
	--debug)
		debug=1
		;;
	-h|--help)
		usage
		exit 0
		;;
	*)
		echo "Unknown argument: $arg" >&2
		usage >&2
		exit 1
		;;
	esac
done

if [[ -z "$mount_point" ]]; then
	echo "Error: --mount is required." >&2
	usage >&2
	exit 1
fi
# Normalise trailing slashes: the overlay lower path is derived from it.
if [[ "$mount_point" != "/" ]]; then
	mount_point="${mount_point%/}"
fi
if [[ -z "$gateway" ]]; then
	echo "Error: --gateway is required." >&2
	usage >&2
	exit 1
fi
if [[ "$(id -u)" -ne 0 ]]; then
	echo "Error: mounting requires root (CAP_SYS_ADMIN)." >&2
	exit 1
fi
if ! grep -qw monofs /proc/filesystems; then
	echo "Error: the monofs kernel module is not loaded. Run 'modprobe monofs' first." >&2
	exit 1
fi
if [[ -z "$lower" ]]; then
	if [[ -n "$upper" ]]; then
		lower="${mount_point}.monofs-lower"
	else
		lower="$mount_point"
	fi
fi
if [[ -n "$upper" && -z "$work" ]]; then
	work="${upper}.work"
fi
if [[ -n "$upper" && "$lower" == "$mount_point" ]]; then
	echo "Error: an overlay mount needs a separate --lower path." >&2
	exit 1
fi
for p in "$mount_point" "$lower" "$upper" "$work"; do
	if [[ -n "$p" && "$p" != /* ]]; then
		echo "Error: path '$p' must be absolute." >&2
		exit 1
	fi
done

mkdir -p "$mount_point" "$lower"

mount_opts=("gateway=$gateway")
if [[ -n "$auth_token" ]]; then
	mount_opts+=("auth_token=$auth_token")
fi
if [[ -n "$upper" ]]; then
	mount_opts+=("overlay=$upper")
fi
if [[ -n "$entry_ttl_ms" ]]; then
	mount_opts+=("entry_ttl_ms=$entry_ttl_ms")
fi
if [[ -n "$attr_ttl_ms" ]]; then
	mount_opts+=("attr_ttl_ms=$attr_ttl_ms")
fi
if [[ -n "$dir_ttl_ms" ]]; then
	mount_opts+=("dir_ttl_ms=$dir_ttl_ms")
fi
if [[ -n "$timeout_ms" ]]; then
	mount_opts+=("timeout_ms=$timeout_ms")
fi
if [[ "$debug" -eq 1 ]]; then
	mount_opts+=("debug")
fi

opt_string="$(IFS=,; echo "${mount_opts[*]}")"

lower_mounted=0
trap 'if [[ "$lower_mounted" -eq 1 ]]; then umount "$lower" >/dev/null 2>&1 || true; fi' EXIT

echo "Mounting monofs (read-only) at $lower"
mount -t monofs -o "$opt_string" monofs "$lower"
lower_mounted=1

if [[ -z "$upper" ]]; then
	if [[ "$lower" != "$mount_point" ]]; then
		# The requested mount point is the public path. Mounting the same
		# filesystem twice is unnecessary; bind the lower view instead.
		mount --bind "$lower" "$mount_point"
	fi
	trap - EXIT
	echo "Mounted read-only MonoFS at $mount_point"
	echo "Note: writes return EROFS. Re-run with --upper=DIR for a writable workspace."
	exit 0
fi

mkdir -p "$upper" "$work"
if mount -t overlay overlay \
	-o "lowerdir=$lower,upperdir=$upper,workdir=$work" "$mount_point"; then
	lower_mounted=0
	trap - EXIT
	echo "Mounted writable overlay at $mount_point"
	echo "  lower: $lower (monofs, read-only)"
	echo "  upper: $upper"
	echo "  work:  $work"
	for d in /sys/fs/monofs/*; do
		[[ -d "$d" ]] || continue
		if [[ "$(cat "$d/overlay" 2>/dev/null)" == "$upper" ]]; then
			echo "  session: $d"
			break
		fi
	done
	echo "The upper is untracked local scratch: MonoFS does not see those changes."
	echo "Use the FUSE or --headless client when changes must be committed/pushed."
else
	echo "Error: overlay mount failed; unmounting lower." >&2
	exit 1
fi
