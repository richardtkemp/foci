#!/bin/bash
# macos-bitwarden.sh — install the Bitwarden helper on macOS (#3585,
# docs/BITWARDEN.md "On macOS"). The rest of foci needs no root on a Mac; this
# part does, once and for each update of the helper: agents run as your user, so
# the vault is held by another one, and what it runs is for root alone to change.
#
# Usage:
#   make foci-bitwarden                               as you: build the helper
#   sudo scripts/macos-bitwarden.sh install USER      install or update it for USER,
#                                                     the user foci runs as
#   sudo scripts/macos-bitwarden.sh uninstall         remove it, WITH the master
#                                                     password and the vault copy
#   scripts/macos-bitwarden.sh check                  say so if the installed helper
#                                                     is older than this checkout
#   scripts/macos-bitwarden.sh stage DIR              put the program into DIR, which
#                                                     must not exist, and change
#                                                     nothing else (no root)
#   scripts/macos-bitwarden.sh -h|--help
#
# What install makes:
#   the user _foci_bitwarden          hidden, with no password and no shell
#   /Library/foci-bitwarden           root's: the helper, node and bw. run/ is the
#                                     helper's, for its socket
#   /private/var/db/foci-bitwarden    the helper's alone (0700): the vault
#   /Library/LaunchDaemons/com.github.richardtkemp.foci-bitwarden.plist
#   /private/var/log/foci-bitwarden.log
#
# node and bw come from nodejs.org and npm, checked against the hashes here and in
# deploy/foci-bitwarden-macos/package-lock.json. Homebrew's are not used: they, and
# the libraries they load, belong to a user that agents may act as.
set -euo pipefail
# Not the caller's: root must run no program that another user can change.
export PATH=/usr/bin:/bin:/usr/sbin:/sbin
umask 022

LABEL=com.github.richardtkemp.foci-bitwarden
BW_USER=_foci_bitwarden
APP=/Library/foci-bitwarden # also in internal/bitwarden/protocol.go
STATE=/private/var/db/foci-bitwarden
LOG=/private/var/log/foci-bitwarden.log
PLIST=/Library/LaunchDaemons/$LABEL.plist
REPO=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)

# https://nodejs.org/dist/v22.24.0/SHASUMS256.txt
NODE_VERSION=22.24.0
NODE_SHA256_arm64=3c50870c74752340f1413be9b5005f1b1d71dbbe8e1a890a9425568614a75b5b
NODE_SHA256_x64=c31d8e8e0312aa534472f9bbc08745cc00df11ec32038a29a52c34a486478741

die() { echo "macos-bitwarden: $*" >&2; exit 1; }
say() { echo ">>> $*" >&2; }
need_root() { [ "$(id -u)" -eq 0 ] || die "this needs root: sudo $0 $*"; }

# fingerprint names the sources of the helper and of its install. The files of
# internal/bitwarden left out are the gateway's side.
fingerprint() (
	cd "$REPO"
	find cmd/foci-bitwarden internal/bitwarden internal/signed deploy/foci-bitwarden-macos \
		deploy/foci-bitwarden.launchd.plist.tmpl scripts/macos-bitwarden.sh -type f \
		! -name '*_test.go' ! -path '*/signedtest/*' \
		! -path internal/bitwarden/client.go ! -path internal/bitwarden/setup.go |
		LC_ALL=C sort | while IFS= read -r f; do shasum -a 256 "$f"; done | shasum -a 256 | cut -d' ' -f1
)

check() {
	[ -d "$APP" ] || return 0
	[ "$(cat "$APP/VERSION" 2>/dev/null)" = "$(fingerprint)" ] && return 0
	say "the Bitwarden helper is older than this checkout. Update it, as an administrator:"
	echo "      cd $REPO && make foci-bitwarden && sudo scripts/macos-bitwarden.sh install $(id -un)" >&2
}

# stage puts the whole program into the new directory $1.
stage() {
	local dir=$1 arch sum tmp name
	case "$(uname -m)" in
	arm64) arch=arm64 sum=$NODE_SHA256_arm64 ;;
	x86_64) arch=x64 sum=$NODE_SHA256_x64 ;;
	*) die "no node for $(uname -m)" ;;
	esac
	[ -x "$REPO/bin/foci-bitwarden" ] || die "bin/foci-bitwarden is missing: run 'make foci-bitwarden' first, as your own user"
	mkdir "$dir"
	dir=$(cd "$dir" && pwd)
	tmp=$dir/tmp
	mkdir "$tmp" "$dir/bin" "$dir/bw"
	cp "$REPO/bin/foci-bitwarden" "$dir/bin/"
	cp "$REPO"/deploy/foci-bitwarden-macos/package*.json "$dir/bw/"
	fingerprint >"$dir/VERSION"

	name=node-v$NODE_VERSION-darwin-$arch
	say "fetching $name"
	curl -q -fsSL --proto '=https' -o "$tmp/node.tar.gz" "https://nodejs.org/dist/v$NODE_VERSION/$name.tar.gz"
	echo "$sum  $tmp/node.tar.gz" | shasum -a 256 -c - >/dev/null || die "$name.tar.gz has a wrong hash"
	tar -xzf "$tmp/node.tar.gz" -C "$tmp" --no-same-owner
	cp "$tmp/$name/bin/node" "$dir/bin/"

	say "fetching bw"
	(
		cd "$dir/bw"
		env -i HOME="$tmp" PATH="$dir/bin:/usr/bin:/bin" "$dir/bin/node" "$tmp/$name/lib/node_modules/npm/bin/npm-cli.js" \
			ci --ignore-scripts --no-audit --no-fund --cache "$tmp/cache" >&2
	)
	say "bw $(env -i HOME="$tmp" BITWARDENCLI_APPDATA_DIR="$tmp" PATH="$dir/bin:/usr/bin:/bin" \
		"$dir/bw/node_modules/@bitwarden/cli/build/bw.js" --version) runs"
	rm -rf "$tmp"
}

# only_root fails unless root alone can change what is in $1.
only_root() {
	local owner mode
	read -r owner mode <<<"$(stat -f '%u %Lp' "$1")"
	if [ "$owner" != 0 ] || [ $((8#$mode & 8#022)) -ne 0 ]; then
		die "$1 can be changed by others than root ($owner, $mode)"
	fi
}

# record_id prints the number $2 of the directory record $1, or nothing.
record_id() { dscl . -read "$1" "$2" 2>/dev/null | awk '{print $2}'; }

# free_id prints a number that no user and no group has, of those for services.
free_id() {
	local used i
	used=$(dscl . -list /Users UniqueID | awk '{print $2}'; dscl . -list /Groups PrimaryGroupID | awk '{print $2}')
	for ((i = 390; i > 309; i--)); do
		grep -qx "$i" <<<"$used" || { echo "$i"; return; }
	done
	die "no free user id from 310 to 390"
}

# make_user makes the helper's user and group, or completes them.
make_user() {
	local n
	n=$(record_id "/Users/$BW_USER" UniqueID || true)
	[ -n "$n" ] || n=$(record_id "/Groups/$BW_USER" PrimaryGroupID || true)
	[ -n "$n" ] || n=$(free_id)
	say "the user $BW_USER has the id $n"
	dscl . -create "/Groups/$BW_USER"
	dscl . -create "/Groups/$BW_USER" PrimaryGroupID "$n"
	dscl . -create "/Groups/$BW_USER" Password '*'
	dscl . -create "/Users/$BW_USER"
	dscl . -create "/Users/$BW_USER" IsHidden 1
	dscl . -create "/Users/$BW_USER" RealName "foci Bitwarden helper"
	dscl . -create "/Users/$BW_USER" UserShell /usr/bin/false
	dscl . -create "/Users/$BW_USER" NFSHomeDirectory /var/empty
	dscl . -create "/Users/$BW_USER" PrimaryGroupID "$n"
	dscl . -create "/Users/$BW_USER" Password '*'
	dscl . -create "/Users/$BW_USER" UniqueID "$n"
}

running() { launchctl print "system/$LABEL" >/dev/null 2>&1; }

# stop ends the helper. It lets the request in progress finish.
stop() {
	running || return 0
	say "stopping the helper"
	launchctl bootout "system/$LABEL" || true
	for _ in $(seq 1 70); do
		running || return 0
		sleep 1
	done
	die "the helper did not stop"
}

render() { # CLIENT_UID
	sed -e "s|@LABEL@|$LABEL|g" -e "s|@BITWARDEN_USER@|$BW_USER|g" -e "s|@APP@|$APP|g" \
		-e "s|@STATE@|$STATE|g" -e "s|@LOG@|$LOG|g" -e "s|@CLIENT_UID@|$1|g" \
		"$REPO/deploy/foci-bitwarden.launchd.plist.tmpl"
}

install_helper() { # USER
	local uid
	uid=$(id -u "$1") || die "there is no user $1"
	[ "$uid" -ge 500 ] || die "$1 is not the user foci runs as: give your own"
	for d in "$(dirname "$APP")" "$(dirname "$STATE")" "$(dirname "$LOG")" "$(dirname "$PLIST")"; do only_root "$d"; done

	# All that can fail for a reason outside this host comes before the stop.
	rm -rf "$APP.new"
	stage "$APP.new"
	mkdir "$APP.new/run"
	make_user
	chown -R root:wheel "$APP.new"
	chmod -R go-w,a+rX "$APP.new"
	chown "$BW_USER:$BW_USER" "$APP.new/run"

	stop
	rm -rf "$APP"
	mv "$APP.new" "$APP"
	mkdir -p "$STATE"
	chown "$BW_USER:$BW_USER" "$STATE"
	chmod 700 "$STATE"
	touch "$LOG"
	chown "$BW_USER:$BW_USER" "$LOG"
	chmod 644 "$LOG"
	render "$uid" >"$PLIST"
	chown root:wheel "$PLIST"
	chmod 644 "$PLIST"
	plutil -lint -s "$PLIST"

	say "starting the helper"
	launchctl bootstrap system "$PLIST"
	for _ in $(seq 1 20); do
		if [ -S "$APP/run/helper.sock" ]; then
			say "🏆 the helper runs, for $1. Now, at once: /bitwarden setup in the foci app (until then the first who asks can set it up)"
			return 0
		fi
		sleep 1
	done
	die "the helper did not start: see $LOG and 'launchctl print system/$LABEL'"
}

uninstall() {
	stop
	rm -rf "$PLIST" "$APP" "$APP.new" "$STATE" "$LOG"
	# macOS can refuse this to a program without Full Disk Access.
	if ! { dscl . -delete "/Users/$BW_USER" && dscl . -delete "/Groups/$BW_USER"; }; then
		say "the user $BW_USER is still there: remove it in a Terminal that has Full Disk Access (sudo dscl . -delete /Users/$BW_USER)"
	fi
	say "removed. Your Bitwarden server still lists foci as a device: remove it there."
}

# Sourced: scripts/tests/macos-bitwarden-test.sh.
[ "${BASH_SOURCE[0]}" = "$0" ] || return 0

case "${1:-}" in
-h | --help)
	sed -n '2,/^set -euo/p' "$0" | sed '$d; s/^# \{0,1\}//'
	exit 0
	;;
esac
[ "$(uname -s)" = Darwin ] || die "this is for macOS; on Linux 'sudo make install' installs the helper"
case "${1:-} $#" in
"install 2") need_root "$@"; install_helper "$2" ;;
"uninstall 1") need_root "$@"; uninstall ;;
"check 1") check ;;
"stage 2") stage "$2" ;;
*) die "see $0 --help" ;;
esac
