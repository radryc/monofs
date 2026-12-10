#!/usr/bin/env bash
set -euo pipefail

usage() {
	cat <<'EOF'
Usage:
  scripts/umount-monofs-kmod.sh --mount=PATH [--lower=PATH]

Unmounts an overlayfs created by mount-monofs-kmod.sh (overlay first, then the
monofs lower), or a plain read-only monofs mount. Idempotent when the mount
point is already unmounted.
EOF
}

mount_point=""
lower=""

for arg in "$@"; do
	case "$arg" in
	--mount=*)
		mount_point="${arg#*=}"
		;;
	--lower=*)
		lower="${arg#*=}"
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
if [[ "$(id -u)" -ne 0 ]]; then
	echo "Error: unmounting requires root (CAP_SYS_ADMIN)." >&2
	exit 1
fi

if ! mountpoint -q "$mount_point" 2>/dev/null; then
	echo "Not mounted: $mount_point"
	exit 0
fi

fstype="$(findmnt -n -o FSTYPE --target "$mount_point" 2>/dev/null || true)"
options="$(findmnt -n -o OPTIONS --target "$mount_point" 2>/dev/null || true)"

if [[ "$fstype" == "overlay" ]]; then
	# lowerdir=a:b:c; monofs is one of them. Unmount the overlay first so the
	# lower is no longer busy.
	lower_opts="$(printf '%s\n' "$options" | tr ',' '\n' | sed -n 's/^lowerdir=//p' | head -n1)"
	umount "$mount_point"
	echo "Unmounted overlay $mount_point"

	if [[ -z "$lower" && -n "$lower_opts" ]]; then
		# shellcheck disable=SC2206 # paths cannot contain ':' in lowerdir
		candidates=(${lower_opts//:/ })
		for candidate in "${candidates[@]}"; do
			if [[ "$(findmnt -n -o FSTYPE --target "$candidate" 2>/dev/null || true)" == "monofs" ]]; then
				lower="$candidate"
				break
			fi
		done
	fi
	if [[ -z "$lower" ]]; then
		echo "Warning: overlay unmounted, but no monofs lower layer was found." >&2
		echo "If it is still mounted, pass --lower=PATH." >&2
	fi
fi

if [[ -n "$lower" ]]; then
	if [[ "$(findmnt -n -o FSTYPE --target "$lower" 2>/dev/null || true)" == "monofs" ]]; then
		umount "$lower"
		echo "Unmounted monofs lower $lower"
	fi
	if [[ "$lower" == *.monofs-lower ]]; then
		rmdir "$lower" 2>/dev/null || true
	fi
elif [[ "$fstype" != "overlay" ]]; then
	umount "$mount_point"
	echo "Unmounted $mount_point"
fi
