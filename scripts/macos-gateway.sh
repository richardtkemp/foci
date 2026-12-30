#!/bin/bash
# macos-gateway.sh — install foci-gw as root on macOS (#3597, docs/BITWARDEN.md
# "The protected gateway"). Agents run as your user and can change what is
# yours, so where foci uses your saved logins, its program and the settings that
# decide where a password can go are for root alone to change.
#
# Usage:
#   sudo scripts/macos-gateway.sh install [KEY=VALUE...]   install or update
#                                   bin/foci-gw of this checkout, and set KEYs.
#                                   'make install' runs it for each later update
#   sudo /Library/foci/bin/macos-gateway.sh set KEY=VALUE...   change settings;
#                                   then restart foci
#   sudo scripts/macos-gateway.sh uninstall                back to a foci-gw of
#                                   your own at the next 'make install'
#   scripts/macos-gateway.sh check  succeeds if there is nothing to install:
#                                   the installed one is bin/foci-gw, or there is
#                                   no root install here (no root)
#   scripts/macos-gateway.sh -h|--help
#
# KEYs, as in foci.toml, whose own values are then not used:
#   browser.executable_path   the browser foci starts, as a full path
#   browser.logins            true or false: agents may use saved logins
#   bitwarden.server_url      your Bitwarden server, https://...
#
# What install makes, all root's:
#   /Library/foci/bin              foci-gw, signed with the hardened runtime (no
#                                  other program can put code into it), and these
#                                  scripts
#   /Library/foci/settings.toml    the KEYs
set -euo pipefail
# shellcheck source=scripts/macos-root.sh
. "$(dirname "${BASH_SOURCE[0]}")/macos-root.sh"

APP=/Library/foci # also in internal/config/rootsettings.go
SETTINGS=$APP/settings.toml
REPO=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
KEYS="browser.executable_path browser.logins bitwarden.server_url"

# fingerprint names what an install takes from the checkout.
fingerprint() (
	cd "$REPO"
	shasum -a 256 bin/foci-gw deploy/foci-gw.entitlements scripts/macos-gateway.sh scripts/macos-root.sh | shasum -a 256 | cut -d' ' -f1
)

check() { [ ! -d "$APP" ] || [ "$(cat "$APP/bin/VERSION" 2>/dev/null)" = "$(fingerprint)" ]; }

# value prints KEY's value of the settings file, as TOML, or nothing.
value() { # KEY
	[ ! -f "$SETTINGS" ] || awk -v section="[${1%%.*}]" -v key="${1#*.}" \
		'/^\[/ { in_it = $0 == section } in_it && index($0, key " = ") == 1 { print substr($0, length(key) + 4) }' "$SETTINGS"
}

# toml prints VALUE as KEY's TOML, or fails if it cannot be that.
toml() { # KEY VALUE
	case "$2" in *[\"\\]* | *[[:cntrl:]]*) die "$1 cannot have a quote, a backslash or a line break" ;; esac
	case "$1" in
	browser.logins) case "$2" in true | false) echo "$2" ;; *) die "$1 is true or false" ;; esac ;;
	browser.executable_path) case "$2" in /* | "") echo "\"$2\"" ;; *) die "$1 needs a full path" ;; esac ;;
	bitwarden.server_url) case "$2" in https://?* | "") echo "\"$2\"" ;; *) die "$1 must start with https://" ;; esac ;;
	*) die "$1 is not one of: $KEYS" ;;
	esac
}

# settings prints the settings file with the changes KEY=VALUE.... It checks all
# of them before it prints anything.
settings() {
	local path logins server gwgid arg v
	path=$(value browser.executable_path) logins=$(value browser.logins) server=$(value bitwarden.server_url)
	# gw_group_gid is not a user key: install sets it via FOCI_GW_GID, and it is
	# otherwise carried over from the existing file. 0 = no marker group, so the
	# register-then-drop path stays dormant.
	gwgid=${FOCI_GW_GID:-$(value bitwarden.gw_group_gid)}
	gwgid=${gwgid:-0}
	case "$gwgid" in *[!0-9]*) die "gw_group_gid must be a number, not $gwgid" ;; esac
	for arg in "$@"; do
		case "$arg" in *=*) ;; *) die "want KEY=VALUE, not $arg" ;; esac
		v=$(toml "${arg%%=*}" "${arg#*=}") || return 1
		case "${arg%%=*}" in
		browser.executable_path) path=$v ;;
		browser.logins) logins=$v ;;
		bitwarden.server_url) server=$v ;;
		esac
	done
	path=${path:-'""'} logins=${logins:-false} server=${server:-'""'}
	if [ "$logins" = true ] && [ "$path" = '""' ]; then
		die "browser.logins=true needs a browser.executable_path"
	fi
	cat <<-EOF
		# Written by macos-gateway.sh, which is how to change it: foci-gw takes
		# these from here and not from foci.toml.
		[browser]
		executable_path = $path
		logins = $logins

		[bitwarden]
		server_url = $server
		gw_group_gid = $gwgid
	EOF
}

# write_settings puts the changes in place in one step: a foci-gw that starts
# meanwhile reads the old file or the new one.
write_settings() {
	settings "$@" >"$SETTINGS.new" || { rm -f "$SETTINGS.new"; exit 1; }
	chown root:wheel "$SETTINGS.new"
	chmod 644 "$SETTINGS.new"
	mv -f "$SETTINGS.new" "$SETTINGS"
}

install_gateway() { # KEY=VALUE...
	local new=$APP/bin.new signed gid
	[ -x "$REPO/bin/foci-gw" ] || die "bin/foci-gw is missing: run 'make foci-gw' first, as your own user"
	only_root "$(dirname "$APP")"
	settings "$@" >/dev/null
	# The marker group's gid goes into the settings with the set-group-id bit, so
	# that foci-gw can tell a wrong install. foci-gw sheds whatever group it holds
	# at startup, with or without the setting (#3597).
	gid=$(make_gw_group)
	case "$gid" in '' | *[!0-9]*) die "could not make the marker group $GW_GROUP (got gid '$gid')" ;; esac
	# $APP itself is never taken away: while it is there, foci-gw takes the
	# protected settings from it alone.
	mkdir -p "$APP"
	rm -rf "$new"
	mkdir "$new"
	fingerprint >"$new/VERSION"
	cp "$REPO/bin/foci-gw" "$REPO/scripts/macos-gateway.sh" "$REPO/scripts/macos-root.sh" "$new/"
	codesign --force --sign - --options runtime --identifier com.github.richardtkemp.foci-gw \
		--entitlements "$REPO/deploy/foci-gw.entitlements" "$new/foci-gw"
	codesign --verify --strict "$new/foci-gw"
	signed=$(codesign --display --verbose "$new/foci-gw" 2>&1)
	grep -q 'flags=.*runtime' <<<"$signed" || die "foci-gw did not get the hardened runtime"
	chown -R root:wheel "$APP"
	chmod -R go-w,a+rX "$APP"
	FOCI_GW_GID="$gid" write_settings "$@" # record the gid next to applying setgid
	rm -rf "$APP/bin.old"
	[ ! -d "$APP/bin" ] || mv "$APP/bin" "$APP/bin.old"
	mv "$new" "$APP/bin"
	rm -rf "$APP/bin.old"
	# set-group-id to the marker group. Mode-only, so the hardened signature
	# stays valid; verify both.
	chgrp "$GW_GROUP" "$APP/bin/foci-gw"
	chmod 2755 "$APP/bin/foci-gw"
	codesign --verify --strict "$APP/bin/foci-gw" || die "the signature did not survive setgid"
	is_setgid "$APP/bin/foci-gw" || die "foci-gw is not set-group-id"
	say "🏆 $APP/bin/foci-gw is installed, set-group-id $GW_GROUP (gid $gid). It runs after 'make install' or a restart of foci"
}

GW_GROUP=_foci_gw # the group that marks a genuine foci-gw connection (#3597)

# make_gw_group makes a hidden group that nobody is in, and prints its gid. A
# genuine foci-gw, which install makes set-group-id to it, holds this group only
# to register with the Bitwarden helper and then sheds it for good; no agent can
# get or regain it (tested, notes/3597.md Q-A2). Idempotent. It never adds a
# member: an empty group is the invariant.
make_gw_group() {
	local gid
	gid=$(dscl . -read "/Groups/$GW_GROUP" PrimaryGroupID 2>/dev/null | awk '{print $2}') || true
	if [ -z "$gid" ]; then
		local used n=400
		used=$(dscl . -list /Groups PrimaryGroupID | awk '{print $2}')
		while grep -qx "$n" <<<"$used"; do n=$((n + 1)); done
		gid=$n
		dscl . -create "/Groups/$GW_GROUP"
		dscl . -create "/Groups/$GW_GROUP" PrimaryGroupID "$gid"
		dscl . -create "/Groups/$GW_GROUP" Password '*'
		dscl . -create "/Groups/$GW_GROUP" RealName "foci gateway marker (no members)"
	fi
	echo "$gid"
}

# is_setgid reports whether file has the set-group-id bit. A function so that
# the test, which has no root to set the bit, can replace it.
is_setgid() { [ -g "$1" ]; }

# Sourced: scripts/tests/macos-gateway-test.sh.
[ "${BASH_SOURCE[0]}" = "$0" ] || return 0

case "${1:-}" in
-h | --help)
	sed -n '2,/^set -euo/p' "$0" | sed '$d; s/^# \{0,1\}//'
	exit 0
	;;
esac
[ "$(uname -s)" = Darwin ] || die "this is for macOS; on Linux 'sudo make install' installs foci-gw as root"
case "${1:-}" in
install) need_root "$@"; shift; install_gateway "$@" ;;
set)
	need_root "$@"
	[ $# -gt 1 ] || die "see $0 --help"
	[ -d "$APP" ] || die "there is no $APP: install first"
	shift
	write_settings "$@"
	say "saved. Restart foci to use it"
	;;
uninstall) need_root "$@"; rm -rf "$APP"; say "removed. Run 'make install' now: the LaunchAgent still names $APP/bin/foci-gw" ;;
check) check ;;
*) die "see $0 --help" ;;
esac
