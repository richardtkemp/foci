# shellcheck shell=bash
# macos-root.sh: what the root installs on macOS share. Sourced by
# macos-bitwarden.sh and macos-gateway.sh, never run.
set -euo pipefail
# Not the caller's: root must run no program that another user can change.
export PATH=/usr/bin:/bin:/usr/sbin:/sbin
umask 022

die() { echo "$(basename "$0" .sh): $*" >&2; exit 1; }
say() { echo ">>> $*" >&2; }
need_root() { [ "$(id -u)" -eq 0 ] || die "this needs root: sudo $0 $*"; }

# only_root fails unless root alone can change what is in $1.
only_root() {
	local owner mode
	read -r owner mode <<<"$(stat -f '%u %Lp' "$1")"
	if [ "$owner" != 0 ] || [ $((8#$mode & 8#022)) -ne 0 ]; then
		die "$1 can be changed by others than root ($owner, $mode)"
	fi
}
