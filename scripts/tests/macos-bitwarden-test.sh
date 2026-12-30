#!/bin/bash
#
# macos-bitwarden-test.sh — assertions for scripts/macos-bitwarden.sh (#3585),
# with fakes in place of what needs root, a Mac or the network. It checks the
# order of an install, what it makes, that a failed one leaves the running helper
# alone, the free user id, the check of the directories, and the notice of an
# older helper.
#
# Usage: macos-bitwarden-test.sh [-h]
# Exit:  0 all assertions passed; 1 otherwise (prints which).
case "${1:-}" in -h | --help) sed -n '2,11p' "$0" | sed 's/^#//; s/^ //'; exit 0 ;; esac
HERE=$(cd "$(dirname "$0")/.." && pwd)
TMP=$(mktemp -d /tmp/macos-bitwarden-test-XXXXXX)
trap 'rm -rf "$TMP"' EXIT
# shellcheck source=scripts/macos-bitwarden.sh
. "$HERE/macos-bitwarden.sh"
set +e
RC=0
CALLS=$TMP/calls
ok() { # NAME CONDITION...
	local name=$1
	shift
	if "$@"; then echo "ok   $name"; else echo "FAIL $name: $*"; RC=1; fi
}
has() { grep -qF -- "$2" "$1"; }
before() { # FILE A B
	[ "$(grep -nF -- "$2" "$1" | head -1 | cut -d: -f1)" -lt "$(grep -nF -- "$3" "$1" | head -1 | cut -d: -f1)" ]
}

APP=$TMP/app STATE=$TMP/state LOG=$TMP/log PLIST=$TMP/helper.plist
HELPER_APP=$APP HELPER_PLIST=$PLIST GATEWAY_APP=$TMP/no-gateway # with one: macos-logins-test.sh
mkdir "$TMP/ds"

# The fakes. The directory service is a directory of files.
note() { echo "$*" >>"$CALLS"; }
chown() { note "chown $*"; }
sleep() { :; }
plutil() { :; }
only_root() { :; }
id() { echo 501; }
dscl() {
	case "$2" in
	-read) [ -f "$TMP/ds$3.$4" ] && echo "$4: $(cat "$TMP/ds$3.$4")" ;;
	-list) printf '%s\n' "_a 390" "_b 389" ;;
	-create) mkdir -p "$TMP/ds$3" && { [ -z "${4:-}" ] || printf %s "$5" >"$TMP/ds$3.$4"; } ;;
	esac
}
launchctl() {
	note "launchctl $*"
	case "$1" in
	print) [ -e "$TMP/up" ] ;;
	bootout) rm "$TMP/up" ;;
	bootstrap)
		: >"$TMP/up"
		python3 -c 'import socket,sys; socket.socket(socket.AF_UNIX).bind(sys.argv[1])' "$APP/run/helper.sock"
		;;
	esac
}
stage() {
	note "stage"
	[ ! -e "$TMP/offline" ] || die "offline"
	mkdir "$1" "$1/bin"
	fingerprint >"$1/VERSION"
	echo "${BUILD:-first}" >"$1/bin/foci-bitwarden"
}
install_it() { (set -e; install_helper someone) >"$TMP/out" 2>&1; }

install_it
ok "install" [ $? -eq 0 ]
ok "the user gets a free id" [ "$(cat "$TMP/ds/Users/$BW_USER.UniqueID")" = 388 ]
ok "the user has no shell" [ "$(cat "$TMP/ds/Users/$BW_USER.UserShell")" = /usr/bin/false ]
ok "the vault is private" [ "$(ls -ld "$STATE" | cut -c1-10)" = drwx------ ]
ok "the program is root's" has "$CALLS" "chown -R root:wheel $APP.new"
ok "run/ is the helper's" has "$CALLS" "chown $BW_USER:$BW_USER $APP.new/run"
ok "... after the rest" before "$CALLS" "chown -R" "$APP.new/run"
ok "the plist serves the user" has "$PLIST" "<string>-client=501</string>"
ok "the plist runs the installed bw" has "$PLIST" "<string>-bw=$APP/bw/node_modules/@bitwarden/cli/build/bw.js</string>"
ok "every login is asked for" has "$PLIST" "<string>-remember=false</string>"
ok "nothing is left to fill in" [ "$(grep -c '@[A-Z_]*@' "$PLIST")" = 0 ]

echo secret >"$STATE/account.json"
: >"$CALLS"
: >"$TMP/offline"
install_it
ok "a failed update fails" [ $? -ne 0 ]
ok "... and leaves the helper running" [ -e "$TMP/up" ]
ok "... and its program in place" has "$APP/bin/foci-bitwarden" first
rm "$TMP/offline"

: >"$CALLS"
BUILD=second install_it
ok "update" has "$APP/bin/foci-bitwarden" second
ok "the helper is staged before it stops" before "$CALLS" stage bootout
ok "the helper is stopped before it starts" before "$CALLS" bootout bootstrap
ok "the vault stays" has "$STATE/account.json" secret
ok "the user keeps its id" [ "$(cat "$TMP/ds/Users/$BW_USER.UniqueID")" = 388 ]

ok "an up-to-date helper needs nothing" [ -z "$(check 2>&1)" ]
echo old >"$APP/VERSION"
check >"$TMP/out" 2>&1
ok "an old helper is named" has "$TMP/out" "sudo scripts/macos-bitwarden.sh install"

(uninstall) >"$TMP/out" 2>&1
ok "uninstall" [ ! -e "$APP" -a ! -e "$STATE" -a ! -e "$PLIST" -a ! -e "$TMP/up" ]
ok "without a helper there is nothing to say" [ -z "$(check 2>&1)" ]

# only_root itself.
unset -f only_root
eval "$(sed -n '/^only_root()/,/^}/p' "$HERE/macos-root.sh")"
stat() { echo "$STAT"; }
for good in "0 755" "0 700"; do STAT=$good; ok "root's directory: $good" eval '(only_root /x) 2>/dev/null'; done
for bad in "501 755" "0 775" "0 757"; do STAT=$bad; ok "refused: $bad" eval '! (only_root /x) 2>/dev/null'; done
exit $RC
