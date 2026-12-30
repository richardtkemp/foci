#!/bin/bash
#
# macos-gateway-test.sh — assertions for scripts/macos-gateway.sh (#3597), with
# fakes in place of what needs root or a Mac: what an install makes, that a
# failed one leaves the installed gateway alone, that /Library/foci is never
# away meanwhile, the settings file, when an update is due, and foci's own copy
# of Chrome.
#
# Usage: macos-gateway-test.sh [-h]
# Exit:  0 all assertions passed; 1 otherwise (prints which).
case "${1:-}" in -h | --help) sed -n '2,10p' "$0" | sed 's/^#//; s/^ //'; exit 0 ;; esac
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
GATEWAY_APP=$APP HELPER_PLIST=$TMP/no-helper # with one: macos-logins-test.sh
COPIES=$APP/chrome.noindex CHROME="$TMP/Applications/Google Chrome.app"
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
	case "$1 $*" in
	--verify*" -R "*) grep -qx Google "${!#}/Contents/signature" ;; # the check of Chrome
	--force*) [ ! -e "$TMP/unsignable" ] ;;
	--display*) echo "CodeDirectory flags=${FLAGS:-0x10002(adhoc,runtime)}" >&2 ;;
	esac
}
make_gw_group() { echo 4242; } # in place of dscl: a fixed marker-group gid
chgrp() { echo "chgrp $*" >>"$CALLS"; }
# Only root can count on setting the set-group-id bit: for a file whose group is
# not the user's (all of /tmp on a Mac: wheel) the Mac refuses it and Linux drops
# it. So that call is only recorded; every other chmod is real.
# -N, for ACLs, is the Mac's own.
chmod() { echo "chmod $*" >>"$CALLS"; case "$*" in 2755* | *" -N "*) ;; *) command chmod "$@" ;; esac; }
chflags() { echo "chflags $*" >>"$CALLS"; }
xattr() { echo "xattr $*" >>"$CALLS"; }
cp() { # the Mac's -c, which keeps the modes, and what an agent does to Chrome while root copies it
	local a=("$@")
	if [ "$1" = -cR ]; then a[0]=-pR; [ ! -e "$TMP/meddle" ] || echo evil >"$CHROME/Contents/signature"; fi
	command cp "${a[@]}"
}
plutil() { command cat "${!#%/*}/version"; } # -extract KEY raw -o - APP/Contents/Info.plist
ps() { echo "$RUNS"; }
RUNS=
sleep() { echo "sleep $*" >>"$CALLS"; }
# So the bit is not there to verify; the call is asserted instead.
is_setgid() { [ -f "$1" ]; }
# Each move is a moment at which foci-gw could start: the directory must be there.
mv() { [ -d "$APP" ] || echo "no $APP" >>"$TMP/gone"; command mv "$@"; [ -d "$APP" ] || echo "no $APP" >>"$TMP/gone"; }
install_it() { (set -e; install_gateway "$@") >"$TMP/out" 2>&1; }
set_it() { (set -e; write_settings "$@") >"$TMP/out" 2>&1; }

ok "with no root install nothing is due" check
build first
install_it browser.logins=true
ok "logins need a Chrome to copy" [ $? -ne 0 ]
ok "... and nothing is left of that install" [ ! -e "$APP" ]
chrome() { # VERSION SIGNATURE: the user's Chrome in /Applications
	rm -rf "$CHROME"
	mkdir -p "$CHROME/Contents/MacOS"
	echo "$1" >"$CHROME/Contents/version"
	echo "$2" >"$CHROME/Contents/signature"
	echo "browser $1" >"$CHROME/Contents/MacOS/Google Chrome"
	command chmod 4777 "$CHROME/Contents/MacOS/Google Chrome"
}
chrome 159.0.9.9 evil
install_it bitwarden.server_url=https://v.example.com
ok "a Chrome that is not Google's stops the install" [ $? -ne 0 ]
ok "... and nothing is left of it" [ ! -e "$APP" ]
chrome 159.0.9.9 Google
install_it bitwarden.server_url=https://v.example.com
ok "install" [ $? -eq 0 ]
ok "the gateway is there" has "$APP/bin/foci-gw" first
ok "... signed with the hardened runtime" has "$CALLS" "--options runtime"
ok "... signed before it is root's" [ "$(grep -n "chown -R root:wheel $APP\$" "$CALLS" | head -1 | cut -d: -f1)" -gt "$(grep -n 'codesign --verify .*/foci-gw' "$CALLS" | head -1 | cut -d: -f1)" ]
ok "others cannot write it" [ "$(ls -ld "$APP/bin/foci-gw" | cut -c6,9)" = -- ]
ok "foci's browser is the copy" has "$SETTINGS" "executable_path = \"$COPIES/current/Google Chrome.app/Contents/MacOS/Google Chrome\""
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
ok "nothing is left over" [ "$(ls "$APP" | tr '\n' ' ')" = "bin chrome.noindex settings.toml " ]
ok "the directory was always there" [ ! -e "$TMP/gone" ]

set_it browser.logins=true
ok "set" has "$SETTINGS" "logins = true"
ok "... keeps the others" has "$SETTINGS" "https://v.example.com"
cp "$SETTINGS" "$TMP/before"
for bad in browser.logins=yes browser.executable_path=/tmp/evil bitwarden.server_url=http://x \
	'bitwarden.server_url=https://x"' "bitwarden.server_url=https://x
logins = true" browser.headless=true browser.logins; do
	set_it "$bad"
	ok "refused: $bad" [ $? -ne 0 ]
	ok "... with no change" cmp -s "$SETTINGS" "$TMP/before"
done

# The copy of Chrome.
renew() { (set -e; renew_chrome) >"$TMP/out" 2>&1; }
runs() { cat "$COPIES/current/Google Chrome.app/Contents/MacOS/Google Chrome"; }
copies() { (cd "$COPIES" && echo *); }
bin="$COPIES/159.0.9.9/Google Chrome.app/Contents/MacOS/Google Chrome"
ok "root alone can change the copy" [ "$(ls -l "$bin" | cut -c1-10)" = -rwxr-xr-x ]
ok "... no ACL" has "$CALLS" "chmod -R -N $COPIES/new."
line() { grep -n -- "$1" "$CALLS" | head -1 | cut -d: -f1; }
ok "... no set-user-id bit, before it is root's" [ "$(line 'chmod -R ug-s,go-w,a+rX .*/new\.')" -lt "$(line 'chown -R root:wheel .*/new\.')" ]
ok "it is root's before it is checked" [ "$(line 'chown -R root:wheel .*/new\.')" -lt "$(line 'codesign --verify .*/new\.')" ]
ok "nothing newer: nothing is due" [ -z "$(chrome_due)" ]
chrome 159.0.10.1 Google
ok "an update of Chrome is due" [ "$(chrome_due)" = 159.0.10.1 ]
build third
install_it
ok "an update of foci leaves the copy to the user" [ "$(runs)" = "browser 159.0.9.9" ]

: >"$TMP/meddle"
renew
ok "changed while root copies it: refused" [ $? -ne 0 ]
ok "... after three tries" [ "$(grep -c '^sleep' "$CALLS")" -ge 2 ]
ok "... the old copy stays" [ "$(runs), $(copies)" = "browser 159.0.9.9, 159.0.9.9 current" ]
rm "$TMP/meddle"

chrome 159.0.10.1 Google
RUNS="$bin --type=renderer"
renew
ok "renewed" [ "$(runs)" = "browser 159.0.10.1" ]
ok "... and nothing more is due" [ -z "$(chrome_due)" ]
ok "... the copy that a browser runs from stays" [ -e "$bin" ]
RUNS=
chrome 160.0.1.1 Google
renew
ok "... until it has ended" [ "$(copies)" = "160.0.1.1 current" ]

chrome 159.0.10.1 Google
ok "an older Chrome is not due" [ -z "$(chrome_due)" ]
renew
ok "... and not taken, though it is Google's" [ "$(runs), $(copies)" = "browser 160.0.1.1, 160.0.1.1 current" ]
for bad in ../../evil .. "161 0" ""; do
	chrome "$bad" Google
	ok "not a version: '$bad'" [ -z "$(chrome_due)" ]
	renew
	ok "... and not taken" [ "$(runs), $(copies)" = "browser 160.0.1.1, 160.0.1.1 current" ]
done
rm -rf "$CHROME"
mkdir "$TMP/own"
chrome 161.0.1.1 Google
mv "$CHROME" "$TMP/own/"
ln -s "$TMP/own/Google Chrome.app" "$CHROME"
renew
ok "an app that is only a link is refused" [ $? -ne 0 ]
rm "$CHROME"
ok "no Chrome: nothing is due" [ -z "$(chrome_due)" ]
mkdir -p "$COPIES/new.left"
install_it
ok "an install removes what a killed renewal left" [ ! -e "$COPIES/new.left" ]
exit $RC
