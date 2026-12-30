#!/bin/bash
#
# macos-gateway-test.sh — assertions for scripts/macos-gateway.sh (#3597), with
# fakes in place of what needs root or a Mac: what an install makes, that a
# failed one leaves the installed gateway alone, that /Library/foci is never
# away meanwhile, the settings file, and when an update is due.
#
# Usage: macos-gateway-test.sh [-h]
# Exit:  0 all assertions passed; 1 otherwise (prints which).
case "${1:-}" in -h | --help) sed -n '2,9p' "$0" | sed 's/^#//; s/^ //'; exit 0 ;; esac
HERE=$(cd "$(dirname "$0")/.." && pwd)
TMP=$(mktemp -d /tmp/macos-gateway-test-XXXXXX)
trap 'rm -rf "$TMP"' EXIT
# shellcheck source=scripts/macos-gateway.sh
. "$HERE/macos-gateway.sh"
set +e
RC=0
ok() { # NAME CONDITION...
	local name=$1
	shift
	if "$@"; then echo "ok   $name"; else echo "FAIL $name: $*"; RC=1; fi
}
no() { ! "$@"; }
has() { grep -qF -- "$2" "$1"; }

# A checkout with only what an install takes.
REPO=$TMP/repo APP=$TMP/app SETTINGS=$TMP/app/settings.toml
CALLS=$TMP/calls
mkdir -p "$REPO/bin" "$REPO/scripts" "$REPO/deploy"
cp "$HERE"/macos-*.sh "$REPO/scripts/"
cp "$HERE/../deploy/foci-gw.entitlements" "$REPO/deploy/"
build() { echo "$1" >"$REPO/bin/foci-gw"; chmod +x "$REPO/bin/foci-gw"; }

# The fakes.
only_root() { :; }
chown() { echo "chown $*" >>"$CALLS"; }
codesign() {
	echo "codesign $*" >>"$CALLS"
	case "$1" in
	--force) [ ! -e "$TMP/unsignable" ] ;;
	--display) echo "CodeDirectory flags=${FLAGS:-0x10002(adhoc,runtime)}" >&2 ;;
	esac
}
make_gw_group() { echo 4242; } # in place of dscl: a fixed marker-group gid
chgrp() { echo "chgrp $*" >>"$CALLS"; }
# Only root can count on setting the set-group-id bit: for a file whose group is
# not the user's (all of /tmp on a Mac: wheel) the Mac refuses it and Linux drops
# it. So that call is only recorded; every other chmod is real.
chmod() { echo "chmod $*" >>"$CALLS"; [ "$1" = 2755 ] || command chmod "$@"; }
# So the bit is not there to verify; the call is asserted instead.
is_setgid() { [ -f "$1" ]; }
# Each move is a moment at which foci-gw could start: the directory must be there.
mv() { [ -d "$APP" ] || echo "no $APP" >>"$TMP/gone"; command mv "$@"; [ -d "$APP" ] || echo "no $APP" >>"$TMP/gone"; }
install_it() { (set -e; install_gateway "$@") >"$TMP/out" 2>&1; }
set_it() { (set -e; write_settings "$@") >"$TMP/out" 2>&1; }

ok "with no root install nothing is due" check
build first
install_it browser.executable_path="/Library/a b/Chrome" bitwarden.server_url=https://v.example.com
ok "install" [ $? -eq 0 ]
ok "the gateway is there" has "$APP/bin/foci-gw" first
ok "... signed with the hardened runtime" has "$CALLS" "--options runtime"
ok "... signed before it is root's" [ "$(grep -n 'chown -R root:wheel' "$CALLS" | head -1 | cut -d: -f1)" -gt "$(grep -n 'codesign --verify' "$CALLS" | head -1 | cut -d: -f1)" ]
ok "others cannot write it" [ "$(ls -ld "$APP/bin/foci-gw" | cut -c6,9)" = -- ]
ok "a path with a space is kept" has "$SETTINGS" 'executable_path = "/Library/a b/Chrome"'
ok "logins are off until asked for" has "$SETTINGS" "logins = false"
ok "the marker-group gid is recorded with the install" has "$SETTINGS" "gw_group_gid = 4242"
ok "foci-gw is made set-group-id (coupled with the gid)" has "$CALLS" "chmod 2755 $APP/bin/foci-gw"
ok "nothing is due after it" check
ok "the installed scripts run alone" "$APP/bin/macos-gateway.sh" --help >/dev/null

build second
ok "a new build is due" no check
: >"$TMP/unsignable"
install_it
ok "a failed update fails" [ $? -ne 0 ]
ok "... and leaves the gateway" has "$APP/bin/foci-gw" first
rm "$TMP/unsignable"
FLAGS="0x2(adhoc)" install_it
ok "a signature without the hardened runtime fails" [ $? -ne 0 ]
ok "... and leaves the gateway" has "$APP/bin/foci-gw" first
install_it browser.logins=perhaps
ok "a bad setting fails" [ $? -ne 0 ]
ok "... and leaves the gateway" has "$APP/bin/foci-gw" first
install_it
ok "update" has "$APP/bin/foci-gw" second
ok "the settings stay" has "$SETTINGS" 'server_url = "https://v.example.com"'
ok "nothing is left over" [ "$(ls "$APP" | tr '\n' ' ')" = "bin settings.toml " ]
ok "the directory was always there" [ ! -e "$TMP/gone" ]

set_it browser.logins=true
ok "set" has "$SETTINGS" "logins = true"
ok "... keeps the others" has "$SETTINGS" "Chrome"
cp "$SETTINGS" "$TMP/before"
for bad in browser.logins=yes browser.executable_path=Chrome browser.executable_path= bitwarden.server_url=http://x \
	'bitwarden.server_url=https://x"' "bitwarden.server_url=https://x
logins = true" browser.headless=true browser.logins; do
	set_it "$bad"
	ok "refused: $bad" [ $? -ne 0 ]
	ok "... with no change" cmp -s "$SETTINGS" "$TMP/before"
done
exit $RC
