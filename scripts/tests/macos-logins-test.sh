#!/bin/bash
#
# macos-logins-test.sh — assertions for the two root installs of a Mac together
# (#3597): scripts/macos-gateway.sh and scripts/macos-bitwarden.sh, with fakes in
# place of what needs root or a Mac. Whatever is installed, updated or removed,
# and in whatever order, the running helper lets logins be remembered only if it
# also serves root's foci-gw alone, and only while that one is there.
#
# Usage: macos-logins-test.sh [-h]
# Exit:  0 all assertions passed; 1 otherwise (prints which).
case "${1:-}" in -h | --help) sed -n '2,10p' "$0" | sed 's/^#//; s/^ //'; exit 0 ;; esac
HERE=$(cd "$(dirname "$0")/.." && pwd)
TMP=${LOGINS_TEST_TMP:-}

# in_script runs one function of a script, as root would, with the fakes.
in_script() ( # SCRIPT FUNCTION [ARG...]
	script=$1
	shift
	# shellcheck source=/dev/null
	. "$HERE/$script"
	GATEWAY_APP=$TMP/gateway HELPER_APP=$TMP/helper HELPER_PLIST=$TMP/helper.plist REPO=$TMP/repo
	STATE=$TMP/state LOG=$TMP/log
	SETTINGS=$GATEWAY_APP/settings.toml COPIES=$GATEWAY_APP/chrome.noindex CHROME=$TMP/no-chrome
	if [ "$script" = macos-gateway.sh ]; then APP=$GATEWAY_APP; else APP=$HELPER_APP; fi
	only_root() { :; }
	chown() { :; }
	sleep() { :; }
	plutil() { :; }
	id() { echo 501; }
	codesign() { case "$1" in --display) echo "flags=0x10002(adhoc,runtime)" >&2 ;; esac; }
	# Who owns a file and its set-group-id bit are notes beside it.
	chgrp() { echo "$1" >"$2.group"; }
	chmod() { case "$1" in 2755) echo 2755 >"$2.mode" ;; *) command chmod "$@" ;; esac; }
	is_setgid() { [ -f "$1.mode" ]; }
	stat() { echo "0 $(cat "$TMP/ds/Groups/$(cat "${!#}.group").PrimaryGroupID") $(cat "${!#}.mode")"; }
	stage() { mkdir "$1" "$1/bin"; }
	fingerprint() { echo x; }
	dscl() {
		case "$2" in
		-read) [ -f "$TMP/ds$3.$4" ] && echo "$4: $(cat "$TMP/ds$3.$4")" ;;
		-list) echo "_a 400" ;;
		-create) mkdir -p "$TMP/ds$3" && { [ -z "${4:-}" ] || printf %s "$5" >"$TMP/ds$3.$4"; } ;;
		esac
	}
	launchctl() {
		echo "launchctl $1" >>"$TMP/calls"
		case "$1" in
		print) [ -e "$TMP/up" ] ;;
		bootout) [ ! -e "$TMP/stuck" ] && rm "$TMP/up" ;;
		bootstrap) # keeps what the running helper was started with
			cp "$HELPER_PLIST" "$TMP/up"
			python3 -c 'import socket,sys; socket.socket(socket.AF_UNIX).bind(sys.argv[1])' "$HELPER_APP/run/helper.sock"
			;;
		esac
	}
	set -e
	"$@"
)

# install-all starts the other script as a program of its own: this file, linked
# to that name.
if [ "$(basename "$0")" = macos-bitwarden.sh ]; then
	HERE=$LOGINS_TEST_HERE
	[ ! -e "$TMP/offline" ] || exit 1
	in_script macos-bitwarden.sh install_helper "$2"
	exit
fi

TMP=$(mktemp -d /tmp/macos-logins-test-XXXXXX)
[ -d "$TMP" ] || exit 1
trap 'rm -rf "$TMP"' EXIT
export LOGINS_TEST_TMP=$TMP LOGINS_TEST_HERE=$HERE
RC=0
ok() { # NAME CONDITION...
	local name=$1
	shift
	if "$@"; then echo "ok   $name"; else echo "FAIL $name: $*"; RC=1; fi
}
mkdir -p "$TMP/repo/bin" "$TMP/repo/deploy" "$TMP/repo/scripts" "$TMP/ds"
for f in foci-gw foci-bitwarden; do
	echo "$f" >"$TMP/repo/bin/$f"
	chmod +x "$TMP/repo/bin/$f"
done
cp "$HERE/../deploy/foci-gw.entitlements" "$HERE/../deploy/foci-bitwarden.launchd.plist.tmpl" "$TMP/repo/deploy/"
cp "$HERE/macos-gateway.sh" "$HERE/macos-root.sh" "$TMP/repo/scripts/"
cp "$HERE/tests/$(basename "$0")" "$TMP/repo/scripts/macos-bitwarden.sh"
chmod +x "$TMP/repo/scripts/macos-bitwarden.sh"

gateway() { in_script macos-gateway.sh "$@" >"$TMP/out" 2>&1; }
helper() { in_script macos-bitwarden.sh "$@" >"$TMP/out" 2>&1; }

# running prints how the running helper was started: on, off, none, or BAD, such
# as one option without the other.
running() {
	[ -e "$TMP/up" ] || { echo none; return; }
	case "$(grep -oE -- '<string>-(remember|caller)=[a-z0-9:]*' "$TMP/up" | tr '\n' ' ')" in
	"<string>-remember=true <string>-caller=group:401 ") echo on ;;
	"<string>-remember=false ") echo off ;;
	*) echo BAD ;;
	esac
}
is() { ok "$1" [ "$(running)" = "$2" ]; }
starts() { grep -c bootstrap "$TMP/calls"; }
clean() {
	rm -rf "$TMP/up" "$TMP/gateway" "$TMP/helper" "$TMP/state" "$TMP/ds" "$TMP/helper.plist"
	mkdir "$TMP/ds"
	: >"$TMP/calls"
}

clean
helper install_helper me
is "the helper alone: off" off
gateway install_gateway
is "then the gateway: on" on
: >"$TMP/calls"
gateway install_gateway
is "an update of the gateway: still on" on
ok "... and the helper was not restarted" [ "$(starts)" = 0 ]
helper install_helper me
is "an update of the helper: still on" on
: >"$TMP/stuck"
gateway uninstall_gateway
ok "the helper does not stop: the uninstall of the gateway fails" [ $? -ne 0 ]
ok "... and the gateway stays" [ -f "$TMP/gateway/bin/foci-gw" ]
is "... and the helper as it was" on
rm "$TMP/stuck"
gateway uninstall_gateway
is "the gateway goes, the helper stays: off" off
ok "... and the gateway is gone" [ ! -e "$TMP/gateway" ]
helper install_helper me
is "an update of the helper after that: off" off

clean
gateway install_gateway
is "the gateway alone: no helper" none
helper install_helper me
is "then the helper: on" on
ok "... from its first start" [ "$(starts)" = 1 ]

# A gateway that is not whole cannot register, so it does not count.
rm -r "$TMP/gateway"
helper install_helper me
is "the gateway was deleted by hand: off at the next install" off
gateway install_gateway
is "... and on with a new one" on
echo 0755 >"$TMP/gateway/bin/foci-gw.mode"
helper install_helper me
is "foci-gw without its set-group-id bit: off" off
gateway install_gateway
sed -i.bak 's/gw_group_gid = .*/gw_group_gid = 7/' "$TMP/gateway/settings.toml"
helper install_helper me
is "settings with another group: off" off

clean
gateway install_all me bitwarden.server_url=https://v.example.com
is "all at once: on" on
ok "... with one start of the helper" [ "$(starts)" = 1 ]
clean
: >"$TMP/offline"
gateway install_all me
ok "the helper cannot be installed: it says so" grep -q "run the same command again" "$TMP/out"
rm "$TMP/offline"
gateway install_all me
is "... and the same command again: on" on
clean
mv "$TMP/repo/bin/foci-bitwarden" "$TMP/away"
gateway install_all me
ok "no helper was built: nothing is installed" [ ! -e "$TMP/gateway" ]
exit $RC
