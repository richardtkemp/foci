# shellcheck shell=bash
# shellcheck disable=SC2034 # used by the scripts that source it
# macos-root.sh: what the root installs on macOS share. Sourced by
# macos-bitwarden.sh and macos-gateway.sh, never run.
set -euo pipefail
# Not the caller's: root must run no program that another user can change.
export PATH=/usr/bin:/bin:/usr/sbin:/sbin
umask 022

die() { echo "$(basename "$0" .sh): $*" >&2; exit 1; }
say() { echo ">>> $*" >&2; }
need_root() { [ "$(id -u)" -eq 0 ] || die "this needs root: sudo $0 $*"; }

# What the two root installs, the gateway (macos-gateway.sh) and the Bitwarden
# helper (macos-bitwarden.sh), must know of each other. The helper lets a login
# be remembered only while it can tell foci-gw from an agent, which needs root's
# foci-gw. So each install, and the uninstall of the gateway, sets that switch
# from what is there then, in any order (#3597).
GATEWAY_APP=/Library/foci # also in internal/config/rootsettings.go
GW_GROUP=_foci_gw         # the group that marks a genuine foci-gw connection
HELPER_APP=/Library/foci-bitwarden # also in internal/bitwarden/protocol.go
HELPER_LABEL=com.github.richardtkemp.foci-bitwarden
HELPER_PLIST=/Library/LaunchDaemons/$HELPER_LABEL.plist

# gateway_gid prints the id of the marker group if root's gateway is whole: the
# group, its set-group-id foci-gw and the settings agree. Else it prints nothing.
gateway_gid() {
	local gid
	[ -f "$GATEWAY_APP/bin/foci-gw" ] && [ -f "$GATEWAY_APP/settings.toml" ] || return 0
	gid=$(dscl . -read "/Groups/$GW_GROUP" PrimaryGroupID 2>/dev/null | awk '{print $2}') || true
	[[ $gid =~ ^[1-9][0-9]*$ ]] || return 0
	[ "$(stat -f '%u %g %Mp%Lp' "$GATEWAY_APP/bin/foci-gw")" = "0 $gid 2755" ] || return 0
	grep -qx "gw_group_gid = $gid" "$GATEWAY_APP/settings.toml" || return 0
	echo "$gid"
}

# with_switch copies the helper's plist from stdin with the switch set for the
# marker group GID, or off if that is empty. The two options are one line, so
# neither can be there without the other.
with_switch() { # GID
	local line='<string>-remember=false</string>'
	[ -z "$1" ] || line="<string>-remember=true</string><string>-caller=group:$1</string>"
	awk -v line="$line" 'sub(/<string>-remember=.*/, line) { n++ } { print } END { exit n != 1 }' ||
		die "the helper's plist has no -remember option"
}

helper_running() { launchctl print "system/$HELPER_LABEL" >/dev/null 2>&1; }

# stop_helper ends the helper. It lets the request in progress finish.
stop_helper() {
	helper_running || return 0
	say "stopping the helper"
	launchctl bootout "system/$HELPER_LABEL" || true
	for _ in $(seq 1 70); do
		helper_running || return 0
		sleep 1
	done
	die "the helper did not stop"
}

start_helper() {
	say "starting the helper"
	rm -f "$HELPER_APP/run/helper.sock" # what a helper that was killed left
	launchctl bootstrap system "$HELPER_PLIST"
	for _ in $(seq 1 20); do
		[ ! -S "$HELPER_APP/run/helper.sock" ] || return 0
		sleep 1
	done
	die "the helper did not start: see /private/var/log/foci-bitwarden.log and 'launchctl print system/$HELPER_LABEL'"
}

# switch_helper sets the switch of the installed helper, if there is one.
switch_helper() { # GID
	[ -f "$HELPER_PLIST" ] || return 0
	local new=$HELPER_APP/plist.new
	with_switch "$1" <"$HELPER_PLIST" >"$new"
	if cmp -s "$new" "$HELPER_PLIST" && helper_running; then
		rm "$new"
		return 0
	fi
	chown root:wheel "$new"
	chmod 644 "$new"
	stop_helper
	mv -f "$new" "$HELPER_PLIST"
	start_helper
	if [ -n "$1" ]; then
		say "🏆 the Bitwarden helper serves only root's foci-gw now, and logins can be remembered. Restart foci: until then it has no logins"
	else
		say "the Bitwarden helper asks for every login again"
	fi
}

# only_root fails unless root alone can change what is in $1.
only_root() {
	local owner mode
	read -r owner mode <<<"$(stat -f '%u %Lp' "$1")"
	if [ "$owner" != 0 ] || [ $((8#$mode & 8#022)) -ne 0 ]; then
		die "$1 can be changed by others than root ($owner, $mode)"
	fi
}
