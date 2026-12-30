package main

import (
	"context"
	"os"
	"runtime"
	"time"

	"foci/internal/config"
	"foci/internal/log"
	"foci/internal/peercred"
)

// registerTimeout bounds how long a missing helper can hold up the start.
const registerTimeout = 5 * time.Second

// registerAndDropGroup runs on macOS when root installed a set-group-id foci-gw
// with a marker group (bitwarden.gw_group_gid in the root settings). foci-gw
// starts with that group as its effective group. It registers once with the
// Bitwarden helper — the helper reads this process's pid and pid-version from
// the kernel and persists them, then serves only this process (#3597) — and
// then drops the group from its real, effective and saved ids so neither it nor
// any child it starts can use it again (internal/peercred.DropGroupForGood).
//
// It MUST run before foci-gw starts any child. It fails closed on the drop: if
// the group cannot be shed, foci-gw exits, because an agent it spawned would
// otherwise inherit the marker group. Registration is best-effort: it waits up
// to registerTimeout for a helper that does not listen yet (both start at boot,
// in no fixed order). After that foci-gw drops the group and starts, and logins
// are unavailable until foci restarts: only a new start has the group again.
// The helper survives its OWN restart from the persisted file, so foci-gw never
// has to register again for that.
func registerAndDropGroup() {
	if runtime.GOOS != "darwin" {
		return
	}
	gid := os.Getegid()
	if gid == os.Getgid() {
		return // not set-group-id: no marker group installed
	}
	// The group is shed whatever the root settings say: with them unreadable,
	// every agent would inherit it.
	if want := config.RootGWGroupGID(); want != gid {
		mainLog.Warnf("Bitwarden: foci-gw holds group %d, but the root settings name %d", gid, want)
	}
	ctx, cancel := context.WithTimeout(context.Background(), registerTimeout)
	defer cancel()
	if err := gwVault.Register(ctx); err != nil {
		mainLog.Warnf("Bitwarden: could not register with the helper; logins are unavailable until foci restarts: %v", err)
	} else {
		mainLog.Infof("Bitwarden: registered with the helper")
	}
	if err := peercred.DropGroupForGood(uint32(gid)); err != nil { //nolint:gosec // G115: a gid from the kernel
		log.Fatalf("main", "could not shed the Bitwarden marker group %d, so an agent could inherit it: %v", gid, err)
	}
}
