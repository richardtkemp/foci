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
#   sudo scripts/macos-gateway.sh install-all USER [KEY=VALUE...]   the same, and the
#                                   Bitwarden helper (macos-bitwarden.sh) for USER,
#                                   the user foci runs as. 'make install LOGINS=URL'
#                                   runs it, for the whole first install at once
#   sudo /Library/foci/bin/macos-gateway.sh set KEY=VALUE...   change settings;
#                                   then restart foci
#   sudo /Library/foci/bin/macos-gateway.sh chrome   renew foci's copy of Chrome,
#                                   if the one in /Applications is newer. foci asks
#                                   for this by itself, once for each version
#   scripts/macos-gateway.sh chrome-due   print the version of a newer Chrome in
#                                   /Applications, or nothing (no root)
#   sudo scripts/macos-gateway.sh uninstall                back to a foci-gw of
#                                   your own at the next 'make install'
#   scripts/macos-gateway.sh check  succeeds if there is nothing to install:
#                                   the installed one is bin/foci-gw, or there is
#                                   no root install here (no root)
#   scripts/macos-gateway.sh -h|--help
#
# KEYs, as in foci.toml, whose own values are then not used:
#   browser.logins            true or false: agents may use saved logins; needs
#                             Google Chrome in /Applications
#   bitwarden.server_url      your Bitwarden server, https://...
#
# What install makes, all root's:
#   /Library/foci/bin              foci-gw, signed with the hardened runtime (no
#                                  other program can put code into it), and these
#                                  scripts
#   /Library/foci/settings.toml    the KEYs, and the path of the browser
#   /Library/foci/chrome.noindex   the browser foci starts: a copy of the Chrome in
#                                  /Applications, which your user can change. One
#                                  directory for each version, and the link
#                                  "current". A copy never updates itself
#
# If the Bitwarden helper is there, install lets it remember logins, and uninstall
# ends that. Either can be installed first.
set -euo pipefail
# shellcheck source=scripts/macos-root.sh
. "$(dirname "${BASH_SOURCE[0]}")/macos-root.sh"

APP=$GATEWAY_APP
SETTINGS=$APP/settings.toml
REPO=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
KEYS="browser.logins bitwarden.server_url"
CHROME="/Applications/Google Chrome.app"
COPIES=$APP/chrome.noindex # not for Spotlight, which would show a second Chrome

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
	bitwarden.server_url) case "$2" in https://?* | "") echo "\"$2\"" ;; *) die "$1 must start with https://" ;; esac ;;
	*) die "$1 is not one of: $KEYS" ;;
	esac
}

# settings prints the settings file with the changes KEY=VALUE.... It checks all
# of them before it prints anything.
settings() {
	local path logins server gwgid arg v
	path='""'
	# WILL_COPY: an install that has yet to make the first copy asks if it may.
	[ ! -L "$COPIES/current" ] && [ -z "${WILL_COPY:-}" ] || path="\"$COPIES/current/Google Chrome.app/Contents/MacOS/Google Chrome\""
	logins=$(value browser.logins) server=$(value bitwarden.server_url)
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
		browser.logins) logins=$v ;;
		bitwarden.server_url) server=$v ;;
		esac
	done
	logins=${logins:-false} server=${server:-'""'}
	if [ "$logins" = true ] && [ "$path" = '""' ]; then
		die "browser.logins=true needs a copy of Chrome: put Google Chrome in /Applications and run install"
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
	# An update leaves the copy of Chrome as it is: only "chrome" renews it, which
	# the user can refuse.
	if [ -L "$COPIES/current" ] || [ ! -e "$CHROME" ]; then
		settings "$@" >/dev/null
	else
		WILL_COPY=1 settings "$@" >/dev/null
		renew_chrome
	fi
	rm -rf "$COPIES"/new.* # unchecked, from a renewal that was killed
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
	switch_helper "$(gateway_gid)"
	say "🏆 $APP/bin/foci-gw is installed, set-group-id $GW_GROUP (gid $gid). It runs after 'make install' or a restart of foci"
}

# install_all is the whole first install. The gateway comes first: the helper then
# starts once, and serves nobody but root's foci-gw from its first second.
install_all() { # USER KEY=VALUE...
	local user=$1
	shift
	# What the second half needs and can be known now.
	id -u "$user" >/dev/null || die "there is no user $user"
	[ -x "$REPO/bin/foci-bitwarden" ] || die "bin/foci-bitwarden is missing: run 'make foci-bitwarden' first, as your own user"
	install_gateway "$@"
	"$REPO/scripts/macos-bitwarden.sh" install "$user" ||
		die "foci-gw is installed, but not the Bitwarden helper: run the same command again"
}

# uninstall_gateway takes the helper's switch back first: without root's foci-gw
# the helper cannot tell who asks, so it must not give out remembered logins.
uninstall_gateway() {
	switch_helper ""
	rm -rf "$APP"
}

# chrome_version prints the version of the Chrome at APP, or nothing.
chrome_version() { # APP
	local v
	v=$(plutil -extract CFBundleShortVersionString raw -o - "$1/Contents/Info.plist") || return 0
	# It becomes the name of a directory.
	[[ ! $v =~ ^[0-9]+(\.[0-9]+)+$ ]] || echo "$v"
}

# newer succeeds if version A is newer than B.
newer() { # A B
	[ "$1" != "$2" ] && [ "$(printf '%s\n' "$1" "$2" | sort -V | tail -n 1)" = "$1" ]
}

chrome_due() {
	local v
	[ -L "$COPIES/current" ] && [ -e "$CHROME" ] || return 0
	v=$(chrome_version "$CHROME")
	[ -z "$v" ] || ! newer "$v" "$(readlink "$COPIES/current")" || echo "$v"
}

# GOOGLE is what Chrome's signature must satisfy: Google's Developer ID, by its
# team, and the stable Chrome.
GOOGLE='=identifier "com.google.Chrome" and anchor apple generic and certificate 1[field.1.2.840.113635.100.6.2.6] exists and certificate leaf[field.1.2.840.113635.100.6.1.13] exists and certificate leaf[subject.OU] = "EQHXZ8M8AV"'

# copy_chrome puts a proven copy of $CHROME into the empty directory $1. The user,
# and so an agent, can change $CHROME at any time: what counts is the copy, which
# is in a directory that only root can enter and is checked there. The signature
# covers what every file holds and that there is no other; not who may change or
# run them, so that is set first, before the copy is checked and used.
copy_chrome() { # DIR
	local app="$1/Google Chrome.app"
	cp -cR "$CHROME" "$1/" || return 1 # -c: shares the disk space where it can
	[ -d "$app" ] && [ ! -L "$app" ] || return 1
	chflags -R 0 "$app" || return 1
	chmod -R -N "$app" || return 1
	chmod -R ug-s,go-w,a+rX "$app" || return 1
	chown -R root:wheel "$app" || return 1
	xattr -crs "$app" || return 1 # the check refuses Finder's marks
	codesign --verify --deep --strict --all-architectures -R "$GOOGLE" "$app"
}

# renew_chrome makes a copy of $CHROME the current one, if it is newer. Browsers
# that run keep the copy they started from: it goes at the first renewal after
# they have ended.
renew_chrome() {
	local new old v d try
	old=$(readlink "$COPIES/current") || true
	mkdir -p "$COPIES"
	for try in 1 2 3; do
		new=$(mktemp -d "$COPIES/new.XXXXXX") # its own, and closed to others
		if copy_chrome "$new"; then break; fi
		rm -rf "$new"
		if [ "$try" = 3 ]; then
			# $APP alone says "root installed foci-gw": none if this was the start.
			[ -n "$old" ] || rmdir "$COPIES" "$APP" || true
			die "$CHROME cannot be copied as Google signed it, so foci's copy stays ${old:-away}"
		fi
		say "the copy is not what Google signed. Chrome may be updating itself: trying again"
		sleep 20
	done
	v=$(chrome_version "$new/Google Chrome.app")
	# An older one is Google's too, with the holes that were closed since.
	if [ -z "$v" ] || { [ -n "$old" ] && ! newer "$v" "$old"; }; then
		rm -rf "$new"
		say "foci's copy of Chrome stays $old: ${v:-no version} in /Applications is not newer"
		return
	fi
	chmod 755 "$new"
	rm -rf "${COPIES:?}/$v" # what an interrupted renewal left
	mv "$new" "$COPIES/$v"
	rm -f "$COPIES/current.new"
	ln -s "$v" "$COPIES/current.new"
	# rename(2): mv would put the new link into the directory of the old one.
	perl -e 'rename($ARGV[0], $ARGV[1]) or die "$!\n"' "$COPIES/current.new" "$COPIES/current"
	for d in "$COPIES"/*; do
		[ "$d" = "$COPIES/current" ] || [ "$d" = "$COPIES/$v" ] || in_use "$d" || rm -rf "$d"
	done
	say "🏆 foci's copy of Chrome is $v, as Google signed it"
}

# in_use succeeds while a program runs from directory DIR.
in_use() { [[ "$(ps -axww -o command=)" == *"$1/"* ]]; } # DIR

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
install-all)
	need_root "$@"
	[ $# -gt 1 ] || die "see $0 --help"
	shift
	install_all "$@"
	;;
set)
	need_root "$@"
	[ $# -gt 1 ] || die "see $0 --help"
	[ -d "$APP" ] || die "there is no $APP: install first"
	shift
	write_settings "$@"
	say "saved. Restart foci to use it"
	;;
chrome)
	need_root "$@"
	[ -d "$APP" ] || die "there is no $APP: install first"
	[ -L "$COPIES/current" ] || die "there is no copy yet: install makes the first"
	renew_chrome
	;;
chrome-due) chrome_due ;;
uninstall)
	need_root "$@"
	uninstall_gateway
	say "removed. Run 'make install' now: the LaunchAgent still names $APP/bin/foci-gw"
	;;
check) check ;;
*) die "see $0 --help" ;;
esac
