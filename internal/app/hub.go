package app

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"foci/internal/agent"
	"foci/internal/chatmeta"
	"foci/internal/clock"
	"foci/internal/command"
	"foci/internal/config"
	"foci/internal/delegator"
	"foci/internal/fap"
	flog "foci/internal/log"
	"foci/internal/mermaid"
	"foci/internal/platform"
	"foci/internal/question"
	"foci/internal/session"
	"foci/internal/tools"
	"foci/internal/voice"
)

// WebSocket tuning. pingPeriod < pongWait so a silent socket is detected
// within one missed pong (dead-socket detection without relying on a clean
// close — mirrors the client's pingInterval).
const (
	writeWait    = 10 * time.Second
	pongWait     = 60 * time.Second
	pingPeriod   = (pongWait * 9) / 10
	maxFrameSize = 1 << 20 // 1 MiB inbound frame cap
	sendBuffer   = 256     // per-socket outbound queue depth
	// How long enqueue blocks for queue space before giving up on a stalled socket
	// and closing it (so the client reconnects and replays). Bounded so a slow
	// consumer can't wedge the producing turn indefinitely.
	enqueueBlockWait = 2 * time.Second
)

// Reliability tuning (wire-protocol §3). The replay buffer + inbound dedup
// window turn at-least-once delivery into effectively exactly-once rendering on
// a phone that drops the socket constantly. These are the code defaults;
// [platforms.app] replay_buffer / replay_ttl override them per the config cascade.
const (
	defaultReplayBufferDepth = 1000                          // max retained server frames per conversation (in-memory)
	defaultReplayTTL         = 24 * time.Hour                // max age of a retained in-memory frame
	defaultReplayStoreTTL    = 30 * 24 * time.Hour           // max age of a durably-stored frame (backfill DB)
	defaultReplayStoreFile   = config.DefaultReplayStoreFile // durable replay-frame DB, relative to data_dir
	maxSeenInbound           = 4096                          // per-conversation inbound dedup window (mirrors client)
	defaultDevicesFile       = "app-devices.json"
	maxReplayPage            = 10000 // max frames per GET /app/replay page (HTTP backfill; the app applies a page as ONE Room transaction, so big pages are cheap)
	maxResumeStoreReplay     = 2000  // max durable-store frames pushed over the ws on reconnect resume — the app dispatches ws frames one-by-one, so keep this burst modest
)

// Hub multiplexes all live app WebSockets. It owns the per-agent appConn
// registry, the sessionKey→conversation binding map, and the set of physical
// sockets. It implements platform.ConnectionSource[*appConn] so the generic
// adapter can expose it as a platform.ConnectionManager.
type Hub struct {
	shellRuns shellRunRegistry // running "!cmd" commands, for cancel (#2812)

	// paletteDefs maps a palette id (paletteID) to its commands (#3403): every
	// palette a conversation or agent has been computed to have, so a socket
	// can be sent a definition by id. Distinct palettes are few (one per
	// agent, plus a handful of session states), so it is never pruned.
	paletteDefs sync.Map

	deps     platform.ProviderDeps
	pairKeys *pairKeyStore
	blobs    *blobStore
	mermaid  *mermaid.Renderer // POST /app/render/mermaid (#1980); shared with send_to_chat
	tokens   *pushTokens
	pusher   *fcmPusher
	devices  *deviceStore
	authLim  *authLimiter
	trust    *proxyTrust // trusted_proxies: whose X-Forwarded-For remoteIP honours (#3078)

	// askgw holds the pending ask-gateway prompts, shown app-wide (#2707).
	askgw askgwPromptSet

	// pinSum answers pin.summarize with a model-written pin label (#2956).
	pinSum *pinSummariser
	// autoName names open chats that have no name set on purpose, from the
	// conversation, with pinSum's model (#2962).
	autoName *autoNamer
	// sections finds each app chat's sections (its table of contents) with
	// pinSum's model as the chat goes (#2993).
	sections *sectioner
	// subAct keeps each running subagent's latest steps and its Stop-view
	// summary (#2960).
	subAct *subagentActivityStore

	// helloMu guards helloByDevice/helloWarns only — deliberately not h.mu,
	// which is held across conversation fan-out; a disconnect must never queue
	// behind that.
	helloMu       sync.Mutex
	helloByDevice map[string]*helloState // deviceID → handshake health (#1713)
	helloWarns    *flog.WarnLimiter      // debounces the outage warning, keyed by deviceID (#1713)

	host           string          // advertised in hello.caps.host (config [platforms.app].host)
	replayDepth    int             // config-driven replay buffer depth (0 = default)
	replayTTL      time.Duration   // config-driven replay buffer TTL (0 = default)
	frames         *frameStore     // durable replay-frame backstop (nil when no data_dir)
	checkboxes     *checkboxStore  // durable checkbox-state mirror store (nil when no data_dir → live-only mirror, #1360)
	lockScreen     lockScreenState // the agent-started lock screen and its event log (#3365); zero value = in-memory only
	allowedDevices map[string]bool // non-empty = pairing allowlist

	// Checkbox-mirror bounds (#1360), resolved from [platforms.app] in
	// newHub. Zero = the code default at the use site (the trimBufferLocked
	// discipline), so a directly-constructed hub (tests) is bounded the same
	// as a configured one.
	checkboxReplayDocs int           // max documents one post-hello replay sends
	checkboxReplayAge  time.Duration // max age of a document that replay sends
	checkboxRetention  time.Duration // hub-start sweep removes documents not updated for this long

	mu         sync.RWMutex
	agents     map[string]*appConn // agentID → its connection
	agentOrder []string            // registration order (for default-agent resolution)
	// stoppedSlot: agentID → its place in agentOrder when StopAgent removed
	// it, so a live rename can give the new id the same place (the first
	// agent is the default one, #2787). Guarded by mu.
	stoppedSlot map[string]int
	// agentCfgs holds each registered agent's config (agentID →
	// config.AgentConfig), written by setupAgent. A sync.Map, not h.mu: the
	// roster reads it while holding h.mu. It is how an agent hot-added by
	// /agents new (#963), absent from the startup config, gets its name,
	// emoji and avatar in the roster.
	agentCfgs    sync.Map
	convs        map[string]*convBinding // conversationId → durable conversation state (outlives sockets)
	bySession    map[string]*convBinding // sessionKey → conversation binding
	clients      map[*wsClient]struct{}  // live sockets
	deliverMu    sync.Mutex              // serialises deliverBinding's find-or-create + default pin
	prompts      map[string]*convBinding // promptID → binding (live interactive prompts)
	batchPrompts map[string]*batchPrompt // promptID → batched-ask callback (app-only multi-question form)
	// closedBatch: promptID → how a batched ask's registration was claimed — by a
	// user's submit (answered unless it was a cancel) or by the expiry sweep
	// (removed from the app). A racing second submit finds the registration gone;
	// this is how it tells a DUPLICATE of an answer from a late answer to a dead
	// ask (#2080) in the window before the closing frame (Done / remove) is in the
	// frame history. Bounded by that EVENT, not a timer: written under h.mu in the
	// claim's own critical section, deleted by the closing frame's onRecorded
	// (convBinding.sendThen). After that, promptHistory classifies from the frames.
	closedBatch map[string]batchClosure
	notifs      map[string]*convBinding // notification messageID → binding (for in-place edit, e.g. compaction ⏳→✅)
	toolCalls   *toolCallRegistry       // InvocationID → waiting InvokeTool caller

	// pinsMu serialises the read-modify-write on a chat's pinned-message set
	// (handlePin). Deliberately not h.mu: it is held across a SessionIndex
	// read+write, and h.mu is held across conversation fan-out.
	pinsMu sync.Mutex

	// readMu makes handleRead's forward-only last_read compare-and-set atomic,
	// so two devices' concurrent reads can't both pass the compare against the
	// same stored value and let the older one land last. Not h.mu, for the same
	// reason as pinsMu.
	readMu sync.Mutex

	// settingsMu serialises every read or write of the global app-settings bag
	// (one system_state row) TOGETHER WITH the snapshot fan-out that follows it.
	// Two devices putting different keys at once would otherwise both merge
	// into the same stale base and the second write would drop the first's key
	// (#1185); and with the send outside the lock, an older snapshot can reach a
	// client after a newer one and roll its settings back (#2081). Not h.mu,
	// for the same reason as pinsMu: it is held across a SessionIndex
	// read+write, and here across the sends too.
	settingsMu sync.Mutex
	// notifySystem caches the bag's notify_for_system_messages for the send
	// path (notifySystemMessages): notifySystemUnknown until first read, then
	// notifySystemOff or notifySystemOn. handleSettingPut refreshes it.
	notifySystem atomic.Int32

	// openSetMu serialises every writer of the shared open-set (open_chats):
	// handleConversationOpenSet's full replace, mintSessionConversation's append
	// and the auto-close sweep's filter (#1243), each together with its
	// conversation.openSync fan-out — with the send outside the lock an older
	// set can reach a device after a newer one and close a just-opened tab
	// (the #2081 shape settingsMu guards against for settings). Held across
	// the sends on purpose; deliberately not h.mu — see settingsMu.
	openSetMu sync.Mutex
	// sessionChatMu serialises openSessionConversation's lookup and mint, so
	// concurrent sends to one new named session mint one conversation (#3097).
	sessionChatMu sync.Mutex

	autoCloseOnce  sync.Once     // startAutoCloseSweep starts at most one loop per hub
	autoCloseEvery time.Duration // sweep cadence override; 0 = autoCloseSweepInterval (tests shrink it)

	// configEditMu serialises every config-editor file write (checkedFileEdit):
	// the whole read → plan → whole-file check → atomic-write sequence, so two
	// concurrent config.* frames cannot interleave their plans over one file.
	// Leaf-level like pinsMu — taken and released inside one handler call.
	configEditMu sync.Mutex

	// Waiting-on-other (#3112, waiting.go). waitClock is the clock the rule
	// and its sweep run on (nil = the wall clock; tests set a fake);
	// waitInputsFor replaces the agent lookup in tests (nil = the agent's
	// own); waitSweepOnce starts the sweep once.
	waitClock     clock.Clock
	waitInputsFor func(agentID string) waitInputs
	waitSweepOnce sync.Once

	lockWatchOnce sync.Once // startLockWatchdog starts at most one watchdog per hub (#3171)

	usageRecheckOnce sync.Once // startUsageRecheck starts at most one loop per hub (#3267)

	wizardMu      sync.Mutex
	wizards       map[string]*wizardSession // wizardId → live out-of-band wizard session
	wizardByScope map[string]string         // wizard scope (session key) → wizardId
}

// featureInteractiveBatch is the ClientHello capability a client advertises to
// receive multi-question asks as one batched form (vs sequential prompts).
const featureInteractiveBatch = "interactiveBatch"

// featureWizard is the ClientHello capability a client advertises to receive
// command wizards as structured wizard.step/wizard.end frames (out-of-band
// rendering) instead of plain system messages.
const featureWizard = "wizard"

// featureSettingsSync is the ClientHello capability a client advertises to
// receive the synced app-preferences bag (settings.snapshot) and mirror its own
// changes back via setting.put.
const featureSettingsSync = "settingsSync"

// featureToolCalls is the capability for tool-call transcript content (#999):
// the server advertises it in hello's Caps.Features (it can send tool.call
// frames), and a client advertises it in its ClientHello to receive them. A
// client without it never meets a tool.call frame: live and on resume it gets
// a conversation.ack at the same seq instead (toolCallPlaceholder), because a
// pre-#999 client shows an "Update needed" dialog for any live frame type it
// cannot decode, and a skipped seq would hold its resume mark below the hole.
const featureToolCalls = "toolCalls"

// featurePaletteRefs is the ClientHello capability for palette pointers
// (#3403): such a client gets each distinct command palette defined once per
// socket (a fap.Palette frame) and then only pointers to it (AgentInfo,
// ConversationInfo and Commands paletteId). A client without it keeps the
// full per-conversation Commands frames.
const featurePaletteRefs = "paletteRefs"

// systemStateAppSettings is the system_state key under which the whole synced
// app-preferences bag is stored as a JSON object.
const systemStateAppSettings = "app_settings"

// systemStateOpenChats is the system_state key under which the user's shared
// open-set (the conversations open across their devices) is stored as a JSON
// array of conversation ids, so a device offline during a change catches up on
// reconnect. The session package owns the name: the transcript sweeps read the
// set from the store directly (session.OpenChatSessionKeys, #3134).
const systemStateOpenChats = session.SystemStateOpenChats

// batchPrompt holds the in-flight callback for one batched (multi-question) ask.
// The app returns all answers in a single InteractiveResponse.Answers; onResp
// feeds them back into the ask layer (tools.AskPresentBatchFn's onResponse).
type batchPrompt struct {
	b      *convBinding
	onResp func(answers []string)

	created time.Time // registration time; the expiry sweep ages from here

	mu      sync.Mutex
	answers []string // accumulated per-question answers (streamed via InteractiveProgress)
}

func newHub(deps platform.ProviderDeps) *Hub {
	// Resolve the typed [platforms.app] config (nil = all code defaults).
	var appCfg *config.AppSpecific
	if deps.Config != nil {
		if p := deps.Config.Platform("app"); p != nil {
			appCfg = p.App
		}
	}

	devicesFile := defaultDevicesFile
	if appCfg != nil && appCfg.DevicesPath != "" {
		devicesFile = appCfg.DevicesPath
	}
	devicePath, pushTokensPath := "", ""
	if deps.Config != nil && deps.Config.DataDir != "" {
		devicePath = filepath.Join(deps.Config.DataDir, devicesFile)
		pushTokensPath = filepath.Join(deps.Config.DataDir, defaultPushTokensFile)
	}
	devices := newDeviceStore(devicePath)
	// Saved push registry (#3196): a phone that registered before a restart
	// still gets wake pushes after it. Entries for unpaired devices are dropped.
	tokens := loadPushTokens(pushTokensPath, devices.paired)

	blobDataDir := ""
	if deps.Config != nil {
		blobDataDir = deps.Config.DataDir
	}
	blobs := newBlobStore(blobDir(blobDataDir))
	if appCfg != nil {
		if appCfg.MaxBlobMB != nil && *appCfg.MaxBlobMB > 0 {
			blobs.maxBytes = int64(*appCfg.MaxBlobMB) << 20
		}
		blobs.ttl = durationOr(appCfg.BlobTTL, blobs.ttl)
	}
	var mermaidCmd, mermaidBrowser string
	if appCfg != nil {
		mermaidCmd, mermaidBrowser = appCfg.MermaidCmd, appCfg.MermaidBrowser
	}
	mermaidR := mermaid.Shared(blobDataDir, mermaidCmd, mermaidBrowser)

	// Durable replay-frame store (server-side backfill DB). Needs a data_dir;
	// absent → frames stays nil and every frameStore method no-ops, so the hub
	// degrades to the in-memory-only buffer it had before.
	var frames *frameStore
	if deps.Config != nil && deps.Config.DataDir != "" {
		storeFile := defaultReplayStoreFile
		storeTTL := defaultReplayStoreTTL
		if appCfg != nil {
			if appCfg.ReplayStorePath != "" {
				storeFile = appCfg.ReplayStorePath
			}
			storeTTL = durationOr(appCfg.ReplayStoreTTL, defaultReplayStoreTTL)
		}
		storePath := filepath.Join(deps.Config.DataDir, storeFile)
		if fs, err := newFrameStore(storePath, storeTTL); err != nil {
			appLog.Errorf("durable replay store %s: %v — falling back to in-memory replay only", storePath, err)
		} else {
			frames = fs
		}
	}

	// Durable checkbox-state store (#1360). Its own file, not chat_metadata:
	// document keys are attachment blob ids — global, not conversation-scoped —
	// so there is no agent+chatID to key. Absent data_dir or a failed open
	// leaves it nil: the mirror still runs live (puts fan out), but such a put
	// is not persisted and not replayed after reconnect. The path and the
	// document cap are [platforms.app] knobs (checkbox_store_path /
	// checkbox_max_docs), resolved like the frame store's above.
	var checkboxes *checkboxStore
	if deps.Config != nil && deps.Config.DataDir != "" {
		cbFile := defaultCheckboxStoreFile
		if appCfg != nil && appCfg.CheckboxStorePath != "" {
			cbFile = appCfg.CheckboxStorePath
		}
		cbPath := filepath.Join(deps.Config.DataDir, cbFile)
		if cs, err := newCheckboxStore(cbPath); err != nil {
			appLog.Errorf("checkbox store %s: %v — checkbox sync runs live-only (puts are not persisted and not replayed)", cbPath, err)
		} else {
			checkboxes = cs
		}
		if checkboxes != nil && appCfg != nil && appCfg.CheckboxMaxDocs != nil && *appCfg.CheckboxMaxDocs > 0 {
			checkboxes.maxDocs = *appCfg.CheckboxMaxDocs
		}
	}

	// Lock screen store (#3365): the running lock and its event log, so a
	// lock survives a restart and its caller can read what happened. Absent
	// data_dir or a failed open keeps both in memory only.
	var lockStore *lockScreenStore
	if deps.Config != nil && deps.Config.DataDir != "" {
		lsPath := filepath.Join(deps.Config.DataDir, defaultLockScreenStoreFile)
		if st, err := newLockScreenStore(lsPath); err != nil {
			appLog.Errorf("lock screen store %s: %v — a lock screen will not survive a restart", lsPath, err)
		} else {
			lockStore = st
		}
	}

	h := &Hub{
		frames:        frames,
		checkboxes:    checkboxes,
		deps:          deps,
		pinSum:        newPinSummariser(appCfg, endpointsOf(deps.Config), secretReader(deps)),
		autoName:      newAutoNamer(appCfg),
		sections:      newSectioner(appCfg),
		subAct:        newSubagentActivityStore(),
		pairKeys:      newPairKeyStore(),
		blobs:         blobs,
		mermaid:       mermaidR,
		tokens:        tokens,
		devices:       devices,
		authLim:       newAuthLimiter(authFailMax, authFailWindow),
		trust:         &proxyTrust{},
		agents:        make(map[string]*appConn),
		convs:         make(map[string]*convBinding),
		bySession:     make(map[string]*convBinding),
		clients:       make(map[*wsClient]struct{}),
		prompts:       make(map[string]*convBinding),
		batchPrompts:  make(map[string]*batchPrompt),
		notifs:        make(map[string]*convBinding),
		toolCalls:     newToolCallRegistry(),
		wizards:       make(map[string]*wizardSession),
		wizardByScope: make(map[string]string),
	}
	h.lockScreen.store = lockStore
	h.restoreLockScreen()
	h.pinSum.warnIfUnconfigured()
	h.configureTrustedProxies(appCfg)
	if appCfg != nil {
		h.host = appCfg.Host
		if appCfg.ReplayBuffer != nil && *appCfg.ReplayBuffer > 0 {
			h.replayDepth = *appCfg.ReplayBuffer
		}
		h.replayTTL = durationOr(appCfg.ReplayTTL, 0)
		if appCfg.CheckboxReplayDocs != nil && *appCfg.CheckboxReplayDocs > 0 {
			h.checkboxReplayDocs = *appCfg.CheckboxReplayDocs
		}
		h.checkboxReplayAge = durationOr(appCfg.CheckboxReplayTTL, 0)
		h.checkboxRetention = durationOr(appCfg.CheckboxRetention, 0)
		if len(appCfg.AllowedDevices) > 0 {
			h.allowedDevices = make(map[string]bool, len(appCfg.AllowedDevices))
			for _, id := range appCfg.AllowedDevices {
				h.allowedDevices[id] = true
			}
		}
	}

	if deps.Ctx != nil {
		safeGo("blob-reaper", func() { h.blobs.reaper(deps.Ctx) })
		if h.frames != nil {
			safeGo("frame-store-janitor", func() { h.frames.janitor(deps.Ctx.Done()) })
		}
		// Offline wake-push via FCM. Credential resolution, in priority order:
		// decomposed app.fcm_* secret fields (#967, preferred — no JSON/path ever
		// touches foci.toml or disk), then [platforms.app].fcm_credentials (a
		// JSON file path in foci.toml), then the legacy app.fcm_credentials
		// secret holding a file path. Absent (or push=false) → push stays
		// disabled gracefully. See newFCMPusherForApp.
		pushEnabled := appCfg == nil || appCfg.Push == nil || *appCfg.Push
		window := durationOr(appCfgPushCoalesce(appCfg), defaultPushCoalesce)
		if pushEnabled {
			// Convert only a genuinely non-nil store to the config.SecretGetter
			// interface: passing a nil *secrets.Store straight into an interface
			// parameter yields a non-nil interface wrapping a nil pointer (the
			// classic Go "typed nil" trap), which would make newFCMPusherForApp's
			// own `secrets != nil` check pass and then panic on first .Get call.
			var secretStore config.SecretGetter
			if deps.SecretStore != nil {
				secretStore = deps.SecretStore
			}
			h.pusher = newFCMPusherForApp(deps.Ctx, appCfg, secretStore, tokens, window)
			if h.pusher == nil {
				appLog.Warnf("app push enabled but no FCM credentials found (checked app.fcm_project_id/fcm_client_email/fcm_private_key secret fields, [platforms.app].fcm_credentials, and the legacy app.fcm_credentials secret path) — offline wake pushes disabled")
			}
		}
	}
	return h
}

// appCfgPushCoalesce returns the configured push-coalesce duration string, or "".
func appCfgPushCoalesce(c *config.AppSpecific) string {
	if c == nil {
		return ""
	}
	return c.PushCoalesce
}

// durationOr parses a duration string, returning fallback on empty or parse error.
func durationOr(s string, fallback time.Duration) time.Duration {
	if s == "" {
		return fallback
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		appLog.Warnf("bad duration %q: %v — using %s", s, err, fallback)
		return fallback
	}
	return d
}

// pushNotify fires a coalesced offline wake push for a conversation (no-op when
// push is unconfigured). Used as convBinding.notifyOffline. Resolves the agent
// display name and session title from the payload's identity fields so the
// client notification shows who the message is from.
func (h *Hub) pushNotify(p pushPayload) {
	if h.pusher == nil {
		return
	}
	// The user is reading this conversation on a connected device: waking an
	// offline device would only alert for a message the reader's read receipt
	// clears a moment later (#2202). Skipped before notify, so no coalescing
	// window is consumed either.
	// A depth-mode leaf is on screen whenever its root is (#2611): the root's
	// depth view shows it.
	if h.isViewed(p.ConvID) || h.isViewed(h.depthRootOf(p.ConvID)) {
		appLog.Debugf("push: skip wake for conv=%s, viewed on a connected device", p.ConvID)
		return
	}
	p.AgentName, _ = h.agentDisplay(p.AgentID)
	p.SessionTitle = h.aliasForChat(p.AgentID, p.ChatID)
	h.pusher.notify(p, h.connectedDeviceIDs())
}

// connectedDeviceIDs returns the set of device IDs that currently hold at least
// one live socket. Such devices receive frames over that socket, so they are
// excluded from wake pushes. Snapshots the client set under h.mu, then reads
// each deviceID under its own lock (never both at once — attach takes b.mu
// before client.mu, so nesting the other way here could deadlock).
func (h *Hub) connectedDeviceIDs() map[string]bool {
	h.mu.RLock()
	clients := make([]*wsClient, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
	}
	h.mu.RUnlock()
	ids := make(map[string]bool, len(clients))
	for _, c := range clients {
		c.mu.Lock()
		id := c.deviceID
		c.mu.Unlock()
		if id != "" {
			ids[id] = true
		}
	}
	return ids
}

// caps reports the server capability set advertised in `hello`, including the
// push transports available.
func (h *Hub) caps() fap.Caps {
	c := fap.Caps{Versions: []int{fap.ProtocolVersion}, Host: h.host}
	// Always on: whether frames are actually sent is the per-session
	// show_tool_calls gate (appSink), not a server-wide switch.
	c.Features = append(c.Features, featureToolCalls)
	if h.pusher != nil {
		c.Push = []string{"fcm"}
	}
	// h.mu only copies the connections: streamSetup calls the gateway
	// (#3170).
	h.mu.RLock()
	conns := make([]*appConn, 0, len(h.agents))
	for _, conn := range h.agents {
		conns = append(conns, conn)
	}
	h.mu.RUnlock()
	for _, conn := range conns {
		if voice.STTConfigured(conn.stt) {
			c.Features = append(c.Features, "voice")
			break
		}
	}
	for _, conn := range conns {
		if conn.streamSetup().STT != nil {
			c.Features = append(c.Features, featureSTTStream)
			break
		}
	}
	if h.deps.SessionIndex != nil {
		c.Features = append(c.Features, featureSettingsSync)
	}
	if h.configEditAvailable() {
		c.Features = append(c.Features, featureConfigEdit)
	}
	c.Speech = h.speechSources()
	return c
}

// bearerToken extracts the Bearer credential from a request, or "" if absent.
func bearerToken(r *http.Request) string {
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		return auth[len("Bearer "):]
	}
	return ""
}

// authToken validates a per-device token, returning the device and true, or
// (nil, false). There is no longer a shared master key (#862): every credential
// is a revocable per-device token (or, for pairing only, a single-use key —
// handled separately in ServePair).
func (h *Hub) authToken(token string) (*device, bool) {
	if token == "" {
		return nil, false
	}
	if h.devices != nil {
		if d, ok := h.devices.validToken(token); ok {
			return d, true
		}
	}
	return nil, false
}

// authenticate gates a request on a valid device token, with per-IP failure
// lockout. On success it returns the device and true; on failure it writes the
// HTTP error and returns false. (The active-hub nil check lives in withHub.)
//
// A valid device token is accepted even from a locked bucket (#3078): a bucket
// can be shared (several clients behind one proxy that is not in
// trusted_proxies), and bad logins from one client must not lock out a paired
// device. This gives a locked-out guesser no help: a device token is 256 random
// bits, so the lockout was never what stopped it being guessed; it throttles
// noise. A locked bucket still answers every bad or missing token with 429
// without counting it, and a valid login does not unlock the bucket for the
// others in it. Pairing keys are short, so ServePair keeps the strict lockout.
func (h *Hub) authenticate(w http.ResponseWriter, r *http.Request) (*device, bool) {
	ip := h.remoteIP(r)
	blocked := h.authLim.blocked(ip)
	token := bearerToken(r)
	d, ok := h.authToken(token)
	switch {
	case ok:
		if !blocked {
			h.authLim.reset(ip)
		}
		return d, true
	case blocked:
		http.Error(w, "too many auth failures", http.StatusTooManyRequests)
	case token == "":
		http.Error(w, "authentication required", http.StatusUnauthorized)
	default:
		h.authLim.fail(ip)
		http.Error(w, "invalid credentials", http.StatusForbidden)
	}
	return nil, false
}

// ServePair handles POST /app/pair: a single-use, short-TTL pairing key (minted
// by the /android wizard or `foci` CLI, held in memory) is exchanged for a
// long-lived revocable per-device token. The pairing key is consumed on use.
func (h *Hub) ServePair(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ip := h.remoteIP(r)
	if h.authLim.blocked(ip) {
		http.Error(w, "too many auth failures", http.StatusTooManyRequests)
		return
	}
	if !h.pairKeys.consume(bearerToken(r)) {
		h.authLim.fail(ip)
		http.Error(w, "invalid or expired pairing key", http.StatusForbidden)
		return
	}
	h.authLim.reset(ip)
	var req struct {
		DeviceID  string `json:"deviceId"`
		Label     string `json:"label"`
		PushToken string `json:"pushToken"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil || req.DeviceID == "" {
		http.Error(w, "bad pairing request", http.StatusBadRequest)
		return
	}
	if h.allowedDevices != nil && !h.allowedDevices[req.DeviceID] {
		appLog.Warnf("pairing rejected: device %q not in allowed_devices", req.DeviceID)
		http.Error(w, "device not allowed", http.StatusForbidden)
		return
	}
	d := h.devices.pair(req.DeviceID, req.Label)
	if req.PushToken != "" {
		h.tokens.set(req.DeviceID, req.PushToken)
	}
	appLog.Infof("paired device %q (label %q)", req.DeviceID, req.Label)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"deviceToken": d.Token, "label": d.Label})
}

// ServeDevices handles GET /app/devices: any paired device (its own token)
// lists the paired devices (tokens omitted). #862: management no longer needs a
// master key — a device manages from the token it already holds.
func (h *Hub) ServeDevices(w http.ResponseWriter, r *http.Request) {
	dev, ok := h.authenticate(w, r)
	if !ok {
		return
	}
	appLog.Debugf("devices list: device=%s", dev.DeviceID)
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(h.devices.list())
}

// ServeRevoke handles POST /app/pair/revoke: any paired device (its own token)
// revokes a device's token and closes its live socket(s) with 4403. A device
// may revoke itself or any other paired device (#862).
func (h *Hub) ServeRevoke(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.authenticate(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		DeviceID string `json:"deviceId"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil || req.DeviceID == "" {
		http.Error(w, "bad revoke request", http.StatusBadRequest)
		return
	}
	if _, ok := h.devices.revoke(req.DeviceID); !ok {
		http.Error(w, "device not found", http.StatusNotFound)
		return
	}
	h.tokens.forget(req.DeviceID)
	h.closeDeviceSockets(req.DeviceID)
	appLog.Infof("revoked device %q (by device=%s)", req.DeviceID, actor.DeviceID)
	w.WriteHeader(http.StatusNoContent)
}

// ServePushRegister handles POST /app/push/register: a device refreshes its FCM
// registration token out-of-band (wire §6). The OS can rotate the token while
// the app is offline, so relying on the next ClientHello is not enough — this
// lets the app push the new token immediately. Authenticated as any valid
// credential (master or device token).
func (h *Hub) ServePushRegister(w http.ResponseWriter, r *http.Request) {
	d, ok := h.authenticate(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		DeviceID  string `json:"deviceId"`
		PushToken string `json:"pushToken"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil || req.PushToken == "" {
		http.Error(w, "bad push register request", http.StatusBadRequest)
		return
	}
	// A device token authenticates as itself; prefer its authoritative id.
	deviceID := req.DeviceID
	if d != nil {
		deviceID = d.DeviceID
	}
	if deviceID == "" {
		http.Error(w, "deviceId required", http.StatusBadRequest)
		return
	}
	h.tokens.set(deviceID, req.PushToken)
	w.WriteHeader(http.StatusNoContent)
}

// ServeHistory handles GET /app/history?conversationId=<id>: restart
// reconciliation (wire §9). The server's replay buffers are in-memory, so after
// a restart they are gone and a reconnect's resume points cannot be replayed.
// This returns the conversation's current server-side seq high-water (0 after a
// restart) so the offline-first client can detect the reset — if its locally
// rendered seq exceeds what the server reports, the server restarted and the
// app's Room DB is authoritative. Full message bodies live in the app's local
// store by design; this endpoint carries reconciliation state, not content.
func (h *Hub) ServeHistory(w http.ResponseWriter, r *http.Request) {
	dev, ok := h.authenticate(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	convID := r.URL.Query().Get("conversationId")
	if convID == "" {
		http.Error(w, "conversationId required", http.StatusBadRequest)
		return
	}
	appLog.Debugf("history GET: device=%s conv=%s", dev.DeviceID, convID)
	resp := map[string]any{"conversationId": convID, "lastSeq": int64(0), "present": false}
	if b := h.convForReliability(convID); b != nil {
		b.mu.Lock()
		resp["lastSeq"] = b.seq
		resp["present"] = true
		resp["agentId"] = b.agent()
		resp["sessionKey"] = b.key()
		b.mu.Unlock()
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// ServeReplay handles GET /app/replay?conversationId=<id>&fromSeq=<n>&limit=<n>:
// the content-bearing backfill path (wire §9). It returns the durably-stored
// frames with seq > fromSeq, in seq order, as their verbatim encoded wires — the
// app decodes and renders them exactly as live frames (idempotent: its inbound
// tracker dedups by seq). This is what closes the gap reconnect replay cannot
// when the in-memory buffer was trimmed or wiped by a restart. `more` is true
// when the page hit the limit, signalling the client to page again from the last
// returned seq. Distinct from /app/history (which carries reconciliation state,
// not content).
func (h *Hub) ServeReplay(w http.ResponseWriter, r *http.Request) {
	dev, ok := h.authenticate(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	convID := r.URL.Query().Get("conversationId")
	if convID == "" {
		http.Error(w, "conversationId required", http.StatusBadRequest)
		return
	}
	fromSeq, _ := strconv.ParseInt(r.URL.Query().Get("fromSeq"), 10, 64)
	limit := maxReplayPage
	if v, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && v > 0 && v < maxReplayPage {
		limit = v
	}

	frames := h.frames.Range(convID, fromSeq, limit)
	appLog.Debugf("replay GET: device=%s conv=%s fromSeq=%d returned=%d more=%v", dev.DeviceID, convID, fromSeq, len(frames), len(frames) == limit)
	// Same closed-ask substitution as the reconnect replayTo path (see there).
	orphaned := h.frames.OrphanedResolvedAsks(convID)
	out := make([]map[string]any, 0, len(frames))
	for _, f := range frames {
		out = append(out, map[string]any{"seq": f.seq, "wire": substituteResolvedAsk(f.wire, orphaned)})
	}
	resp := map[string]any{
		"conversationId": convID,
		"fromSeq":        fromSeq,
		"frames":         out,
		"more":           len(frames) == limit,
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// sttCredentialResponse is the GET /app/stt wire shape (#2315): everything the
// app needs to call its agent's STT provider directly.
type sttCredentialResponse struct {
	Endpoint   string `json:"endpoint"`
	Model      string `json:"model"`
	APIKey     string `json:"apiKey"`
	Format     string `json:"format"`
	FileField  string `json:"fileField"`
	ModelField string `json:"modelField"`
}

// ServeSTT handles GET /app/stt?agentId=<id> (#2315, server half of #1151):
// hands a paired device the STT credential of its agent so a preview-the-text
// voice note is transcribed directly at the provider instead of round-tripping
// the audio through the server. The values come from the same provider
// conn.stt transcribes through — live resolution included — so the client and
// the server can never disagree on endpoint, model or key; the key is the one
// the server itself resolved at startup. Authenticated exactly like
// ServeHistory (a revoked device token is refused); the server-side voice path
// (Hub.transcribeVoice) is unchanged and remains the client's fallback.
func (h *Hub) ServeSTT(w http.ResponseWriter, r *http.Request) {
	dev, ok := h.authenticate(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	agentID := r.URL.Query().Get("agentId")
	if agentID == "" {
		http.Error(w, "agentId required", http.StatusBadRequest)
		return
	}
	conn := h.PrimaryBot(agentID)
	if conn == nil {
		http.Error(w, "unknown agent", http.StatusNotFound)
		return
	}
	cred, ok := voice.CredentialOf(conn.stt)
	if !ok {
		// One body for every "cannot issue" case: no provider, a live
		// resolution that currently has none, or a provider with no
		// direct-call shape.
		http.Error(w, "no speech-to-text configured for this agent", http.StatusNotFound)
		return
	}
	appLog.Infof("stt credential issued: device=%s agent=%s", dev.DeviceID, agentID)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(sttCredentialResponse{ //nolint:gosec // G117: this endpoint hands the STT key to an authenticated device by design
		Endpoint:   cred.Endpoint,
		Model:      cred.Model,
		APIKey:     cred.APIKey,
		Format:     cred.Format,
		FileField:  cred.FileField,
		ModelField: cred.ModelField,
	})
}

// closeDeviceSockets force-closes every live socket for a deviceID with 4403.
func (h *Hub) closeDeviceSockets(deviceID string) {
	h.mu.RLock()
	var victims []*wsClient
	for c := range h.clients {
		c.mu.Lock()
		dev := c.deviceID
		c.mu.Unlock()
		if dev == deviceID {
			victims = append(victims, c)
		}
	}
	h.mu.RUnlock()
	for _, c := range victims {
		c.closeWithCode(fap.CloseForbidden, "device revoked")
	}
}

// evictOtherDeviceSockets closes any OTHER live socket carrying the same
// deviceID as keep, using close code 4409 (wire §9: "on a second socket for the
// same device, close the older with 4409"). A phone that reconnects while its
// previous socket is still half-open (pre-pong-timeout) would otherwise leave
// two sockets attached to the same conversation bindings, double-delivering
// frames and breaking the exactly-once-render guarantee the reliability layer
// exists for. deviceID=="" (un-helloed socket) evicts nothing.
func (h *Hub) evictOtherDeviceSockets(keep *wsClient, deviceID string) {
	if deviceID == "" {
		return
	}
	h.mu.RLock()
	var victims []*wsClient
	for c := range h.clients {
		if c == keep {
			continue
		}
		c.mu.Lock()
		dev := c.deviceID
		c.mu.Unlock()
		if dev == deviceID {
			victims = append(victims, c)
		}
	}
	h.mu.RUnlock()
	for _, c := range victims {
		appLog.Infof("evicting older socket for device (replaced by new connection)")
		c.closeWithCode(fap.CloseReplaced, "replaced by newer connection")
	}
}

// setupAgent registers an agent's connection and starts its inbox. Returns nil
// if the handler is not an *agent.Agent (the app provider only serves the
// in-process agent core).
func (h *Hub) setupAgent(params platform.AgentConnectionParams) *appConn {
	ag, ok := params.Handler.(*agent.Agent)
	if !ok || ag == nil {
		return nil
	}
	conn := &appConn{hub: h, agentID: params.AgentID, agentRef: ag, headerState: &interactiveHeaderState{pending: make(map[string]string)}}
	// Route a batched ask answer into this agent's ask layer when a restart dropped
	// the hub's in-memory registration (#1473, fix B). Reads ag.AskRouter lazily —
	// it may be wired after setupAgent — so this is safe to capture now.
	conn.routeBatchAnswer = func(promptID string, answers []string) bool {
		if ag.AskRouter != nil && ag.AskRouter.HandleBatchByPrompt != nil {
			return ag.AskRouter.HandleBatchByPrompt(promptID, answers)
		}
		return false
	}
	conn.routeLateAnswer = func(la tools.LateAnswer) bool {
		if ag.AskRouter != nil && ag.AskRouter.DeliverLateAnswer != nil {
			return ag.AskRouter.DeliverLateAnswer(la)
		}
		return false
	}
	if reg, ok := params.Commands.(*command.Registry); ok {
		conn.commands = reg
	}
	if cc, ok := params.CommandContext.(command.CommandContext); ok {
		conn.cmdCtx = cc
	}
	conn.stt = params.STT
	conn.sttStream = params.STTStream
	conn.tts = params.TTS
	conn.toolCallConfig = liveToolCallConfig(params.ResolvedLive)
	conn.displayOverride = params.DisplayOverrideFn
	conn.redact = func(s string) string {
		if ag.Redact != nil {
			return ag.Redact(s)
		}
		return s
	}

	h.agentCfgs.Store(params.AgentID, params.AgentConfig)
	h.mu.Lock()
	if !slices.Contains(h.agentOrder, params.AgentID) {
		h.agentOrder = append(h.agentOrder, params.AgentID)
	}
	h.agents[params.AgentID] = conn
	h.mu.Unlock()

	// Re-link persisted out-of-band wizard sessions to the wizards the command
	// Registry restored at startup, so a server restart doesn't strand an app
	// mid-wizard (wizard.go).
	h.restoreWizardSessions(conn, params.AgentID)

	// App is interactive (like telegram): steer dispatch follows the
	// agent's behavior config (steer_mode), mirroring telegram/discord.
	ag.SetInboxSteerMode(params.Resolved.Behavior.SteerMode) // static-cfg:ignore: fallback, LiveConfigFn takes over via the steerMode() getter (bucket D)
	ag.StartInbox(h.deps.Ctx)
	return conn
}

// --- platform.ConnectionSource[*appConn] ---

func (h *Hub) PrimaryBot(agentID string) *appConn {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.agents[agentID]
}

// BotForSession returns a view of the agent's connection pinned to sessionKey.
// The stored per-agent instance is unbound (bound==""); this mints a shallow
// copy with bound set so session-blind sends (SendText/SendNotification/media)
// route to the right socket without a mutable shared "default session". The
// copy is a transient throwaway — nobody stores it — and is copy-safe now that
// appConn carries no mutex.
func (h *Hub) BotForSession(sessionKey string) *appConn {
	// A cross-agent spawn's session is in no conversation of the agent it
	// runs as (#2662): binding one would open a chat in that agent's list.
	if sessionKey == "" || session.IsCrossAgentSpawnKey(sessionKey) {
		return nil
	}
	base := h.PrimaryBot(session.AgentIDFromKey(sessionKey))
	if base == nil {
		return nil
	}
	view := *base
	view.bound = sessionKey
	return &view
}

func (h *Hub) BotForSessionOrPrimary(sessionKey, agentID string) *appConn {
	if c := h.BotForSession(sessionKey); c != nil {
		return c
	}
	return h.PrimaryBot(agentID)
}

func (h *Hub) AcquireFacet(string) (*appConn, bool) { return nil, false } // facets: later slice
func (h *Hub) HasFacet(string) bool                 { return false }

// StartAll rebuilds bindings for every conversation at startup so an
// unsolicited message (cron/keepalive/reflection) lands correctly BEFORE the app
// reconnects — closing the post-restart window where bindingForSession would
// otherwise return nil and the send would drop. The restore set is the union of
// two durable sources: every conv with a visible frame and a known agent in the
// frame store, plus every persisted conv_id row (a conversation registered at
// binding creation but without a durable frame yet — created and maybe starred,
// never used — must survive restarts too). Archived convs are included (archive
// is a reversible flag, not a frame purge); their archived state is surfaced via
// the roster. ensureBinding with a nil client creates the socketless durable
// binding; the real socket re-attaches on the app's next hello/resume
// (#app-binding-restore).
//
// It also starts the auto-close sweep, deferred so it runs after the rebuild
// above on every return path: the sweep judges open chats by their bindings'
// last-activity stamps, and those are what the rebuild rehydrates. Test hubs
// with no gateway context start no loop (startAutoCloseSweep). The waiting
// sweep, the hub lock watchdog (#3171) and the usage recheck (#3267) start the
// same way.
func (h *Hub) StartAll(context.Context) {
	defer h.startAutoCloseSweep()
	defer h.startWaitingSweep()
	defer h.startLockWatchdog()
	defer h.startUsageRecheck()
	// Aged-checkbox sweep (#1360): documents not updated for the resolved
	// retention age ([platforms.app].checkbox_retention; zero = the code
	// default) go at hub start (the spec's allowed cadence). Before the
	// frames early return on purpose — the two stores open independently, and
	// a hub whose frame store failed still sheds stale checkbox documents.
	// No-op with no checkbox store.
	retention := h.checkboxRetention
	if retention <= 0 {
		retention = defaultCheckboxRetention
	}
	if n := h.checkboxes.removeOlderThan(time.Now().Add(-retention).UnixMilli()); n > 0 {
		appLog.Infof("checkbox store: swept %d document(s) not updated for %s", n, retention)
	}
	if h.frames == nil {
		return
	}
	convs := h.frames.RestorableConvs()
	seen := make(map[string]struct{}, len(convs))
	for _, c := range convs {
		h.ensureBinding(nil, c.agentID, c.convID)
		seen[c.convID] = struct{}{}
	}
	restored := len(convs)
	if idx := h.deps.SessionIndex; idx != nil {
		refs, err := idx.ConvRefs("app")
		if err != nil {
			appLog.Errorf("startup restore: conv_id rows: %v", err)
		}
		for _, r := range refs {
			if _, ok := seen[r.ConvID]; ok {
				continue
			}
			h.ensureBinding(nil, r.AgentID, r.ConvID)
			restored++
		}
	}
	if restored > 0 {
		appLog.Infof("restored %d binding(s) from durable store at startup", restored)
	}
	h.closeOrphanedShellRuns()
	// One-time: resolve asks stored before durable resolution tracking existed,
	// so a freshly-paired device doesn't replay them as fresh (#981).
	if h.frames.NeedsLegacyAskSweep() {
		legacy := h.frames.LegacyOpenAsks()
		for _, a := range legacy {
			h.ensureBinding(nil, a.agentID, a.convID).
				send(fap.InteractiveEdit{ConversationID: a.convID, PromptID: a.promptID, Text: a.text})
		}
		h.frames.MarkLegacyAsksSwept()
		if len(legacy) > 0 {
			appLog.Infof("swept %d legacy open ask(s) into resolved on startup", len(legacy))
		}
	}
}
func (h *Hub) Wait() {}

// StartAgent implements platform.AgentStarter for an agent hot-added after
// StartAll (#963). The app connection needs no start of its own (setupAgent
// registered it and started its inbox); connected devices learn of the new
// agent from a roster push, without reconnecting.
func (h *Hub) StartAgent(context.Context, string) {
	h.pushRosterAll()
}

// StopAgent implements platform.AgentStopper for the live stop of one agent
// (#2787): the hub forgets the agent's connection and its roster entry, and
// connected devices get a roster without it. Its conversation bindings stay:
// they are durable conversation state, which a live rename re-points to the
// new id (RenameAgent). A message the user sends to one of them meanwhile
// finds no connection and is answered with an error frame, as for any agent
// that is not running.
func (h *Hub) StopAgent(agentID string) {
	h.mu.Lock()
	delete(h.agents, agentID)
	if i := slices.Index(h.agentOrder, agentID); i >= 0 {
		h.agentOrder = slices.Delete(h.agentOrder, i, i+1)
		if h.stoppedSlot == nil {
			h.stoppedSlot = make(map[string]int)
		}
		h.stoppedSlot[agentID] = i
	}
	h.mu.Unlock()
	h.agentCfgs.Delete(agentID)
	h.pushRosterAll()
}

// RenameAgent implements platform.AgentRenamer (#2787): every conversation
// binding of agent old now belongs to agent new, under its rewritten session
// key, with its live sockets, replay buffer and sequence kept, so an open
// chat carries on without the device reconnecting. The new id takes the
// stopped agent's place in the order. Call it while neither agent runs:
// after old's StopAgent, before new's setupAgent.
func (h *Hub) RenameAgent(old, new string, rewriteKey func(string) string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, b := range h.convs {
		b.mu.Lock()
		if b.agent() == old {
			oldKey := b.key()
			b.setIdent(new, rewriteKey(oldKey))
			if h.bySession[oldKey] == b {
				delete(h.bySession, oldKey)
			}
			h.bySession[b.key()] = b
			n++
		}
		b.mu.Unlock()
	}
	if i, ok := h.stoppedSlot[old]; ok {
		delete(h.stoppedSlot, old)
		if !slices.Contains(h.agentOrder, new) {
			h.agentOrder = slices.Insert(h.agentOrder, min(i, len(h.agentOrder)), new)
		}
	}
	appLog.Infof("agent rename %s → %s: %d conversation binding(s) re-pointed", old, new, n)
}

// Close shuts every live socket.
func (h *Hub) Close() error {
	h.mu.Lock()
	clients := make([]*wsClient, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
	}
	h.mu.Unlock()
	for _, c := range clients {
		// Hub.Close runs only on graceful shutdown (the deploy/restart path: a
		// crash or kill -9 skips the main defer that leads here). Close with
		// 1012 ServerRestart so app clients can distinguish a deliberate bounce
		// from a network drop and use the fast restart-reconnect regime (wait
		// 5s, then retry every 1s for ~30s) instead of generic exponential
		// backoff (#900).
		c.closeWithCode(fap.CloseServerRestart, "server restarting")
	}
	// Drain + flush the durable replay store so a graceful shutdown (the deploy
	// path) persists every in-flight frame before exit.
	h.frames.Close()
	h.checkboxes.Close()
	h.lockScreen.stop()
	return nil
}

// ConnCount returns the number of live app sockets. The goroutine monitor uses
// it to budget its threshold dynamically: each socket runs a writePump
// goroutine plus its accept goroutine (readPump runs inline), and spawns
// transient per-turn goroutines, none of which the static startup formula can
// know — phones connect and disconnect freely.
func (h *Hub) ConnCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.clients)
}

// defaultAgentID returns the first-registered agent — the binding target for a
// socket that has not explicitly opened a conversation for a named agent.
func (h *Hub) defaultAgentID() string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if len(h.agentOrder) > 0 {
		return h.agentOrder[0]
	}
	return ""
}

func (h *Hub) agentRoster() []fap.AgentInfo {
	roster, _ := h.agentRosterUsage()
	return roster
}

// agentRosterUsage is agentRoster plus the per-agent usage it carries
// (#3151), for pushHelloAll's record of what every socket was last sent. Its
// palette pointers use each conversation's last computed palette.
func (h *Hub) agentRosterUsage() ([]fap.AgentInfo, map[string]*fap.AgentUsage) {
	return h.buildRoster(false)
}

// buildRoster builds the roster. freshPalettes recomputes every live
// conversation's palette for its pointer (#3403); otherwise the last computed
// one is used, and only a conversation never computed is computed.
func (h *Hub) buildRoster(freshPalettes bool) ([]fap.AgentInfo, map[string]*fap.AgentUsage) {
	// h.mu is held only to copy the hub's maps (#3170). Every value that comes
	// from an agent, a backend or a store (usage, wake lists, the waiting
	// value, cache expiry, the command palette, chat metadata) is read after
	// it is released: on 18 Nov a build stuck in one such call kept the read
	// lock, a writer queued behind it, and every later reader and new socket
	// blocked. The cost is a staleness window: a conversation bound, renamed
	// or dropped while the build runs is reported as it was at the copy, and
	// the next roster carries the change.
	h.mu.RLock()
	order := append([]string(nil), h.agentOrder...)
	conns := make(map[string]*appConn, len(h.agents))
	for id, c := range h.agents {
		conns[id] = c
	}
	bindings := make([]*convBinding, 0, len(h.convs))
	for _, b := range h.convs {
		bindings = append(bindings, b)
	}
	h.mu.RUnlock()

	// Each agent's allowance (#3151): its source queries the usage history
	// database.
	usage := agentUsageFor(order)
	sort.Strings(order)

	// Per-agent default chat (app platform), resolved through memoDefaultChat
	// (queried at most once per agent per roster build). Marks the matching
	// conversation's IsDefault for the golden pin (#app-default).
	idx := h.deps.SessionIndex
	defaultChatByAgent := make(map[string]int64)

	// Per-agent archived-chat set (app platform), memoised per agent (the
	// memoDefaultChat shape) so each agent's chat_metadata is queried at most
	// once per roster build. Marks matching conversations' Archived flag — the
	// roster is the app's source of truth for archived state (see
	// ConversationInfo.Archived).
	archivedByAgent := make(map[string]map[int64]bool)
	archivedChats := func(agentID string) map[int64]bool {
		if idx == nil {
			return nil
		}
		if v, ok := archivedByAgent[agentID]; ok {
			return v
		}
		v := idx.ArchivedChatsForAgent(agentID, "app")
		archivedByAgent[agentID] = v
		return v
	}

	// Group live conversations by agent (the app's Room DB is the durable source
	// of its full thread list; the roster advertises agents + currently-bound
	// conversations and any the app resumes are re-attached on hello).
	byAgent := make(map[string][]fap.ConversationInfo)
	// Pending wake reminders (#2600), listed live from the store like the
	// cache expiry below, so a reconnect after a restart sees the truth. A
	// depth leaf's conversation carries its own (#2646). Read first: the
	// waiting-on-other value (#3112) needs every conversation's list.
	remindersByConv := make(map[string][]fap.PendingReminder, len(bindings))
	for _, b := range bindings {
		remindersByConv[b.convID] = remindersFor(b.identity())
	}
	waiting := h.rosterWaiting(bindings, conns, remindersByConv)
	// Each live conversation's palette id (#3403), and per agent how many
	// conversations have each: the most common becomes the agent's default.
	convPal := make(map[string]string, len(bindings))
	palCount := make(map[string]map[string]int)
	for _, b := range bindings {
		agentID, sk := b.identity()
		ci := b.info()
		ci.WaitingOnOther = waiting[b.convID]
		ci.Title = h.aliasForChat(agentID, b.chatID)
		// b.cacheExpiryMs is a push-dedup cache (set by setCacheExpiry on a live
		// touch) — it does NOT get rehydrated when ensureBinding rebuilds a
		// binding after a restart, so a session untouched since the last restart
		// would report the same stale value here until its next touch. Recompute
		// live from the agent's durable last_cache_touch instead of trusting the
		// in-memory snapshot: CacheExpiryMs is a cheap indexed SQLite read, and
		// this is the only path that feeds hello/roster snapshots (what a
		// reconnecting client actually sees), so there is nothing to seed at
		// startup for THIS field.
		if conn := conns[agentID]; conn != nil && conn.agentRef != nil {
			ci.CacheExpiryMs = conn.agentRef.CacheExpiryMs(sk, time.Now())
		}
		// The pending wake list read above becomes the push cache too
		// (#2602): the device now holds it.
		rs := remindersByConv[b.convID]
		if len(rs) > 0 {
			ci.Reminders = rs
		}
		b.noteRemindersAdvertised(rs)
		if dc := memoDefaultChat(idx, defaultChatByAgent, agentID); dc != 0 && dc == b.chatID {
			ci.IsDefault = true
		}
		if archivedChats(agentID)[b.chatID] {
			ci.Archived = true
		} else if id := h.rosterPalette(b, freshPalettes); id != "" {
			// An archived conversation has no palette, as pushCommands sends
			// it none: the app falls back to the agent's.
			convPal[b.convID] = id
			if palCount[agentID] == nil {
				palCount[agentID] = make(map[string]int)
			}
			palCount[agentID][id]++
		}
		byAgent[agentID] = append(byAgent[agentID], ci)
	}
	out := make([]fap.AgentInfo, 0, len(order))
	for _, id := range order {
		convs := byAgent[id]
		sort.Slice(convs, func(i, j int) bool { return convs[i].ID < convs[j].ID })
		agentCmds := commandInfos(conns[id])
		defPal := defaultPalette(palCount[id])
		if defPal == "" && agentCmds != nil {
			// No live conversation: the agent-level palette is the default.
			defPal = h.registerPalette(agentCmds)
		}
		for i := range convs {
			if p := convPal[convs[i].ID]; p != defPal {
				convs[i].PaletteID = p
			}
		}
		name, emoji := h.agentDisplay(id)
		avatarURL, avatarVer := h.agentAvatarRef(id)
		out = append(out, fap.AgentInfo{
			ID: id, Name: name, Avatar: emoji,
			AvatarURL: avatarURL, AvatarVer: avatarVer,
			Conversations: convs,
			Commands:      agentCmds,
			PaletteID:     defPal,
			Usage:         usage[id],
		})
	}
	return out, usage
}

// memoDefaultChat resolves an agent's default app chat, memoised in
// defaultChats so the index is queried at most once per agent per pass:
// agentRoster builds one lookup per agent (the golden #app-default pin), and
// the auto-close sweep (#1243) must not turn a one-agent fleet into one query
// per chat. A hub with no SessionIndex has no default chats.
func memoDefaultChat(idx *session.SessionIndex, defaultChats map[string]int64, agentID string) int64 {
	if idx == nil {
		return 0
	}
	if v, ok := defaultChats[agentID]; ok {
		return v
	}
	v := idx.DefaultChatForAgent(agentID, "app")
	defaultChats[agentID] = v
	return v
}

// commandInfos builds the agent-level command palette carried in the roster:
// the commands available to the agent as a whole (command.Available — its
// backend/transport and its default model), with no session in context. The app
// shows it only until a conversation's own Commands frame arrives (#898: it used
// to list every non-hidden command, so a cold-started client offered commands
// the agent could not run). Called with h.mu released (#3170): command
// availability can consult the agent. A Registry's command set is populated
// once at startup and never mutated. Returns nil for a connection with no registry (e.g. bare test agents),
// which JSON-omits the field.
func commandInfos(conn *appConn) []fap.CommandInfo {
	if conn == nil || conn.commands == nil {
		return nil
	}
	return toFAPCommands(conn.commands.VisibleList(context.Background(), command.Request{Source: "app"}, conn.cmdCtx))
}

// toFAPCommands converts registry listings to their wire form.
func toFAPCommands(infos []command.CommandInfo) []fap.CommandInfo {
	var out []fap.CommandInfo
	for _, c := range infos {
		out = append(out, fap.CommandInfo{Name: c.Name, Description: c.Description, Category: c.Category, Aliases: c.Aliases})
	}
	return out
}

// pushCommands sends a per-conversation command palette that reflects the
// session's current state (model capabilities, backend type): only the
// commands command.Available admits for this session.
func (h *Hub) pushCommands(b *convBinding) {
	// An archived conversation is hidden from the roster, so a palette for it
	// can never be displayed — but the frame is still built, sent and DURABLY
	// STORED, which is what made dead branch sessions a standing cost.
	// pushCommandsTo does this check itself, memoised per agent, and calls
	// sendCommands directly so a fan-out is not one DB query per conversation.
	if h.conversationArchived(b) {
		return
	}
	h.sendCommands(b)
}

// sendCommands is pushCommands with the archived check already made.
func (h *Hub) sendCommands(b *convBinding) {
	id, cmds, ok := h.computePalette(b)
	if !ok {
		return
	}

	// Send only on an actual change. The palette is derived from the command
	// registry and the session's capability gating, neither of which moves on a
	// reconnect — so a device that drops and re-attaches 361 times a day (normal
	// wifi power-saving) used to cost 361 identical broadcasts per conversation.
	sum := commandsHash(cmds)
	b.mu.Lock()
	unchanged := b.lastCmdHash == sum
	if !unchanged {
		b.lastCmdHash = sum
	}
	b.mu.Unlock()
	if unchanged {
		return
	}

	h.fanOutPalette(b, id, cmds)
}

// paletteFor derives the conversation's current command palette; false when
// its agent has no command registry.
func (h *Hub) paletteFor(b *convBinding) ([]fap.CommandInfo, bool) {
	conn := h.PrimaryBot(b.agent())
	if conn == nil || conn.commands == nil {
		return nil, false
	}
	ctx := h.deps.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = tools.WithSessionKey(ctx, b.key())
	req := command.Request{SessionKey: b.key(), Source: "app"}
	return toFAPCommands(conn.commands.VisibleList(ctx, req, conn.cmdCtx)), true
}

// commandsHash fingerprints a palette for change detection. Name, description
// and category are every field that reaches the wire, so two palettes with the
// same hash are byte-identical to the client. Order is part of the identity —
// the app renders them in the order given, so a reorder is a real change.
func commandsHash(cmds []fap.CommandInfo) uint64 {
	hsh := fnv.New64a()
	for _, c := range cmds {
		// Length-prefix each field so ("ab","c") and ("a","bc") differ.
		for _, f := range []string{c.Name, c.Description, c.Category} {
			_, _ = fmt.Fprintf(hsh, "%d:%s", len(f), f)
		}
		// Aliases count too (#3370): the app runs their dot forms.
		_, _ = fmt.Fprintf(hsh, "a%d:", len(c.Aliases))
		for _, a := range c.Aliases {
			_, _ = fmt.Fprintf(hsh, "%d:%s", len(a), a)
		}
	}
	return hsh.Sum64()
}

// conversationArchived reports whether this conversation is archived on the app
// platform. Best-effort: with no session index we cannot tell, and treating the
// unknown case as "not archived" preserves delivery rather than silently
// dropping palettes.
func (h *Hub) conversationArchived(b *convBinding) bool {
	idx := h.deps.SessionIndex
	if idx == nil {
		return false
	}
	return idx.ArchivedChatsForAgent(b.agent(), "app")[b.chatID]
}

// pushCommandsAll sends per-conversation command palettes for every live
// conversation (e.g. after a roster MUTATION). Each send is skipped when the
// conversation is archived or its palette is unchanged, so the common case —
// a sweep that changes nothing — costs one archived-set query per agent and no
// frames at all.
func (h *Hub) pushCommandsAll() {
	h.pushCommandsTo(nil)
}

// pushCommandsTo pushes palettes for every live conversation, or — when client
// is non-nil — only those the client is actually attached to.
//
// The distinction is the point: a single socket reconnecting is not a reason to
// rebuild every OTHER conversation's palette. pushRoster serves one device and
// used to call pushCommandsAll, so one phone's wifi blip fanned a ~3.4KB frame
// out across every live conversation (#app-palette-storm).
func (h *Hub) pushCommandsTo(client *wsClient) {
	h.mu.RLock()
	bindings := make([]*convBinding, 0, len(h.convs))
	for _, b := range h.convs {
		bindings = append(bindings, b)
	}
	h.mu.RUnlock()

	// Memoise the per-agent archived set for this sweep, mirroring agentRoster:
	// without it a 150-conversation sweep is 150 chat_metadata queries.
	idx := h.deps.SessionIndex
	archivedByAgent := make(map[string]map[int64]bool)
	archived := func(b *convBinding) bool {
		if idx == nil {
			return false
		}
		set, ok := archivedByAgent[b.agent()]
		if !ok {
			set = idx.ArchivedChatsForAgent(b.agent(), "app")
			archivedByAgent[b.agent()] = set
		}
		return set[b.chatID]
	}

	for _, b := range bindings {
		if client != nil && !b.isAttached(client) {
			continue
		}
		if archived(b) {
			continue
		}
		if client != nil {
			// Palettes are transient (#1064): a device gets one by this push,
			// never by replay, so it is sent to this socket whether or not the
			// palette changed since the last broadcast.
			h.sendCommandsTo(b, client)
			continue
		}
		h.sendCommands(b)
	}
}

// sendCommandsTo sends this conversation's current palette to one socket,
// with no change detection.
func (h *Hub) sendCommandsTo(b *convBinding, client *wsClient) {
	if id, cmds, ok := h.computePalette(b); ok {
		h.sendPaletteTo(b, client, id, cmds)
	}
}

// paletteID names a palette by its content (#3403): equal palettes share an
// id, on every server, so a client may keep definitions across sockets.
func paletteID(cmds []fap.CommandInfo) string {
	return fmt.Sprintf("%016x", commandsHash(cmds))
}

// registerPalette records cmds as a palette definition and returns its id.
func (h *Hub) registerPalette(cmds []fap.CommandInfo) string {
	id := paletteID(cmds)
	h.paletteDefs.LoadOrStore(id, cmds)
	return id
}

// computePalette derives the conversation's palette (paletteFor), records its
// definition and caches its id on the binding.
func (h *Hub) computePalette(b *convBinding) (string, []fap.CommandInfo, bool) {
	cmds, ok := h.paletteFor(b)
	if !ok {
		return "", nil, false
	}
	id := h.registerPalette(cmds)
	b.mu.Lock()
	b.palID = id
	b.mu.Unlock()
	return id, cmds, true
}

// rosterPalette is the conversation's palette id for the roster: recomputed
// when fresh or never computed, else the cached one. "" = no registry.
func (h *Hub) rosterPalette(b *convBinding, fresh bool) string {
	if !fresh {
		b.mu.Lock()
		id := b.palID
		b.mu.Unlock()
		if id != "" {
			return id
		}
	}
	id, _, _ := h.computePalette(b)
	return id
}

// defaultPalette picks an agent's default palette: the id most of its
// conversations have, the smaller id on a tie so the choice is stable. ""
// when it has none.
func defaultPalette(counts map[string]int) string {
	best, bestN := "", 0
	for id, n := range counts {
		if n > bestN || (n == bestN && id < best) {
			best, bestN = id, n
		}
	}
	return best
}

// definePalettes sends client a Palette frame for each id it has not yet
// been sent on this socket (#3403). Only for a paletteRefs client.
func (h *Hub) definePalettes(client *wsClient, ids ...string) {
	for _, id := range ids {
		if id == "" {
			continue
		}
		v, ok := h.paletteDefs.Load(id)
		if !ok {
			continue
		}
		if !client.notePaletteSent(id) {
			continue
		}
		client.sendRaw(fap.Palette{ID: id, Commands: v.([]fap.CommandInfo)})
	}
}

// rosterPaletteIDs lists every palette id a roster points to.
func rosterPaletteIDs(agents []fap.AgentInfo) []string {
	var ids []string
	for _, a := range agents {
		ids = append(ids, a.PaletteID)
		for _, c := range a.Conversations {
			ids = append(ids, c.PaletteID)
		}
	}
	return ids
}

// sendPaletteTo sends one socket the conversation's palette: a definition (if
// new on the socket) and a pointer to a paletteRefs client, the full list to
// any other.
func (h *Hub) sendPaletteTo(b *convBinding, client *wsClient, id string, cmds []fap.CommandInfo) {
	if client.paletteRefs() {
		h.definePalettes(client, id)
		b.sendTransientTo(client, fap.Commands{ConversationID: b.convID, Commands: []fap.CommandInfo{}, PaletteID: id})
		return
	}
	b.sendTransientTo(client, fap.Commands{ConversationID: b.convID, Commands: cmds})
}

// fanOutPalette sends the conversation's palette to every attached socket,
// each in the form it reads (sendPaletteTo). Commands frames are transient
// (#1064): live only, no seq.
func (h *Hub) fanOutPalette(b *convBinding, id string, cmds []fap.CommandInfo) {
	b.mu.Lock()
	targets := make([]*wsClient, 0, len(b.clients))
	for c := range b.clients {
		targets = append(targets, c)
	}
	b.mu.Unlock()
	for _, c := range targets {
		h.sendPaletteTo(b, c, id, cmds)
	}
	b.observeLeaf(fap.Commands{ConversationID: b.convID, Commands: cmds})
}

// agentAvatarPath returns the resolved absolute path to an agent's avatar image
// (config.AgentConfig.Avatar, set at load), or "" if the agent has none.
func (h *Hub) agentAvatarPath(id string) string {
	if a, ok := h.agentConfig(id); ok {
		return a.Avatar
	}
	return ""
}

// agentConfig returns a registered agent's config (set by setupAgent), else
// its row in the startup config.
func (h *Hub) agentConfig(id string) (config.AgentConfig, bool) {
	if v, ok := h.agentCfgs.Load(id); ok {
		return v.(config.AgentConfig), true
	}
	if h.deps.Config == nil {
		return config.AgentConfig{}, false
	}
	for i := range h.deps.Config.Agents {
		if a := h.deps.Config.Agents[i]; a.ID == id {
			return a, true
		}
	}
	return config.AgentConfig{}, false
}

// agentAvatarRef returns the roster fields for an agent's avatar image: the
// fetch path ("/app/avatar/<id>") and a fingerprint (mtime+size) that changes
// when the file changes. Both are "" when the agent has no avatar or the file
// is missing.
func (h *Hub) agentAvatarRef(id string) (url, ver string) {
	p := h.agentAvatarPath(id)
	if p == "" {
		return "", ""
	}
	fi, err := os.Stat(p)
	if err != nil || fi.IsDir() {
		return "", ""
	}
	return "/app/avatar/" + id, fmt.Sprintf("%x-%x", fi.ModTime().UnixNano(), fi.Size())
}

// agentDisplay resolves an agent's human-readable name + emoji avatar from
// config, falling back to the agent ID when no config entry / name is set.
func (h *Hub) agentDisplay(id string) (name, emoji string) {
	name = id
	a, ok := h.agentConfig(id)
	if !ok {
		return name, ""
	}
	if a.Name != "" {
		name = a.Name
	}
	return name, a.Emoji
}

// aliasFor returns the user-set conversation alias persisted in the session index's
// chat_metadata (keyed by the stable app chatID), or "" if none / unavailable.
func (h *Hub) aliasFor(b *convBinding) string {
	return h.aliasForChat(b.agent(), b.chatID)
}

// aliasForChat resolves the conversation alias by agent + chatID (the identity
// fields available in the push path), without requiring a *convBinding.
func (h *Hub) aliasForChat(agentID string, chatID int64) string {
	idx := h.deps.SessionIndex
	if idx == nil {
		return ""
	}
	v, err := idx.GetChatMetadata(agentID, "app", chatID, "alias")
	if err != nil {
		return ""
	}
	return v
}

// adoptSession re-points a conversation at an explicit session key (e.g. a
// named/independent session named in conversation.open), updating the routing
// map and persisting the mapping. The key must belong to the binding's agent.
func (h *Hub) adoptSession(b *convBinding, sessionKey string) {
	if sessionKey == "" {
		return
	}
	// Clients may replay keys stored before the stable-identity migration
	// (with a version segment); normalise rather than adopting a key the
	// store can no longer resolve. Anything else that doesn't parse is
	// refused — a bad adoption would wedge the conversation.
	if stable, isLegacy := session.LegacyKeyToStable(sessionKey); isLegacy {
		appLog.Infof("conversation %s: normalised legacy session key %q → %q", b.convID, sessionKey, stable)
		sessionKey = stable
	}
	if sk, err := session.ParseSessionKey(sessionKey); err != nil || sk.AgentID != b.agent() {
		appLog.Warnf("conversation %s: refusing to adopt session key %q (agent %s): invalid or cross-agent", b.convID, sessionKey, b.agent())
		return
	}
	b.mu.Lock()
	old := b.key()
	b.setIdent(b.agent(), sessionKey)
	b.mu.Unlock()
	h.mu.Lock()
	if h.bySession[old] == b {
		delete(h.bySession, old)
	}
	h.bySession[sessionKey] = b
	h.mu.Unlock()
	if idx := h.deps.SessionIndex; idx != nil {
		_ = idx.SetChatMetadata(b.agent(), "app", b.chatID, "session_key", sessionKey)
	}
}

// mintFacetConversation surfaces a facet branch as a new app conversation: it
// mints a conversation bound to sessionKey, adds it to the shared open-set so the
// tab opens on every device, and pushes the updated roster. Returns the new
// conversation ID. Focus stays device-local — the requesting client foregrounds
// it via the command response's OpenConversationID (a ConversationForeground
// frame sent only to that socket). The open-set append runs under openSetMu with
// the other two open-set writers (see handleConversationOpenSet), so a sweep or
// a device's replace running concurrently can neither lose this tab nor have
// its own newer set overwritten by the mint's stale copy.
//
// A non-empty first.Text is then sent into the new conversation as the user's
// first message, as if typed there (#2780): echoed as a user-role frame and
// enqueued as a turn on sessionKey, so the turn runs in the new chat, not in the
// chat the command came from.
func (h *Hub) mintFacetConversation(agentID, sessionKey string, first command.FirstMessage) (string, error) {
	// Resolve the agent connection before minting, so a first message that
	// cannot be delivered refuses the whole request instead of leaving a new,
	// empty chat behind.
	var conn *appConn
	if first.Text != "" {
		conn = h.PrimaryBot(agentID)
		if conn == nil || conn.agentRef == nil {
			return "", fmt.Errorf("no app connection for agent %s to send the first message on", agentID)
		}
	}
	b, err := h.mintSessionConversation(agentID, sessionKey, "")
	if err != nil {
		return "", fmt.Errorf("facet %w", err)
	}
	if conn != nil {
		h.sendFirstMessage(conn, b, first)
	}
	return b.convID, nil
}

// mintSessionConversation mints a new conversation bound to sessionKey, adds
// it to the shared open-set so the tab opens on every device, and pushes the
// updated roster. A non-empty title is saved as the chat's name before the
// roster goes out, so every device shows it from the start; it counts as a
// name set on purpose, which the automatic chat name never replaces. A title
// another chat already holds is logged and left off (the chat still opens). It is the shared mint of /facet (mintFacetConversation) and
// a new named session from foci send (openSessionConversation). The open-set
// append runs under openSetMu with the other open-set writers (see
// handleConversationOpenSet), so a sweep or a device's replace running
// concurrently can neither lose this tab nor have its own newer set
// overwritten by the mint's stale copy. Focus stays device-local: nothing
// here foregrounds the tab.
func (h *Hub) mintSessionConversation(agentID, sessionKey, title string) (*convBinding, error) {
	b := h.ensureBinding(nil, agentID, fap.NewULID())
	h.adoptSession(b, sessionKey)
	b.mu.Lock()
	adopted := b.key()
	b.mu.Unlock()
	if adopted != sessionKey {
		return nil, fmt.Errorf("conversation %s: session key %q refused", b.convID, sessionKey)
	}
	if idx := h.deps.SessionIndex; idx != nil && title != "" {
		if err := idx.SetChatAliasUnique(agentID, "app", b.chatID, title); err != nil {
			appLog.Warnf("conversation %s: name %q not saved: %v", b.convID, title, err)
		}
	}

	h.openSetMu.Lock()
	ids := h.loadOpenChats()
	present := false
	for _, id := range ids {
		if id == b.convID {
			present = true
			break
		}
	}
	if !present {
		ids = append(ids, b.convID)
		h.storeOpenChats(ids)
		// sender=nil: this mint is server-initiated, so there is no
		// originating device to exclude — every client must learn the new tab.
		h.broadcastExcept(nil, fap.ConversationOpenSync{ConversationIDs: ids})
	}
	h.openSetMu.Unlock()
	h.pushRosterAll()
	return b, nil
}

// openSessionConversation gives sessionKey a conversation in the app, as if
// the user had opened a chat on it (#3097): a session that already has one
// keeps it (created=false), else a new one is minted and opened on every
// device. A named session's chat is titled with its name (the key's ID after
// "i"), so `foci send -s 'Tax 2026 Q&A'` opens a chat called that. It refuses
// an agent with no app connection, since there is nothing to show the chat on. sessionChatMu makes the check and the mint one step,
// so two concurrent sends to the same new name mint one chat, not two.
func (h *Hub) openSessionConversation(agentID, sessionKey string) (convID string, created bool, err error) {
	if h.PrimaryBot(agentID) == nil {
		return "", false, fmt.Errorf("agent %s has no app connection", agentID)
	}
	h.sessionChatMu.Lock()
	defer h.sessionChatMu.Unlock()
	if b := h.bindingForSession(sessionKey); b != nil {
		return b.convID, false, nil
	}
	title := ""
	if sk, perr := session.ParseSessionKey(sessionKey); perr == nil && sk.Type == 'i' && sk.ChildType == 0 {
		title = sk.ID
	}
	b, err := h.mintSessionConversation(agentID, sessionKey, title)
	if err != nil {
		return "", false, err
	}
	appLog.Infof("opened conversation %s for new session %s (agent %s)", b.convID, sessionKey, agentID)
	return b.convID, true, nil
}

// sendFirstMessage delivers first.Text into the freshly minted conversation b
// the way routeUserTurn delivers a typed message: a durable user-role echo (so
// every device shows it as the user's message), a user-activity stamp, and a
// turn enqueued on b's session with conn as its driver.
//
// The echo shows first.DisplayText(): a quote's whole source message above the
// text (#3359). The turn gets first.Text alone; the source is display only.
func (h *Hub) sendFirstMessage(conn *appConn, b *convBinding, first command.FirstMessage) {
	msgID := fap.NewULID()
	shown := first.DisplayText()
	b.send(fap.ServerMessage{ConversationID: b.convID, MessageID: msgID, Role: "user", Text: shown, RunnableWords: conn.runnableWordsIn(shown)})
	if conn.OnUserMessage != nil {
		conn.OnUserMessage()
	}
	accepted := conn.agentRef.Enqueue(agent.Envelope{
		SessionKey: b.key(),
		Text:       first.Text,
		UserID:     first.UserID,
		ChatID:     b.chatID,
		ReceivedAt: time.Now(),
		Original:   b.convID,
		Driver:     conn,
		Ref:        delegator.InputRef{ConversationID: b.convID, MessageID: msgID},
	})
	if !accepted {
		appLog.Warnf("conversation %s: first message refused by the agent inbox (session %s)", b.convID, b.key())
		b.send(fap.ServerMessage{ConversationID: b.convID, MessageID: fap.NewULID(), Role: "system",
			Text: "⚠️ The first message was not delivered to the agent. Send it again here."})
	}
}

// --- session-key + binding bookkeeping ---

// chatIDForConv maps a (string) conversationId to a stable positive int64
// chat ID, so reconnects with the same conversationId resolve to the same
// foci session. The derivation lives in chatmeta.StableChatID (shared with
// the Slack transport); pinned by TestChatIDForConv_PinnedValues.
func chatIDForConv(convID string) int64 {
	return chatmeta.StableChatID(convID)
}

// sessionKeyForChat resolves the foci session key for an (agent, chatID).
// Chat session keys are deterministic (agent/c<chatID>); a persisted
// "session_key" row overrides that when the conversation adopted an explicit
// session — e.g. a named/independent session via conversation.open (see
// adoptSession). The platform-ownership row is registered either way so
// outbound routing (SessionIndex.PlatformForChat) can find the app.
func (h *Hub) sessionKeyForChat(agentID string, chatID int64) string {
	idx := h.deps.SessionIndex
	if idx != nil {
		if v, err := idx.GetChatMetadata(agentID, "app", chatID, "session_key"); err == nil && v != "" {
			return v
		}
		// registered='true' is the universal "real user-facing chat" signal
		// (telegram/discord write it via chatmeta.Resolver.RegisterChat). It's
		// what default-session routing filters on, so an app conversation is
		// treated as a routable chat rather than incidental metadata.
		_ = idx.SetChatMetadata(agentID, "app", chatID, "registered", "true")
	}
	return session.NewChatSessionKey(agentID, chatID)
}

// ensureBinding resolves the durable conversation state for (agent, convID),
// (re)attaching it to the calling socket. The state is keyed by conversationId
// and outlives sockets, so a reconnect resumes the same seq stream + replay
// buffer rather than starting fresh. A binding this call CREATES with no calling
// socket (client == nil, a server-side mint) is attached to every connected
// socket instead (#3051). With no calling socket, an EXISTING binding is
// returned as it is: a server-side lookup (a pre-restart ask's durable
// fallback, a default-chat or depth-leaf re-resolve) must never detach the
// devices already attached to it (#3052).
func (h *Hub) ensureBinding(client *wsClient, agentID, convID string) *convBinding {
	h.mu.RLock()
	b := h.convs[convID]
	h.mu.RUnlock()
	if b != nil {
		if client != nil {
			b.attach(client)
		}
		return b
	}

	// New conversation: resolve its session key (may touch SessionIndex) outside
	// the hub lock, then publish — re-checking under the lock to lose a race
	// gracefully.
	chatID := chatIDForConv(convID)
	sk := h.sessionKeyForChat(agentID, chatID)
	if idx := h.deps.SessionIndex; idx != nil {
		// Persist the hash preimage: this row is what makes the conversation
		// durable before its first frame (StartAll restores from it) and the
		// default-chat pin resolvable when the binding isn't live
		// (defaultChatBinding reverses the one-way chatID hash through it).
		_ = idx.SetChatMetadata(agentID, "app", chatID, "conv_id", convID)
	}

	h.mu.Lock()
	if existing := h.convs[convID]; existing != nil {
		h.mu.Unlock()
		if client != nil {
			existing.attach(client)
		}
		return existing
	}
	b = &convBinding{convID: convID, chatID: chatID, replayDepth: h.replayDepth, replayTTL: h.replayTTL, store: h.frames, seq: h.frames.MaxSeq(convID), seen: make(map[string]struct{}), notifyOffline: h.pushNotify, notifySystem: h.notifySystemMessages, onMessageStored: h.chatMessageStored, onActivityChange: h.refreshWaiting}
	// The hello snapshot of meta and the prompt suggestion survives a restart
	// (#1064): those frames are transient, so no replay carries them.
	b.snapMeta, b.snapSuggestion = h.frames.ConvSnapshot(convID)
	b.setIdent(agentID, sk)
	if preview, sentMs, ok := h.frames.LastVisible(convID); ok {
		b.lastPreview = preview
		b.lastActMs = sentMs
	}
	// Rehydrate the app's last-advertised caps so a binding rebuilt after a
	// restart (before the app reconnects) still resolves capability checks.
	if idx := h.deps.SessionIndex; idx != nil {
		if v, err := idx.GetChatMetadata(agentID, "app", chatID, "features"); err == nil && v != "" {
			b.features = featureSet(strings.Split(v, ","))
		}
		if v, err := idx.GetChatMetadata(agentID, "app", chatID, chatMetaDepthRoot); err == nil {
			b.depthRoot = v
		}
	}
	h.convs[convID] = b
	h.bySession[sk] = b
	h.mu.Unlock()

	if client == nil {
		// A binding created server-side (a /facet mint, a session-blind send
		// minting a chat, a resurrected default chat) joins every connected
		// socket, as a hello's attachUnresumed would have had it existed then.
		// Nothing else attaches it: a device mirrors the openSync without
		// sending its own open-set back, and has sent nothing in the new chat,
		// so its first reply would reach no live socket (#3051). At startup no
		// socket is connected, so a restore attaches nothing.
		h.attachConnected(b)
		return b
	}
	b.attach(client)
	return b
}

// resumeConversations replays the buffered frames a client has not yet acked
// (seq > ack) for each durable conversation named in its hello's resume points,
// restoring the live stream after a reconnect, and then attaches the socket to
// EVERY live binding (attachUnresumed) so live fan-out does not depend on the
// resume list at all.
//
// The two used to be one loop, and separating them is the point (#1737). The hello
// is size-bounded — an unbounded resume list is what black-holed the handshake on a
// reduced-MTU path — so the client now sends only the open tabs plus the most
// recent. Attachment must NOT shrink with it: a conversation the client did not
// name still has to deliver its next message live, or it silently stops badging as
// unread until the next reconnect (the #1834 shape: previews and pushes update, the
// chat does not). Replay is the half that genuinely needs the client's ack, and the
// half the client can recover without — it backfills over GET /app/replay when the
// roster shows the server ahead of its local high-water.
func (h *Hub) resumeConversations(client *wsClient, points []fap.ResumePoint) {
	// Memoise the per-agent archived set for this resume, mirroring
	// pushCommandsTo: without it a 169-point hello is 169 chat_metadata queries.
	idx := h.deps.SessionIndex
	archivedByAgent := make(map[string]map[int64]bool)
	archived := func(b *convBinding) bool {
		if idx == nil {
			return false
		}
		set, ok := archivedByAgent[b.agent()]
		if !ok {
			set = idx.ArchivedChatsForAgent(b.agent(), "app")
			archivedByAgent[b.agent()] = set
		}
		return set[b.chatID]
	}

	replayed, skipped, truncated := 0, 0, 0
	for _, rp := range points {
		h.mu.RLock()
		b := h.convs[rp.ConversationID]
		h.mu.RUnlock()
		if b == nil {
			appLog.Debugf("resume: conv=%s ack=%d — no binding, skipped", rp.ConversationID, rp.Ack)
			continue
		}
		b.attach(client)
		// Seed this client's acked high-water from its resume point so a pure
		// reader (which never sends a frame, hence never hits ackInbound) doesn't
		// pin the trim floor at 0 forever (#4).
		b.seedClientAck(client, rp.Ack)
		// An archived conversation is hidden from the roster, so replaying its
		// backlog produces frames the app cannot display. It is not free: each
		// replayTo pushes up to maxResumeStoreReplay frames into a sendBuffer-slot
		// queue, and a hello carrying every conversation the device has ever seen
		// overflows that queue by construction — enqueue then blocks, closes the
		// socket "to force resume", and the reconnect replays exactly the same
		// backlog (#1779). ATTACH still happens above, so a live frame arriving on
		// an archived conversation is still delivered; only the historical replay
		// is withheld, and the client can still pull it via GET /app/replay if the
		// user unarchives.
		if archived(b) {
			skipped++
			continue
		}
		// A truncated conversation does NOT stop the resume: each conversation has
		// its own seq stream, so a short prefix in one leaves no gap in another,
		// and the queue may well have drained by the next one.
		if !b.replayTo(client, rp.Ack) {
			truncated++
		}
		replayed++
	}
	attached := h.attachUnresumed(client)
	if skipped > 0 || truncated > 0 || attached > 0 {
		appLog.Infof("resume: device=%s replayed %d conversation(s), skipped %d archived, truncated %d, attached %d unresumed (client pulls the rest)", client.device(), replayed, skipped, truncated, attached)
	}
}

// attachUnresumed makes this socket a live fan-out target for every conversation
// it is not already attached to, seeded at that conversation's current high-water,
// and returns how many it attached.
//
// It exists because the hello's resume list is BOUNDED (#1737) and so can no longer
// be what decides who receives live frames. Every binding is advertised to every
// socket in the same hello's roster (agentRoster iterates the same h.convs), so
// attaching to all of them widens nothing the client isn't already being told
// about; before the cap, a hello naming every conversation the device had ever seen
// attached to essentially this same set anyway.
//
// Seeding the ack to the current high-water rather than 0 is what keeps a
// never-resumed conversation from pinning the replay-buffer trim floor forever, and
// is correct because this socket is NOT owed the backlog here: it reconciles that
// over HTTP off the roster's lastSeq. Same contract as the conversation.openSet
// attach pass, which this generalises.
func (h *Hub) attachUnresumed(client *wsClient) int {
	h.mu.RLock()
	bindings := make([]*convBinding, 0, len(h.convs))
	for _, b := range h.convs {
		bindings = append(bindings, b)
	}
	h.mu.RUnlock()
	n := 0
	for _, b := range bindings {
		if b.isAttached(client) {
			continue
		}
		b.attach(client)
		b.seedClientAck(client, b.currentSeq())
		n++
	}
	return n
}

// convForReliability returns the durable conversation state for a frame's
// conversationId, or nil if none exists yet (e.g. the very first message — the
// binding is created downstream in routeUserText).
func (h *Hub) convForReliability(convID string) *convBinding {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.convs[convID]
}

func (h *Hub) bindingForSession(sessionKey string) *convBinding {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.bySession[sessionKey]
}

// defaultChatBinding returns the binding for the agent's default app chat, or
// nil when no default is set. A live binding is matched by chatID; when the
// pinned conversation isn't bound (restart edge cases, pin set from another
// device), its persisted conv_id row — the preimage of the one-way chatID hash,
// written at binding creation — resurrects it. nil is also returned for a pin
// with no conv_id row (set before conv_id persistence existed), in which case
// the caller falls back. Used as the never-bound send fallback (#959).
func (h *Hub) defaultChatBinding(agentID string) *convBinding {
	idx := h.deps.SessionIndex
	if idx == nil {
		return nil
	}
	dc := idx.DefaultChatForAgent(agentID, "app")
	if dc == 0 {
		return nil
	}
	h.mu.RLock()
	for _, b := range h.convs {
		if b.agent() == agentID && b.chatID == dc {
			h.mu.RUnlock()
			return b
		}
	}
	h.mu.RUnlock()
	convID, err := idx.GetChatMetadata(agentID, "app", dc, "conv_id")
	if err != nil || convID == "" {
		appLog.Warnf("default chat %d (agent %s): no live binding and no persisted conv_id — pin unresolvable, falling back", dc, agentID)
		return nil
	}
	appLog.Infof("default chat %d (agent %s): resurrecting conversation %s", dc, agentID, convID)
	return h.ensureBinding(nil, agentID, convID)
}

// deliverBinding resolves — or creates — the destination conversation for a
// session-blind send to this agent. The app is a session-creating surface, so
// "nowhere to deliver" is never the right answer:
//
//  1. The pinned default conversation, when set (resurrected from its
//     persisted conv_id if not live).
//  2. No default: the most recently active conversation at the time of the
//     send. The default pin is user-owned (conversation.setDefault) — it is
//     never set automatically.
//  3. No conversations at all: a server-minted conversation. Live sockets
//     learn it from an immediate roster push; offline devices on their next
//     hello. (NB: the Android client must upsert roster conversations it has
//     never seen locally.) Subsequent sends find it as the newest
//     conversation via rung 2.
//
// The second return names the rung that fired ("default", "most-recent",
// "server-created") so callers can log the true destination. Serialised by
// deliverMu so concurrent session-blind sends can't mint duplicate
// conversations.
func (h *Hub) deliverBinding(agentID string) (*convBinding, string) {
	h.deliverMu.Lock()
	defer h.deliverMu.Unlock()

	if b := h.defaultChatBinding(agentID); b != nil {
		return b, "default"
	}

	// Most recently active existing conversation, excluding archived ones
	// (archived = hidden from the roster, so delivering there is invisible).
	var archived map[int64]bool
	if idx := h.deps.SessionIndex; idx != nil {
		archived = idx.ArchivedChatsForAgent(agentID, "app")
	}
	var latest *convBinding
	h.mu.RLock()
	for _, b := range h.convs {
		if b.agent() != agentID || archived[b.chatID] || b.isDepthLeaf() {
			continue
		}
		if latest == nil || b.lastActivity() > latest.lastActivity() {
			latest = b
		}
	}
	h.mu.RUnlock()
	if latest != nil {
		return latest, "most-recent"
	}

	convID := fap.NewULID()
	created := h.ensureBinding(nil, agentID, convID)
	appLog.Infof("server-created conversation %s for agent %s (no existing conversations)", convID, agentID)
	h.pushRosterAll()
	return created, "server-created"
}

// createDefaultConversation resolves — or, when only archived conversations
// exist, creates — a non-archived destination for an agent and returns its
// session key. Errors when the agent has no app connection (nothing to push
// to). The delivery paths call this via app.CreateDefaultConversation when
// default resolution finds no non-archived session.
func (h *Hub) createDefaultConversation(agentID string) (string, error) {
	if h.PrimaryBot(agentID) == nil {
		return "", fmt.Errorf("agent %s has no app connection", agentID)
	}
	b, _ := h.deliverBinding(agentID)
	return b.key(), nil
}

// pushRoster re-advertises the roster to one socket — the ack half of a
// read-only or rejected round-trip (hello, conversation.list, an archive the
// server refused), through which that client reconciles server-authoritative
// state. Use pushRosterAll for anything that MUTATES the roster: a change only
// the originating socket hears is invisible on the user's other devices until
// they reconnect (#1558).
//
// It returns the roster it sent, which the hello handler diffs against after
// attaching (catchUpTransient).
func (h *Hub) pushRoster(client *wsClient) []fap.AgentInfo {
	agents, _ := h.buildRoster(true)
	if client.paletteRefs() {
		// The roster's pointers are the palettes (#3403): each distinct one is
		// defined before the hello that points to it, and no conversation is
		// sent a palette of its own.
		h.definePalettes(client, rosterPaletteIDs(agents)...)
		client.sendRaw(fap.HelloServer{Version: fap.ProtocolVersion, Caps: h.caps(), Agents: agents})
		return agents
	}
	client.sendRaw(fap.HelloServer{Version: fap.ProtocolVersion, Caps: h.caps(), Agents: agents})
	// Scoped to THIS client, matching the roster frame above it. The global
	// pushCommandsAll that used to be here contradicted the doc comment's own
	// distinction between pushRoster and pushRosterAll, and made every
	// reconnect a fleet-wide palette broadcast.
	h.pushCommandsTo(client)
	return agents
}

// pushRosterAll re-advertises the roster to every live socket, so connected
// devices learn conversation changes — created, renamed, archived, re-defaulted —
// without reconnecting. This is the ack half of every roster-MUTATING round-trip,
// whether the mutation originated server-side (mintFacetConversation,
// deliverBinding) or on a client (conversation.open/rename/setDefault/archive).
// A client-originated mutation needs no separate per-socket ack: serveWS calls
// addClient BEFORE readPump, and readPump is dispatchInbound's only caller, so
// any socket able to send a frame is already in h.clients and receives its own
// ack from this broadcast. Caps and agentRoster are global, so one frame is
// valid for every socket. The client applies any mid-session hello and upserts conversations it
// has never seen (InboundFrameDispatcher.applyRoster), which is what makes the
// broadcast sufficient without a client-side change.
func (h *Hub) pushRosterAll() {
	h.pushHelloAllWith(true)
	h.pushCommandsAll()
}

// pushHelloAll sends a fresh hello (caps and roster) to every live socket,
// without the command palette. A change to the caps alone, such as the speech
// voices after a live [[tts]] edit (#2945), needs only this.
func (h *Hub) pushHelloAll() { h.pushHelloAllWith(false) }

// pushHelloAllWith is pushHelloAll; freshPalettes recomputes every
// conversation's palette pointer (buildRoster), for a roster mutation.
func (h *Hub) pushHelloAllWith(freshPalettes bool) {
	agents, usage := h.buildRoster(freshPalettes)
	noteRosterUsage(usage) // what every live socket now holds (#3151)
	hello := fap.HelloServer{Version: fap.ProtocolVersion, Caps: h.caps(), Agents: agents}
	palIDs := rosterPaletteIDs(agents)
	h.mu.RLock()
	clients := make([]*wsClient, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
	}
	h.mu.RUnlock()
	for _, c := range clients {
		if c.paletteRefs() {
			h.definePalettes(c, palIDs...) // only those new on the socket
		}
		c.sendRaw(hello)
	}
}

// loadAppSettings reads the persisted bag. Unset is an empty map with a nil
// error; a read or parse failure is an ERROR, never an empty map — callers that
// treated it as empty would broadcast "no settings", or merge one key into
// nothing and save that over every stored setting (#2081).
func (h *Hub) loadAppSettings(idx *session.SessionIndex) (map[string]string, error) {
	raw, err := idx.GetSystemState(systemStateAppSettings)
	if err != nil {
		return nil, err
	}
	m := map[string]string{}
	if raw == "" {
		return m, nil
	}
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, fmt.Errorf("stored bag is not a JSON object: %w", err)
	}
	return m, nil
}

// storeAppSetting applies one key=value to the persisted bag and returns the
// bag as it is now STORED, for fan-out. Caller holds settingsMu, so concurrent
// puts of different keys all survive (#1185). Last-write-wins per key.
//
// ok=false means nothing trustworthy can be sent: there is no index, or the
// stored bag is unreadable (left untouched rather than overwritten, #2081). A
// failed save returns the pre-merge bag with ok=true, so the sender's
// optimistic value is rolled back instead of every device showing a setting
// as synced that a restart would lose.
func (h *Hub) storeAppSetting(key, value string) (stored map[string]string, ok bool) {
	idx := h.deps.SessionIndex
	if idx == nil {
		return nil, false
	}
	prev, err := h.loadAppSettings(idx)
	if err != nil {
		appLog.Errorf("app settings: not saving %q: cannot read the stored bag, leaving it untouched: %v", key, err)
		return nil, false
	}
	merged := make(map[string]string, len(prev)+1)
	for k, v := range prev {
		merged[k] = v
	}
	merged[key] = value
	b, err := json.Marshal(merged)
	if err == nil {
		err = idx.SetSystemState(systemStateAppSettings, string(b))
	}
	if err != nil {
		appLog.Errorf("app settings: save %q failed, re-sending the stored bag: %v", key, err)
		return prev, true
	}
	return merged, true
}

// settingNotifySystemMessages is the synced bag key of the app's "Notify for
// system messages" toggle (#1403): on, an ambient system message is news like
// any other (#3180). Encoded "true"/"false" by the client, like every bool.
const settingNotifySystemMessages = "notify_for_system_messages"

// The states of Hub.notifySystem.
const (
	notifySystemUnknown int32 = iota
	notifySystemOff
	notifySystemOn
)

// parseNotifySystemMessages reads the toggle from a settings bag. Missing or
// unparseable is off, the app's default.
func parseNotifySystemMessages(bag map[string]string) int32 {
	if on, err := strconv.ParseBool(strings.TrimSpace(bag[settingNotifySystemMessages])); err == nil && on {
		return notifySystemOn
	}
	return notifySystemOff
}

// notifySystemMessages reports whether the user turned on "Notify for system
// messages" (#3180): an ambient system message then pushes, previews and
// moves its chat like any message. Off by default. The first call reads the
// bag; it takes no lock (a CompareAndSwap from unknown, so a value a
// concurrent handleSettingPut stored is never overwritten). An unreadable bag
// reads as off and is tried again on the next call.
func (h *Hub) notifySystemMessages() bool {
	if v := h.notifySystem.Load(); v != notifySystemUnknown {
		return v == notifySystemOn
	}
	idx := h.deps.SessionIndex
	if idx == nil {
		return false
	}
	bag, err := h.loadAppSettings(idx)
	if err != nil {
		appLog.Warnf("app settings: cannot read %s, treating system messages as ambient: %v", settingNotifySystemMessages, err)
		return false
	}
	h.notifySystem.CompareAndSwap(notifySystemUnknown, parseNotifySystemMessages(bag))
	return h.notifySystem.Load() == notifySystemOn
}

// loadOpenChats reads the persisted shared open-set. Empty (nil) when unset or
// unreadable.
func (h *Hub) loadOpenChats() []string {
	idx := h.deps.SessionIndex
	if idx == nil {
		return nil
	}
	raw, err := idx.GetSystemState(systemStateOpenChats)
	if err != nil || raw == "" {
		return nil
	}
	var ids []string
	if err := json.Unmarshal([]byte(raw), &ids); err != nil {
		return nil
	}
	return ids
}

// storeOpenChats persists the shared open-set as a JSON array. Every caller
// that read-modify-writes the set (handleConversationOpenSet's replace,
// mintFacetConversation's append, the auto-close sweep's filter, #1243) holds
// openSetMu across its load and this store, so no writer can save a stale set
// over a newer one. A persist that fails warns instead of vanishing silently:
// the row is what a restart replays as the user's open tabs, so its loss must
// be diagnosable from the log.
func (h *Hub) storeOpenChats(ids []string) {
	idx := h.deps.SessionIndex
	if idx == nil {
		return
	}
	if b, err := json.Marshal(ids); err == nil {
		if err := idx.SetSystemState(systemStateOpenChats, string(b)); err != nil {
			appLog.Warnf("open-set persist: %v", err)
		}
	}
}

// pushSettings sends the stored bag to one client at hello. Under settingsMu so
// it cannot land after (and roll back) a newer broadcast. An unreadable bag
// sends nothing: an empty snapshot would claim nothing is set.
func (h *Hub) pushSettings(client *wsClient) {
	client.mu.Lock()
	_, ok := client.features[featureSettingsSync]
	client.mu.Unlock()
	idx := h.deps.SessionIndex
	if !ok || idx == nil {
		return
	}
	h.settingsMu.Lock()
	defer h.settingsMu.Unlock()
	m, err := h.loadAppSettings(idx)
	if err != nil {
		appLog.Errorf("app settings: not pushing at hello: cannot read the stored bag: %v", err)
		return
	}
	client.sendRaw(fap.SettingsSnapshot{Settings: m})
}

// broadcastSettings fans the bag out to every settings-capable client, so a
// change on one device reconciles on the others without a reconnect. Caller
// holds settingsMu, so snapshots go out in save order.
func (h *Hub) broadcastSettings(settings map[string]string) {
	snap := fap.SettingsSnapshot{Settings: settings}
	for _, c := range h.snapshotClients() {
		c.mu.Lock()
		_, ok := c.features[featureSettingsSync]
		c.mu.Unlock()
		if ok {
			c.sendRaw(snap)
		}
	}
}

// snapshotClients copies the live-socket set under the hub read lock and returns
// it, so callers iterate (and send, which can block on a slow writer) OUTSIDE the
// lock. Every broadcast helper below takes this shape; keeping the copy in one
// place is what stops a future one from sending with h.mu held.
func (h *Hub) snapshotClients() []*wsClient {
	h.mu.RLock()
	defer h.mu.RUnlock()
	clients := make([]*wsClient, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
	}
	return clients
}

// broadcastExcept fans one already-built server frame out to every live client
// EXCEPT sender — the device whose action produced it, which already applied the
// change locally and must not be echoed back into its own optimistic state.
//
// This is the shared shape behind the cross-device mirrors (read.sync,
// draft.sync, conversation.openSync, pin.sync, scroll.sync, convpin.sync,
// checkbox.sync). Most are user-originated; conversation.openSync is also sent
// with sender=nil for the server-originated open-set changes
// (mintFacetConversation's append, the auto-close sweep #1243), so every device
// hears them. Every one of those frames is idempotent and last-write-wins by
// design, so it is deliberately sent to clients that do not currently hold the
// conversation too: a read advance is monotonic, a draft is stored for the
// chat's next open, an open-set is a full replace, a pin set is absolute, a
// scroll position is stored for the chat's next open, and a checkbox state is
// stored for the document's next open (it names no conversation at all). There
// is no per-frame recipient filter and adding one would be a behaviour change,
// not an optimisation.
//
// The frame is built by the CALLER, before this returns — one value shared by
// every recipient, never rebuilt per client.
func (h *Hub) broadcastExcept(sender *wsClient, frame fap.ServerFrame) {
	for _, c := range h.snapshotClients() {
		if c == sender {
			continue
		}
		c.sendRaw(frame)
	}
}

// pushOpenSet replays the persisted shared open-set to a just-connected client,
// so a device offline during a change adopts it. Skipped when nothing is stored.
func (h *Hub) pushOpenSet(client *wsClient) {
	if ids := h.loadOpenChats(); len(ids) > 0 {
		client.sendRaw(fap.ConversationOpenSync{ConversationIDs: ids})
	}
}

// pushChatScalar replays a per-chat scalar metadata value (keyed by metaKey) of
// every live conversation to a just-connected client, so a device offline during
// the change catches up. frame builds the server frame from the conversationId and
// stored value. When replayEmpty is false an empty stored value is skipped (right
// for read watermarks — an empty watermark carries nothing); drafts set it true so
// a cleared draft still reaches devices that were offline during the clear.
// frame may return nil to skip a stored value it cannot turn into a frame (an
// unreadable scroll position, #2144).
func (h *Hub) pushChatScalar(client *wsClient, metaKey string, replayEmpty bool, frame func(convID, value string) fap.ServerFrame) {
	idx := h.deps.SessionIndex
	if idx == nil {
		return
	}
	h.mu.RLock()
	bindings := make([]*convBinding, 0, len(h.convs))
	for _, b := range h.convs {
		bindings = append(bindings, b)
	}
	h.mu.RUnlock()
	for _, b := range bindings {
		if v, err := idx.GetChatMetadata(b.agent(), "app", b.chatID, metaKey); err == nil && (replayEmpty || v != "") {
			if f := frame(b.convID, v); f != nil {
				client.sendRaw(f)
			}
		}
	}
}

// pushDrafts replays the stored draft of every live conversation to a
// just-connected client, so a device offline during an edit catches up.
func (h *Hub) pushDrafts(client *wsClient) {
	h.pushChatScalar(client, "draft", true, func(convID, v string) fap.ServerFrame {
		return fap.DraftSync{ConversationID: convID, Text: v}
	})
}

// pushReads replays the stored read watermark of every live conversation to a
// just-connected client, so a device offline during a read catches up.
func (h *Hub) pushReads(client *wsClient) {
	h.pushChatScalar(client, "last_read", false, func(convID, v string) fap.ServerFrame {
		return fap.ReadSync{ConversationID: convID, MessageID: v}
	})
}

// pushPins replays the stored pinned-message set of every live conversation to a
// just-connected client, so a device that was offline when a message was pinned
// (or unpinned) catches up. This — not the live fan-out — is the path the
// reported bug actually needed: the Mac was not connected when the pin happened
// (#1882).
//
// replayEmpty is FALSE, and unlike drafts that is not a weaker choice — for pins
// the two states drafts conflate are distinguishable. A conversation that has
// been pinned and then fully unpinned stores "[]", which is a NON-empty string
// and so replays either way; the unpin therefore still reaches a device that was
// offline for it. A truly empty stored value means something different: this chat
// has never had its pin set written at all.
//
// Replaying THAT as a clear would be a data-loss bug at upgrade. Message pins
// existed as a client-local bookmark long before this sync did (#893), so every
// device already holds pins the server has never heard of. Sending "nothing is
// pinned here" for every never-written chat on the first post-upgrade hello would
// wipe them. Skipping it lets the local pins stand until the user's next pin or
// unpin in that chat writes the key and makes the server's set authoritative.
// It also drops one frame per conversation from every handshake.
//
// Each replayed set carries its labels (#2670, pinSyncFor), so a device that
// was offline when a labelled pin was made gets the label on its next connect.
func (h *Hub) pushPins(client *wsClient) {
	h.mu.RLock()
	bindings := make([]*convBinding, 0, len(h.convs))
	for _, b := range h.convs {
		bindings = append(bindings, b)
	}
	h.mu.RUnlock()
	for _, b := range bindings {
		if f, ok := h.pinSyncFor(b); ok {
			client.sendRaw(f)
		}
	}
}

// --- interactive prompt registry (slice 2) ---
//
// Maps a live prompt's ID to its conversation binding so foci's proactive
// edits (cancel/expiry, addressed only by the promptID returned from
// SendTextWithButtons) reach the right socket. Click-driven resolution carries
// its own conversationId, so it does not consult this map.

func (h *Hub) registerPrompt(promptID string, b *convBinding) {
	h.mu.Lock()
	h.prompts[promptID] = b
	h.mu.Unlock()
	h.frames.PutPrompt(promptID, b.convID, b.agent(), time.Now().UnixMilli())
}

func (h *Hub) bindingForPrompt(promptID string) *convBinding {
	h.mu.RLock()
	b := h.prompts[promptID]
	h.mu.RUnlock()
	if b != nil {
		return b
	}
	// Durable fallback: the prompt was registered before a restart wiped the
	// in-memory registry. Rebuild the binding so the resolution still emits a
	// resolve frame that persists and replays to the app (else a resolved ask
	// re-appears as fresh after a fresh pair).
	if convID, agentID, ok := h.frames.PromptConv(promptID); ok {
		return h.ensureBinding(nil, agentID, convID)
	}
	return nil
}

func (h *Hub) deletePrompt(promptID string) {
	h.mu.Lock()
	delete(h.prompts, promptID)
	h.mu.Unlock()
	h.frames.DeletePrompt(promptID)
}

// --- notification edit registry (compaction ⏳→✅) ---
//
// Maps a notification's messageID to its binding so a later EditMessageText
// (the in-place compaction-complete edit) can re-send the notification with the
// same messageID to the right socket. Entries survive a socket disconnect (like
// batchPrompts) so the edit still lands after a reconnect+replay; an edit that
// never arrives leaks one entry, bounded by the rare count of un-completed
// compactions. The binding outlives its socket (convs map), so no disconnect
// cleanup is needed here.

func (h *Hub) registerNotification(msgID string, b *convBinding) {
	h.mu.Lock()
	h.notifs[msgID] = b
	h.mu.Unlock()
}

func (h *Hub) bindingForNotification(msgID string) *convBinding {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.notifs[msgID]
}

func (h *Hub) deleteNotification(msgID string) {
	h.mu.Lock()
	delete(h.notifs, msgID)
	h.mu.Unlock()
}

// --- batched interactive prompt registry (multi-question asks, app only) ---
//
// A batched ask registers ONE callback keyed by the form's promptID; the app's
// single InteractiveResponse.Answers reply fires it with every answer at once.
// Distinct from the single-prompt registry above (which routes through the
// process-global platform imStore); batched callbacks live only here.
//
// Entries survive a socket disconnect on purpose: the app replays the buffered
// form on reconnect and a later submit must still route. An ask that is never
// answered is swept by expireBatchPrompts on the same schedule and TTL as the
// single-prompt imStore sweep (CleanupExpiredInteractive), #1895.

func (h *Hub) registerBatchPrompt(promptID string, b *convBinding, questionCount int, onResp func(answers []string)) {
	h.mu.Lock()
	h.batchPrompts[promptID] = &batchPrompt{b: b, onResp: onResp, answers: make([]string, questionCount), created: time.Now()}
	h.mu.Unlock()
	h.frames.PutPrompt(promptID, b.convID, b.agent(), time.Now().UnixMilli())
}

func (h *Hub) batchPromptByID(promptID string) (*batchPrompt, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	bp, ok := h.batchPrompts[promptID]
	return bp, ok
}

// expireBatchPrompts resolves every batched ask registered before cutoff: the ask
// layer gets the question.ExpiredData payload (so the agent is told the ask
// EXPIRED — not that the user cancelled it, #2091 — and the session's queued asks
// advance), and the form is REMOVED from every attached client
// (fap.InteractiveRemove) — an expired question disappears, with no
// "cancelled"/"expired" marker left behind (#2080/#1868). This is the batched
// counterpart of CleanupExpiredInteractive, which expires a sequential ask the
// same way and removes its prompt.
func (h *Hub) expireBatchPrompts(cutoff time.Time) {
	type expired struct {
		id string
		bp *batchPrompt
	}
	var due []expired
	h.mu.Lock()
	for id, bp := range h.batchPrompts {
		if bp.created.Before(cutoff) {
			due = append(due, expired{id, bp})
			delete(h.batchPrompts, id)
			h.noteBatchClosedLocked(id, batchClosure{removed: true})
		}
	}
	h.mu.Unlock()

	// Resolve outside h.mu: the callback re-enters the ask layer, which may
	// present the session's next queued ask back through this hub.
	for _, e := range due {
		h.frames.DeletePrompt(e.id)
		appLog.Infof("batched ask %s expired unanswered — resolved as expired, removed from the app", e.id)
		id := e.id
		release := func() { h.forgetBatchClosure(id) }
		if e.bp.b != nil {
			e.bp.b.sendThen(fap.InteractiveRemove{ConversationID: e.bp.b.convID, PromptID: e.id}, release)
		} else {
			release()
		}
		if e.bp.onResp != nil {
			e.bp.onResp([]string{question.ExpiredData})
		}
	}
}

// batchClosure records how a batched ask's registration ended.
type batchClosure struct {
	answered bool // a user's submit with a real answer
	removed  bool // the expiry sweep: the form was removed from the app
}

// noteBatchClosedLocked records a claimed batched ask until its closing frame is
// recorded (forgetBatchClosure). Caller holds h.mu.
func (h *Hub) noteBatchClosedLocked(promptID string, c batchClosure) {
	if h.closedBatch == nil {
		h.closedBatch = make(map[string]batchClosure)
	}
	h.closedBatch[promptID] = c
}

// forgetBatchClosure drops promptID's claim record: its closing frame is now in
// the frame history, which is authoritative from here on.
func (h *Hub) forgetBatchClosure(promptID string) {
	h.mu.Lock()
	delete(h.closedBatch, promptID)
	h.mu.Unlock()
}

// batchClosed reports how promptID's batched registration ended, while its
// closing frame is not yet in the frame history.
func (h *Hub) batchClosed(promptID string) (batchClosure, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.closedBatch[promptID]
	return c, ok
}

// claimBatchPrompt looks up AND removes a batched ask's registration under one
// hold of h.mu, so exactly one caller owns its resolution (#2070). A submit from
// a second device, or the expiry sweep, racing this one finds nothing and must
// not resolve the ask again. incoming (the submit's carried answers) reconciles
// the accumulated set and the merged result is returned; the claim is recorded in
// closedBatch before h.mu is released, so the losing submit can tell it lost to
// an answer (#2080).
func (h *Hub) claimBatchPrompt(promptID string, incoming []string) (*batchPrompt, []string, bool) {
	h.mu.Lock()
	bp, ok := h.batchPrompts[promptID]
	delete(h.batchPrompts, promptID)
	var final []string
	if ok {
		bp.mu.Lock()
		for i, a := range incoming {
			if i < len(bp.answers) && a != "" {
				bp.answers[i] = a
			}
		}
		final = append([]string(nil), bp.answers...)
		bp.mu.Unlock()
		h.noteBatchClosedLocked(promptID, batchClosure{answered: !containsCancel(final)})
	}
	h.mu.Unlock()
	if ok {
		h.frames.DeletePrompt(promptID)
	}
	return bp, final, ok
}

// resolveBatchedAsk completes a batched (native-app) ask: it fans out the terminal
// Done progressEdit — which closes the form / clears the banner / renders the
// complete chit on EVERY attached client (not just the answering one) — and
// delivers the assembled answers into the ask layer. Used by the registered path
// (a live batchPrompt). The restart-lost fallback (#1473, fix B) sends the same
// Done edit itself, but only once the ask layer confirms the ask is still live —
// a dead one is removed instead (#2080, resolveDeadPrompt).
//
// The Done frame's recording releases the claim record claimBatchPrompt made.
func (h *Hub) resolveBatchedAsk(b *convBinding, promptID string, answers []string, deliver func(answers []string)) {
	release := func() { h.forgetBatchClosure(promptID) }
	if b != nil {
		b.sendThen(fap.InteractiveProgressEdit{ConversationID: b.convID, PromptID: promptID, Answers: answers, Done: true}, release)
	} else {
		release()
	}
	if deliver != nil {
		deliver(answers)
	}
}

func (h *Hub) addClient(c *wsClient) {
	h.mu.Lock()
	h.clients[c] = struct{}{}
	h.mu.Unlock()
}

func (h *Hub) removeClient(c *wsClient) {
	c.mu.Lock()
	bindings := make([]*convBinding, 0, len(c.convByID))
	for _, b := range c.convByID {
		bindings = append(bindings, b)
	}
	c.mu.Unlock()

	// Detach this socket from its conversations FIRST, so hasLiveClients below
	// reflects it leaving. The durable state (buffer/seen/seq) is retained.
	for _, b := range bindings {
		b.detachIf(c)
	}
	// A prompt's buttons only die if NO device is left on its conversation. With
	// multiple devices attached, purging on any one disconnect would strand the
	// survivors' Allow/Deny taps on an unknown prompt id (#1). Compute the now-
	// dead conversations (b.mu, no h.mu held — the two are never nested).
	dead := make(map[string]struct{}, len(bindings))
	for _, b := range bindings {
		if !b.hasLiveClients() {
			dead[b.convID] = struct{}{}
		}
	}

	h.mu.Lock()
	delete(h.clients, c)
	// Durable conversation state survives a disconnect (reconnect resumes its seq
	// stream + replay buffer), so bySession is NOT cleared. Drop live interactive
	// prompts only for conversations with no remaining device.
	for pid, b := range h.prompts {
		if _, ok := dead[b.convID]; ok {
			delete(h.prompts, pid)
		}
	}
	h.mu.Unlock()

	// A closed socket views nothing: tell the other devices to alert again for
	// what it was showing (#2202).
	c.mu.Lock()
	wasViewing := c.viewing != ""
	c.mu.Unlock()
	if wasViewing {
		h.broadcastViewing()
	}
}

// OpenSessionsForAgent returns the deduped session keys of the agent's open
// conversations, resolved from the PERSISTED shared open-set (open_chats) rather
// than live sockets. Used by keepalive to warm open chats.
//
// The persisted set is retained when the app backgrounds/disconnects, so keepalive
// keeps warming the chats the user had open — facet/branch conversations included —
// even with no client connected. A live-socket source (a per-client open-set)
// abandoned them the instant the app backgrounded: candidates went empty, keepalive
// fell back to warming only the root, and every non-root open cache silently
// expired (~1h after its last touch). Persisted open_chats is kept in sync while a
// client is connected (ConversationOpenSync → storeOpenChats), so it is a strict
// superset of the live view and correct in both states. It is no longer
// user-written only: the auto-close sweep (#1243) removes inactive chats from it,
// so a chat the sweep closes stops being warmed from its next resolution here —
// exactly the bound the sweep exists to put on warming.
//
// Each persisted conv ID is resolved through the durable hub binding registry
// (h.convs — rebuilt at startup by StartAll, survives socket churn) to its session
// key, filtered to this agent. Conv IDs with no live binding (should not happen
// once StartAll has run) are skipped; the binding is the only conv→agent map.
func (h *Hub) OpenSessionsForAgent(agentID string) []string {
	ids := h.loadOpenChats()
	if len(ids) == 0 {
		return nil
	}
	seen := make(map[string]struct{})
	out := make([]string, 0, len(ids))
	for _, convID := range ids {
		h.mu.RLock()
		b := h.convs[convID]
		h.mu.RUnlock()
		if b == nil {
			continue
		}
		b.mu.Lock()
		ag, sk := b.identity()
		b.mu.Unlock()
		if ag != agentID || sk == "" {
			continue
		}
		if _, dup := seen[sk]; dup {
			continue
		}
		seen[sk] = struct{}{}
		out = append(out, sk)
	}
	return out
}

// --- convBinding: durable per-conversation state (outlives sockets) ---

// bufferedFrame is one sent server frame retained for replay after a reconnect.
type bufferedFrame struct {
	seq  int64
	wire string
	sent time.Time
}

// clientState is one attached socket's reliability high-water pair. Devices
// number their client→server streams independently, so seqHW (what we've
// received FROM this client, stamped as the ack on frames sent TO it) and ackHW
// (what this client has acked of OUR stream, which floors replay-buffer trimming)
// must be per-client, never shared across devices.
type clientState struct {
	ackHW int64 // highest outbound seq this client has acknowledged
	seqHW int64 // highest inbound seq seen from this client
}

// bindingIdent is a binding's owner: the agent and the session key it is
// bound to. Swapped whole (convBinding.ident), so a reader never sees a torn
// or mismatched pair while a live rename re-points the binding (#2787).
type bindingIdent struct {
	agentID, sessionKey string
}

// convBinding is the durable state for one conversation (⇔ one session key). It
// is keyed by conversationId in the hub and survives socket reconnects: the
// wire protocol scopes seq per conversation (§3), so the outbound seq counter
// and replay buffer must persist across the sockets a phone churns through.
// `client` is the currently-attached socket, nil when the device is offline
// (sends still buffer for later replay / push).
type convBinding struct {
	convID string
	// ident holds the owning agent and session key. Read it through agent(),
	// key() or identity() — never cached across a call that may block — and
	// write it only through setIdent. Lock-free, so readers holding b.mu or
	// h.mu need no further lock.
	ident atomic.Pointer[bindingIdent]
	// suggestionSent says a prompt suggestion went out and no clear has followed
	// (#2924). See ClearPromptSuggestion.
	suggestionSent atomic.Bool
	chatID         int64

	replayDepth int           // config-driven buffer depth; 0 = code default
	replayTTL   time.Duration // config-driven buffer TTL; 0 = code default
	store       *frameStore   // durable replay backstop (nil = in-memory only)

	notifyOffline func(p pushPayload) // fires a wake push for offline visible frames; nil = no push
	// notifySystem reports the synced "Notify for system messages" setting
	// (Hub.notifySystemMessages): when false, an ambient system message
	// (isAmbientNotice) is not a visible frame (#3180). nil = off.
	notifySystem func() bool
	// onMessageStored runs after a chat message frame (autoNameCounts) is in
	// the durable store, on a goroutine of its own; nil = none. The hub's
	// automatic chat name (#2962) and chat sections (#2993) count messages
	// from there (Hub.chatMessageStored).
	onMessageStored func(b *convBinding)

	mu           sync.Mutex
	clients      map[*wsClient]struct{}     // live sockets currently bound (≥1 when online); multi-device: a phone and tablet can both be attached
	clientStates map[*wsClient]*clientState // per-client reliability state (ack/seq high-water); NOT shared — each device numbers its stream independently
	features     map[string]struct{}        // UNION of advertised capabilities across attached clients; cached so checks survive disconnect
	seq          int64                      // server→app outbound seq high-water
	buffer       []bufferedFrame            // sent frames retained for replay (trimmed by ack/depth/TTL)
	seen         map[string]struct{}        // inbound dedup by envelope id
	seenOrder    []string                   // FIFO eviction order for seen

	// Unified activity inputs (see resolveActivity for precedence). turnKind /
	// turnDetail are turn-scoped, driven by appSink off the turn-event stream;
	// subagentDetail and waitingDetail are session-scoped, outliving any single
	// turn. activityKind / activityDetail cache the last-emitted resolved value
	// so a setter only sends an Activity frame (and updates the roster snapshot)
	// on an actual change.
	turnKind       fap.ActivityKind      // turn-scoped kind (idle when no turn in flight)
	turnDetail     string                // turn-scoped detail (e.g. tool name)
	turnCommand    string                // turn-scoped full tool command (kind=tool), for the stop dialog (#2138)
	turnShell      bool                  // the turn-scoped tool is a shell command, stoppable on its own (#2140)
	turnStartedMs  int64                 // when this tool call or turn phase began, unix ms (#2913)
	turnToolSeq    uint64                // bumped on every turn-scoped change: names the running tool call (#3118)
	retryDetail    string                // turn-scoped: CC is waiting to retry an API call, the text to show (#2260); empty if not
	retryStartedMs int64                 // when the retry state began, unix ms; the attempts under it keep this time (#2913)
	usageWaitMs    int64                 // turn-scoped: CC waits for the usage reset (a 429 retry) until this unix ms; not activity (#3146); 0 if not
	subagentDetail string                // running-subagent descriptions, empty if none
	subagents      []fap.RunningSubagent // the structured running list behind subagentDetail (#2138)
	spawns         []fap.RunningSubagent // the session's background spawns, listed after its subagents (#2139)
	// spawnShells maps a running direct spawn's id to the shell call it was
	// started from (tools.RunningSpawn.CallerShell): that call's
	// background-command entry is hidden while the spawn runs (#2685).
	spawnShells map[string]string
	// spawnHolds maps the id of a spawn the usage hold paused to when the
	// hold lifts, unix ms (0 = unknown) (#3256). Such a spawn is not
	// activity, as a spawn waiting for the usage reset is not (#3146).
	spawnHolds map[string]int64
	// inputHeld: the usage hold holds input of this session (a message that
	// arrived during the hold, or the resume line of a turn it interrupted),
	// lifting at inputHeldMs (unix ms; 0 = unknown) (#3256). Not activity.
	inputHeld        bool
	inputHeldMs      int64
	waitingDetail    string       // target agent id we're awaiting, empty if none
	waitingStartedMs int64        // when the wait on waitingDetail began, unix ms (#2913)
	activitySent     fap.Activity // last-emitted Activity frame (zero == idle, nothing sent)

	// Transient-frame state (#1064); see transient.go. activityWire is the last
	// Activity frame fanned out to sockets, activityWireAt when, and
	// activityTimer the pending rate-limited send (nil = none). snapMeta and
	// snapSuggestion are the hello snapshot of the last meta and the current
	// prompt suggestion.
	activityWire   fap.Activity
	activityWireAt time.Time
	activityTimer  bool
	snapMeta       *fap.ConversationMeta
	snapSuggestion string

	// lastCmdHash fingerprints the command palette last sent on this
	// conversation, so pushCommands is a no-op when nothing changed — the same
	// send-only-on-change discipline activityKind/activityDetail already apply
	// to Activity frames. The palette is ~3.4KB and changes almost never, but
	// every roster push re-derived and re-sent it: 87% of every byte foci has
	// ever sent to the app was a duplicate palette (#app-palette-storm).
	// Zero means "nothing sent yet", which no real palette hashes to in
	// practice and which correctly forces the first send.
	lastCmdHash uint64
	// palID is the id of the palette last computed for this conversation
	// (#3403), whether or not it was broadcast: the roster's pointer and the
	// hello catch-up compare against it. "" = never computed. Guarded by mu.
	palID string

	lastPreview string // last visible frame's preview; seeds the roster row
	lastActMs   int64  // last visible frame's send time (unix ms); seeds the roster row

	// lastMsgID is the newest message id sent here that a device can hold as a
	// read watermark (readableMessageID), in-memory only: "" after a restart
	// until the next message. readAfterTurn is close_session's mark_read
	// (#2592) deferred to the end of the turn in flight, so the read covers the
	// agent's final reply; appSink's cleanup consumes it (Hub.finishTurnRead).
	lastMsgID     string
	readAfterTurn bool

	cacheExpiryMs int64 // last-emitted prompt-cache expiry (unix ms); seeds the roster snapshot, 0 = unknown/cold

	// reminders is the devices' copy of the pending wake list (#2600): the
	// last Reminders list sent, or the last one the roster advertised (#2602).
	// The push-dedup cache for setReminders; empty after a restart. The roster
	// lists from the store, never from this.
	reminders []fap.PendingReminder

	// depthRoot is set on a depth-mode leaf's own conversation (#2611): the
	// tree root's conversation id, from chat_metadata depth_root. Such a
	// conversation is hidden from the roster list and is never a default
	// destination. "" on every ordinary chat. Guarded by mu.
	depthRoot string
	// leaf holds the depth manager's hooks while the leaf's view is registered
	// (nil otherwise, and on every ordinary chat). See depth.go. Guarded by mu.
	leaf *leafView

	// Waiting-on-other (#3112, waiting.go). onActivityChange runs after a
	// change of the resolved activity (applyActivity), off mu; nil = none
	// (the hub sets Hub.refreshWaiting). waitingOther is the value the
	// devices hold (the last WaitingOnOther frame; false before any).
	// commandSeenMs is when each background command with no start time of
	// its own was first seen. waitingOther and commandSeenMs are guarded by
	// mu. A refresh evaluates with no lock held (#3170): the rule calls into
	// the agent. waitEvalSeq numbers each evaluation at its start; waitMu
	// serialises the compare-and-send, and waitSentSeq (guarded by waitMu)
	// is the number of the last evaluation applied, so an evaluation that
	// started before it is dropped instead of overwriting a newer value.
	onActivityChange func(b *convBinding)
	waitEvalSeq      atomic.Uint64
	waitMu           sync.Mutex
	waitSentSeq      uint64
	waitingOther     bool
	commandSeenMs    map[string]int64
}

// agent returns the binding's owning agent id ("" when unset).
func (b *convBinding) agent() string {
	if id := b.ident.Load(); id != nil {
		return id.agentID
	}
	return ""
}

// key returns the binding's session key ("" when unset).
func (b *convBinding) key() string {
	if id := b.ident.Load(); id != nil {
		return id.sessionKey
	}
	return ""
}

// identity returns the owning agent and session key as one consistent pair.
func (b *convBinding) identity() (agentID, sessionKey string) {
	if id := b.ident.Load(); id != nil {
		return id.agentID, id.sessionKey
	}
	return "", ""
}

// setIdent sets the owning agent and session key together.
func (b *convBinding) setIdent(agentID, sessionKey string) {
	b.ident.Store(&bindingIdent{agentID: agentID, sessionKey: sessionKey})
}

// attach points the durable state at a (re)connected socket and registers it in
// the socket's per-conversation map so inbound frames resolve back to it.
//
// Multi-device: a conversation may have MANY live sockets simultaneously — a
// phone and a tablet both looking at the same chat. Each attached socket
// receives every outbound frame (fan-out in [send]); per-client ack state
// ([clientAcks]) drives replay-buffer trimming. The previous single-client
// model silently shadowed the displaced socket, leaving it deaf; this design
// keeps both live.
//
// attach(nil) clears the live set without touching the durable buffer. No
// production path calls it: ensureBinding skips attach when it has no calling
// socket, because clearing an existing binding's live set detached every
// connected device from it (#3052).
func (b *convBinding) attach(client *wsClient) {
	b.mu.Lock()
	if b.clients == nil {
		b.clients = make(map[*wsClient]struct{})
	}
	if client == nil {
		// Socketless restore: clear any live sockets (none should exist at
		// startup, but be safe) without evicting them — close is the caller's
		// responsibility, not attach's. Just drop our references. Leave the
		// cached feature union intact so checks still resolve while offline.
		b.clients = make(map[*wsClient]struct{})
		b.clientStates = nil
		b.mu.Unlock()
		return
	}
	b.clients[client] = struct{}{}
	if b.clientStates == nil {
		b.clientStates = make(map[*wsClient]*clientState)
	}
	if b.clientStates[client] == nil {
		b.clientStates[client] = &clientState{}
	}
	b.recomputeFeaturesLocked()
	b.mu.Unlock()
	client.mu.Lock()
	client.convByID[b.convID] = b
	client.mu.Unlock()
}

// detachIf removes `client` from the live set iff it is currently attached.
// Other attached sockets (a different device on the same conversation) stay
// live — only the specified socket is detached. The durable state (buffer,
// seen) is retained; the feature union is recomputed across who's left.
func (b *convBinding) detachIf(client *wsClient) {
	b.mu.Lock()
	delete(b.clients, client)
	delete(b.clientStates, client)
	b.recomputeFeaturesLocked()
	b.mu.Unlock()
}

// isAttached reports whether client is currently in this binding's live fan-out
// set. Used by ConversationOpenSet's attach-late-learned-conversations pass to
// stay idempotent — an already-attached reader is skipped so its ack isn't reset.
func (b *convBinding) isAttached(client *wsClient) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.clients[client]
	return ok
}

// hasLiveClients reports whether any socket is still attached to this binding.
func (b *convBinding) hasLiveClients() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.clients) > 0
}

// recomputeFeaturesLocked rebuilds b.features as the UNION of advertised caps
// across currently-attached clients, so a less-capable device attaching second
// can't narrow gating for the whole binding. When the LAST client detaches
// (empty set) the previous union is retained, so offline checks keep resolving;
// while any client remains the union reflects exactly who's attached (an
// all-incapable set legitimately narrows it). Caller holds b.mu; this locks each
// client's mu (b.mu → client.mu order).
func (b *convBinding) recomputeFeaturesLocked() {
	if len(b.clients) == 0 {
		return
	}
	union := make(map[string]struct{})
	for c := range b.clients {
		c.mu.Lock()
		for f := range c.features {
			union[f] = struct{}{}
		}
		c.mu.Unlock()
	}
	b.features = union
}

// seedClientAck raises an attached client's acked high-water — used on resume so
// a pure-reader device (never sends a frame, so never enters ackInbound) still
// floors the trim from its resume point instead of pinning the buffer forever.
func (b *convBinding) seedClientAck(client *wsClient, ack int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if st := b.clientStates[client]; st != nil && ack > st.ackHW {
		st.ackHW = ack
	}
}

// featuresCSV serializes the cached feature union for persistence.
func (b *convBinding) featuresCSV() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	feats := make([]string, 0, len(b.features))
	for f := range b.features {
		feats = append(feats, f)
	}
	sort.Strings(feats)
	return strings.Join(feats, ",")
}

// currentSeq returns the outbound seq high-water (used by the interactive
// seq-advance ordering guard).
func (b *convBinding) currentSeq() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.seq
}

// depthRootOf returns the tree root's conversation id when convID is a
// depth-mode leaf's conversation, else "".
func (h *Hub) depthRootOf(convID string) string {
	h.mu.RLock()
	b := h.convs[convID]
	h.mu.RUnlock()
	if b == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.depthRoot
}

// isDepthLeaf reports whether b is a depth-mode leaf's own conversation.
func (b *convBinding) isDepthLeaf() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.depthRoot != ""
}

// info snapshots the conversation for the roster.
func (b *convBinding) info() fap.ConversationInfo {
	b.mu.Lock()
	defer b.mu.Unlock()
	a := b.activityFrameLocked()
	return fap.ConversationInfo{ID: b.convID, SessionKey: b.key(), LastSeq: b.seq, Activity: a.Kind, ActivityDetail: a.Detail,
		ActivityAgentKind: a.AgentKind, ActivityAgentDetail: a.AgentDetail, ActivityAgentCommand: a.AgentCommand, ActivityAgentShell: a.AgentShell, ActivityAgentStartedMs: a.AgentStartedMs, Subagents: a.Subagents,
		UsageResetMs: a.UsageResetMs, UsageWaitIDs: a.UsageWaitIDs,
		LastActivityTs: b.lastActMs, LastPreview: b.lastPreview, CacheExpiryMs: b.cacheExpiryMs, DepthRootID: b.depthRoot,
		Meta: b.snapMeta, PromptSuggestion: b.snapSuggestion}
}

// resolveActivity collapses the turn-scoped and session-scoped inputs to a
// single (kind, detail) by the ActivityKind precedence:
//
//	subagents > waiting > retrying > tool > thinking > warming > typing > idle
//
// The turn-scoped inputs (turnKind/turnDetail) already carry exactly one of
// tool/thinking/warming/typing (appSink sets the latest per turn event), so the
// resolver only layers the retry state and the two session-scoped states above
// them. Caller holds mu.
func (b *convBinding) resolveActivity() (fap.ActivityKind, string) {
	spawns := b.activeSpawnsLocked()
	if b.subagentDetail != "" || len(spawns) > 0 {
		detail := b.subagentDetail
		if visible, hid := b.visibleSubagentsLocked(); hid {
			descs := make([]string, len(visible))
			for i, r := range visible {
				descs[i] = r.Description
			}
			detail = delegator.FormatSubagentDetail(descs)
		}
		for _, s := range spawns {
			if detail != "" {
				detail += ", "
			}
			detail += s.Description
			if s.Queued {
				// Its run waits for a spawn slot (#3250).
				detail += " (queued)"
			}
		}
		return fap.ActivityKindSubagents, detail
	}
	kind, detail, _, _, _ := b.agentActivityLocked()
	return kind, detail
}

// spawnWaitsForUsageReset reports whether a spawn entry waits for the usage
// reset: its backend retries a 429 (#3146).
func spawnWaitsForUsageReset(s fap.RunningSubagent) bool {
	return s.RetryUntilMs > 0 && s.RetryStatus == 429
}

// spawnHeldLocked reports whether a spawn is held, not active: it waits for
// the usage reset (#3146) or the usage hold paused it (#3256). Caller holds
// mu.
func (b *convBinding) spawnHeldLocked(s fap.RunningSubagent) bool {
	if spawnWaitsForUsageReset(s) {
		return true
	}
	_, paused := b.spawnHolds[s.ID]
	return paused
}

// activeSpawnsLocked is b.spawns without the held spawns: waiting for the
// usage reset (Dick, 2026-11-16, #3146) or paused by the usage hold (#3256)
// is not activity. Caller holds mu.
func (b *convBinding) activeSpawnsLocked() []fap.RunningSubagent {
	if !slices.ContainsFunc(b.spawns, b.spawnHeldLocked) {
		return b.spawns
	}
	var active []fap.RunningSubagent
	for _, s := range b.spawns {
		if !b.spawnHeldLocked(s) {
			active = append(active, s)
		}
	}
	return active
}

// usageWaitLocked returns when the latest wait of this conversation's held
// work ends (unix ms; 0 = none waits, or no end is known) and the held
// spawns' ids. Held work is the agent's turn or a spawn waiting for the usage
// reset (#3146), a spawn the usage hold paused, or input the usage hold holds
// (#3256). held reports whether any work is held, known end or not. Caller
// holds mu.
func (b *convBinding) usageWaitLocked() (untilMs int64, ids []string, held bool) {
	untilMs = b.usageWaitMs
	if b.inputHeld {
		untilMs = max(untilMs, b.inputHeldMs)
	}
	for _, s := range b.spawns {
		if !b.spawnHeldLocked(s) {
			continue
		}
		ids = append(ids, s.ID)
		if spawnWaitsForUsageReset(s) {
			untilMs = max(untilMs, s.RetryUntilMs)
		}
		untilMs = max(untilMs, b.spawnHolds[s.ID])
	}
	return untilMs, ids, untilMs > 0 || len(ids) > 0 || b.inputHeld
}

// agentActivityLocked resolves the AGENT's own activity, ignoring subagents:
// waiting > retrying > turn-scoped > idle, plus the running tool's full command,
// whether it is a shell command (#2140) and when that activity began (#2913).
// This is what the app shows first, above the subagent lines (#2138). Caller
// holds mu.
func (b *convBinding) agentActivityLocked() (kind fap.ActivityKind, detail, command string, shell bool, startedMs int64) {
	if b.waitingDetail != "" {
		return fap.ActivityKindWaiting, b.waitingDetail, "", false, b.waitingStartedMs
	}
	if b.usageWaitMs > 0 {
		// Waiting for the usage reset is not activity (#3146): the turn's
		// last phase under it is not shown either.
		return fap.ActivityKindIdle, "", "", false, 0
	}
	if b.retryDetail != "" {
		return fap.ActivityKindRetrying, b.retryDetail, "", false, b.retryStartedMs
	}
	if b.turnKind != "" && b.turnKind != fap.ActivityKindIdle {
		return b.turnKind, b.turnDetail, b.turnCommand, b.turnShell, b.turnStartedMs
	}
	return fap.ActivityKindIdle, "", "", false, 0
}

// activityIdle reports whether the roster would report NO activity for this
// conversation: no turn in flight and nothing session-scoped pending (no
// running subagents, spawns or awaited agent) — the full resolved activity of
// resolveActivity, flattened to the one bit the auto-close sweep (#1243)
// exempts a chat on: one with anything in flight is being worked in and stays
// open.
func (b *convBinding) activityIdle() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	kind, _ := b.resolveActivity()
	// Held work shows no activity (#3146, #3256) but is still work in
	// flight, so the chat stays open.
	_, _, held := b.usageWaitLocked()
	return kind == fap.ActivityKindIdle && !held
}

// activityFrameLocked builds the full Activity frame from the current inputs:
// the flattened Kind/Detail plus the agent's own activity and the running
// subagent list. Caller holds mu.
func (b *convBinding) activityFrameLocked() fap.Activity {
	kind, detail := b.resolveActivity()
	a := fap.Activity{ConversationID: b.convID, Kind: string(kind), Detail: detail}
	if ak, ad, cmd, shell, started := b.agentActivityLocked(); ak != fap.ActivityKindIdle {
		a.AgentKind, a.AgentDetail, a.AgentCommand, a.AgentShell, a.AgentStartedMs = string(ak), ad, cmd, shell, started
	}
	subagents, _ := b.visibleSubagentsLocked()
	if spawns := b.activeSpawnsLocked(); len(subagents)+len(spawns) > 0 {
		a.Subagents = append(append([]fap.RunningSubagent(nil), subagents...), spawns...)
	}
	a.UsageResetMs, a.UsageWaitIDs, _ = b.usageWaitLocked()
	return a
}

// visibleSubagentsLocked returns the backend's running list without the
// background-command entry of each shell call a running direct spawn was
// started from (#2685): the spawn's own entry already shows that work, so it
// shows once. Per spawn, the longest matching command is the one hidden (the
// most specific match). Display only: the backend's tracker, its pending-work
// gate and /stop still see the command. hid reports whether any was hidden.
// Caller holds mu.
func (b *convBinding) visibleSubagentsLocked() (visible []fap.RunningSubagent, hid bool) {
	if len(b.spawnShells) == 0 {
		return b.subagents, false
	}
	hide := map[string]bool{}
	for _, shell := range b.spawnShells {
		best, bestLen := "", 0
		for _, r := range b.subagents {
			if r.Kind != delegator.SubagentKindCommand {
				continue
			}
			if n := tools.ShellCallMatch(r.Command, shell); n > bestLen {
				best, bestLen = r.ID, n
			}
		}
		if best != "" {
			hide[best] = true
		}
	}
	if len(hide) == 0 {
		return b.subagents, false
	}
	for _, r := range b.subagents {
		if !hide[r.ID] {
			visible = append(visible, r)
		}
	}
	return visible, true
}

// setTurnActivity records a detail-less turn-scoped activity kind and re-emits
// if the resolved value changed. Called by appSink off the turn-event stream.
func (b *convBinding) setTurnActivity(kind fap.ActivityKind) {
	b.setTurnTool(kind, "", "", false)
}

// setTurnTool records the turn-scoped kind with its detail and, for a tool, the
// full command shown behind the stop dialog's "show full command" expander
// (#2138) and whether it is a shell command the dialog can stop on its own
// (#2140). Every turn-scoped change is a sign the main call went through (or
// the turn ended), so it also clears a retry state (#2260), in the same frame.
// Every call of a tool kind is a new tool call, so it restarts the start time,
// even with the same label; a phase keeps it across its repeated deltas (#2913).
//
// It returns the change's sequence number: while no later turn-scoped change
// has been made, turnToolRunning(seq) is true and setTurnToolDetail(seq, ...)
// relabels this call (#3118).
func (b *convBinding) setTurnTool(kind fap.ActivityKind, detail, command string, shell bool) uint64 {
	var seq uint64
	b.applyActivity(func() {
		b.retryDetail = ""
		b.usageWaitMs = 0
		if kind == fap.ActivityKindTool || kind != b.turnKind {
			b.turnStartedMs = time.Now().UnixMilli()
		}
		b.turnKind = kind
		b.turnDetail = detail
		b.turnCommand = command
		b.turnShell = shell
		b.turnToolSeq++
		seq = b.turnToolSeq
	})
	return seq
}

// turnToolRunning reports whether the tool call setTurnTool numbered seq is
// still the turn's current activity.
func (b *convBinding) turnToolRunning(seq uint64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.turnToolSeq == seq && b.turnKind == fap.ActivityKindTool
}

// setTurnToolDetail replaces the caption of the tool call setTurnTool numbered
// seq, if it is still running: a running command's fast-model description
// (#3118). The start time, full command and the call's number are kept, so it
// is the same call with a new label. A no-op once anything else happened.
func (b *convBinding) setTurnToolDetail(seq uint64, detail string) {
	b.applyActivity(func() {
		if b.turnToolSeq == seq && b.turnKind == fap.ActivityKindTool {
			b.turnDetail = detail
		}
	})
}

// setRetrying records that Claude Code is waiting to retry an API call of the
// turn, with the text to show (#2260). The turn-scoped kind under it is kept,
// so the activity goes back to it when the retry clears (setTurnTool).
func (b *convBinding) setRetrying(detail string) {
	b.applyActivity(func() {
		if b.retryDetail == "" {
			b.retryStartedMs = time.Now().UnixMilli()
		}
		b.retryDetail = detail
		b.usageWaitMs = 0
	})
}

// setUsageWait records that Claude Code waits for the account's usage reset
// (a 429 retry of the turn's API call) until untilMs (#3146). It is not
// activity: the chat shows the wait in its activity place, and the roster no
// activity. setTurnTool clears it, as it does a retry.
func (b *convBinding) setUsageWait(untilMs int64) {
	b.applyActivity(func() {
		b.usageWaitMs = untilMs
		b.retryDetail = ""
	})
}

// setCacheExpiry records the prompt-cache expiry (unix ms) and sends a
// CacheExpiry frame, deduping on an unchanged value. Called by appSink at turn
// completion (a turn refreshes the cache).
func (b *convBinding) setCacheExpiry(ms int64) {
	b.mu.Lock()
	changed := ms != b.cacheExpiryMs
	if changed {
		b.cacheExpiryMs = ms
	}
	convID := b.convID
	b.mu.Unlock()
	if changed {
		b.send(fap.CacheExpiry{ConversationID: convID, ExpiryMs: ms})
	}
}

// setSubagentDetail records the session-scoped running-subagent descriptions
// (empty = none running) and re-emits if the resolved value changed.
func (b *convBinding) setSubagentDetail(detail string) {
	b.applyActivity(func() { b.subagentDetail = detail })
}

// setSubagents records the structured running list and the detail derived from
// it together, so the backend's following detail-only update is a no-op rather
// than a second frame (#2138).
func (b *convBinding) setSubagents(detail string, running []fap.RunningSubagent) {
	b.applyActivity(func() {
		b.subagentDetail = detail
		b.subagents = running
		b.noteCommandsSeenLocked(time.Now())
	})
}

// addSpawn lists a background spawn of this session beside its subagents
// (#2139); removeSpawn drops it when it ends.
// callerShell is a direct spawn's tools.RunningSpawn.CallerShell ("" = none):
// while it runs, the background command it was started from is not listed.
func (b *convBinding) addSpawn(s fap.RunningSubagent, callerShell string) {
	b.applyActivity(func() {
		b.spawns = append(b.spawns, s)
		if callerShell != "" {
			if b.spawnShells == nil {
				b.spawnShells = map[string]string{}
			}
			b.spawnShells[s.ID] = callerShell
		}
	})
}

// setSpawnModel changes one spawn's model. applyActivity compares with the last
// sent frame, whose list activityFrameLocked copied, so an edit in place is seen.
func (b *convBinding) setSpawnModel(id, model string) {
	b.applyActivity(func() {
		for i := range b.spawns {
			if b.spawns[i].ID == id {
				b.spawns[i].Model = model
			}
		}
	})
}

// setSpawnRetry sets or clears (untilMs 0) one spawn's retry wait (#3146).
func (b *convBinding) setSpawnRetry(id string, untilMs int64, status int) {
	if untilMs == 0 {
		status = 0
	}
	b.applyActivity(func() {
		for i := range b.spawns {
			if b.spawns[i].ID == id {
				b.spawns[i].RetryUntilMs = untilMs
				b.spawns[i].RetryStatus = status
			}
		}
	})
}

// setSpawnQueued marks one spawn as waiting for a spawn slot, or as started
// (#3250).
func (b *convBinding) setSpawnQueued(id string, queued bool) {
	b.applyActivity(func() {
		for i := range b.spawns {
			if b.spawns[i].ID == id {
				b.spawns[i].Queued = queued
			}
		}
	})
}

// setSpawnHeld marks one spawn as paused by the usage hold until untilMs
// (unix ms; 0 = unknown), or no longer paused (#3256).
func (b *convBinding) setSpawnHeld(id string, held bool, untilMs int64) {
	b.applyActivity(func() {
		if !held {
			delete(b.spawnHolds, id)
			return
		}
		if b.spawnHolds == nil {
			b.spawnHolds = map[string]int64{}
		}
		b.spawnHolds[id] = untilMs
	})
}

// setInputHeld records whether the usage hold holds input of this session,
// and when it lifts (unix ms; 0 = unknown) (#3256).
func (b *convBinding) setInputHeld(held bool, untilMs int64) {
	if !held {
		untilMs = 0
	}
	b.applyActivity(func() {
		b.inputHeld, b.inputHeldMs = held, untilMs
	})
}

func (b *convBinding) removeSpawn(id string) {
	b.applyActivity(func() {
		b.spawns = slices.DeleteFunc(b.spawns, func(s fap.RunningSubagent) bool { return s.ID == id })
		delete(b.spawnShells, id)
		delete(b.spawnHolds, id)
	})
}

// setWaitingDetail records the session-scoped target agent this conversation is
// awaiting a reply from (empty = not waiting) and re-emits on a resolved change.
func (b *convBinding) setWaitingDetail(detail string) {
	b.applyActivity(func() {
		if detail != b.waitingDetail {
			b.waitingStartedMs = time.Now().UnixMilli()
		}
		b.waitingDetail = detail
	})
}

// applyActivity mutates the activity inputs under mu, recomputes the resolved
// (kind, detail), and — only on an actual change vs the last-emitted value —
// updates the cached snapshot (read by info()) and sends one Activity frame.
// The send happens after mu is released because b.send takes mu itself.
func (b *convBinding) applyActivity(mutate func()) {
	b.mu.Lock()
	mutate()
	a := b.activityFrameLocked()
	prev := b.activitySent
	if prev.Kind == "" {
		prev = fap.Activity{ConversationID: b.convID, Kind: string(fap.ActivityKindIdle)}
	}
	changed := !activityEqual(a, prev)
	if changed {
		b.activitySent = a
	}
	hook := b.onActivityChange
	b.mu.Unlock()
	if changed {
		// Server-side readers see every change at once (#1064 req 8); the
		// sockets get it rate-limited to one frame per activityMinInterval.
		b.observeLeaf(a)
		b.queueActivity()
		if hook != nil {
			hook(b)
		}
	}
}

// activityEqual compares two Activity frames field by field (the slice makes
// the struct non-comparable with ==).
func activityEqual(x, y fap.Activity) bool {
	return x.ConversationID == y.ConversationID && x.Kind == y.Kind && x.Detail == y.Detail &&
		x.AgentKind == y.AgentKind && x.AgentDetail == y.AgentDetail && x.AgentCommand == y.AgentCommand && x.AgentShell == y.AgentShell && x.AgentStartedMs == y.AgentStartedMs &&
		slices.Equal(x.Subagents, y.Subagents) && x.UsageResetMs == y.UsageResetMs && slices.Equal(x.UsageWaitIDs, y.UsageWaitIDs)
}

// lastActivity returns the last visible frame's send time (unix ms) under
// the binding's lock, for recency comparisons.
func (b *convBinding) lastActivity() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lastActMs
}

// stampAck rewrites a canonical (ack=0) wire's envelope ack for one client,
// falling back to the original wire on a zero ack or an encode error (never
// drops the frame — a slightly stale ack only delays the client's outbox trim).
func stampAck(wire string, ack int64) string {
	if ack <= 0 {
		return wire
	}
	out, err := fap.StampAck(wire, ack)
	if err != nil {
		appLog.Errorf("stampAck: %v", err)
		return wire
	}
	return out
}

// send encodes a server frame with the next per-conversation seq and the
// current inbound ack, retains it in the replay buffer, and enqueues it on the
// attached socket (if any). Offline (no socket) it buffers only — reconnect
// replay (and push, a later slice) heal the gap.
func (b *convBinding) send(frame fap.ServerFrame) { b.sendThen(frame, nil) }

// sendThen is send plus onRecorded, run once the frame is part of the history a
// later reader consults (promptHistory): after the durable store has written it,
// or — with no store — once it is in the in-memory buffer. It also runs if the
// frame cannot be encoded (there is nothing to wait for). nil = none.
func (b *convBinding) sendThen(frame fap.ServerFrame, onRecorded func()) {
	b.noteSnapshot(frame)
	if isTransientFrame(frame) {
		// Live only (#1064): no seq, not buffered, not stored, never replayed.
		b.sendTransient(frame)
		if onRecorded != nil {
			onRecorded()
		}
		return
	}
	// Read before b.mu: the setting's first read loads the settings bag.
	quiet := isAmbientNotice(frame) && (b.notifySystem == nil || !b.notifySystem())
	b.mu.Lock()
	b.seq++
	seq := b.seq
	// Encode the canonical wire once with ack=0; the buffer + durable store keep
	// this copy (its envelope id must stay identical to what each client sees, or
	// client-side dedup breaks). Each client's own inbound high-water is stamped
	// as the ack at enqueue below — devices number their streams independently, so
	// a shared max-ack would ack a lagging device for seqs it never sent (#2).
	wire, err := fap.Encode(frame, seq, 0, "", "")
	if err != nil {
		b.mu.Unlock()
		appLog.Errorf("encode %s (conv=%s): %v", frame.Type(), b.convID, err)
		if onRecorded != nil {
			onRecorded()
		}
		return
	}
	now := time.Now()
	preview, visible := pushPreview(frame)
	if quiet {
		preview, visible = "", false
	}
	leaf := b.leaf
	if visible {
		if leaf != nil && leaf.title != "" {
			// A leaf's push names its point (#2588): the roster never shows the
			// leaf's own row, so the root's title is not enough context.
			preview = leaf.title + ": " + preview
		}
		b.lastPreview = preview
		b.lastActMs = now.UnixMilli()
		// Send order, not id order: devices order their read line by seq, and
		// ULIDs minted in one millisecond are not monotonic.
		if id := readableMessageID(frame); id != "" {
			b.lastMsgID = id
		}
	}
	if m, ok := frame.(fap.Media); ok && isVoicePresentation(m) {
		// Not a visible frame, but the bubble a device draws for it can hold a
		// read watermark: a read through the latest message must cover it.
		b.lastMsgID = m.MessageID
	}
	if n, trace := frame.(fap.Notification); quiet && !(trace && n.Ambient) {
		// The same for an ambient system message (#3180): a row of its own,
		// which a read through the latest message must cover. A trace (a
		// shell chit, a "Loaded skill" line) is not a message row.
		if id := readableMessageID(frame); id != "" {
			b.lastMsgID = id
		}
	}
	b.buffer = append(b.buffer, bufferedFrame{seq: seq, wire: wire, sent: now})
	b.trimBufferLocked()
	// Snapshot the live socket set + each client's ack (its own inbound seqHW)
	// under the lock; enqueue outside it so a slow/stalled socket's
	// enqueueBlockWait can't hold b.mu and wedge every other client's send.
	type target struct {
		c   *wsClient
		ack int64
	}
	targets := make([]target, 0, len(b.clients))
	for c := range b.clients {
		var ack int64
		if st := b.clientStates[c]; st != nil {
			ack = st.seqHW
		}
		targets = append(targets, target{c, ack})
	}
	notify := b.notifyOffline
	store := b.store
	sessionKey := b.key()
	b.mu.Unlock()

	if hook := b.onMessageStored; hook != nil && store != nil && autoNameCounts(frame) {
		inner := onRecorded
		onRecorded = func() {
			if inner != nil {
				inner()
			}
			go hook(b)
		}
	}

	// Persist the canonical (ack=0) wire to the durable backstop (async; survives
	// restart + the in-memory depth/TTL bound, so a long-offline phone can backfill
	// it). The visible flag marks user-facing content vs transient frames (typing).
	// With no store the buffer append above already recorded it; AppendThen on a
	// nil store runs onRecorded at once.
	store.AppendThen(b.convID, b.agent(), seq, wire, now.UnixMilli(), visible, preview, onRecorded)

	// Fan out: every attached device receives the frame, ack-stamped for ITS own
	// stream. Per-client app dedups by envelope id and tracks its own resume point.
	for _, t := range targets {
		w := wire
		if frame.Type() == fap.TypeToolCall {
			w = toolCallPlaceholder(wire, t.c)
		}
		t.c.enqueue(stampAck(w, t.ack))
	}

	// Wake every capable device that isn't currently connected — even if another
	// device is attached to this conversation live (the pusher excludes connected
	// devices, so an attached desktop no longer suppresses an offline phone's
	// wake). Offline devices reconnect and replay the buffered frame.
	//
	// Skip the wake push for the user's OWN messages: an FCM push here would only
	// buzz the user's other devices about something they just typed themselves. The
	// echo still syncs over any live WS and on the next reconnect. Skipping at the
	// source (rather than the client suppressing the notification) also avoids
	// bumping the coalesce window, so a fast agent reply right after the user's
	// message still gets its own wake push instead of being coalesced away.
	if notify != nil && visible && !isOwnMessage(frame) {
		notify(pushPayload{
			ConvID:     b.convID,
			Preview:    preview,
			AgentID:    b.agent(),
			SessionKey: sessionKey,
			Seq:        seq,
			ChatID:     b.chatID,
		})
	}
	if leaf != nil {
		leaf.observe(b, frame)
	}
}

// trimBufferLocked bounds the replay buffer by depth and TTL. Caller holds b.mu.
// depth/ttl come from the binding (config-driven); a zero value falls back to the
// code default so directly-constructed bindings (tests) still bound their buffer.
func (b *convBinding) trimBufferLocked() {
	depth := b.replayDepth
	if depth <= 0 {
		depth = defaultReplayBufferDepth
	}
	ttl := b.replayTTL
	if ttl <= 0 {
		ttl = defaultReplayTTL
	}
	if n := len(b.buffer); n > depth {
		b.buffer = append(b.buffer[:0:0], b.buffer[n-depth:]...)
	}
	cutoff := time.Now().Add(-ttl)
	drop := 0
	for drop < len(b.buffer) && b.buffer[drop].sent.Before(cutoff) {
		drop++
	}
	if drop > 0 {
		b.buffer = append(b.buffer[:0:0], b.buffer[drop:]...)
	}
}

// ackInbound records the piggybacked ack from `client` and trims the replay
// buffer to frames ALL attached clients have confirmed. Without per-client
// tracking, a second device reconnecting with ack=0 would let the buffer trim
// past frames the first device hadn't acked yet — losing replay history for
// the lagging device.
//
// If any attached client has not yet sent an ack (e.g. just connected, mid-
// replay), no trimming happens — their resume point may be far behind and we
// can't safely advance past them.
func (b *convBinding) ackInbound(client *wsClient, ack int64) {
	if ack <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	// #4: ignore acks from a socket not attached to this binding — the reliability
	// gate can run before routeUserTurn attaches, and a ghost entry would pin the
	// trim floor forever.
	if _, live := b.clients[client]; !live {
		return
	}
	if b.clientStates == nil {
		b.clientStates = make(map[*wsClient]*clientState)
	}
	st := b.clientStates[client]
	if st == nil {
		st = &clientState{}
		b.clientStates[client] = st
	}
	if ack > st.ackHW {
		st.ackHW = ack
	}
	// Trim only past what EVERY attached client has confirmed. A client still at
	// ackHW 0 (just connected, mid-replay, and not resume-seeded) hasn't confirmed
	// anything — bail rather than trim frames its resume point may still need.
	minAck := int64(1 << 62)
	for c := range b.clients {
		s := b.clientStates[c]
		if s == nil || s.ackHW == 0 {
			return
		}
		if s.ackHW < minAck {
			minAck = s.ackHW
		}
	}
	drop := 0
	for drop < len(b.buffer) && b.buffer[drop].seq <= minAck {
		drop++
	}
	if drop > 0 {
		b.buffer = append(b.buffer[:0:0], b.buffer[drop:]...)
	}
}

// acceptInbound dedups an inbound frame by envelope id and advances THIS
// client's inbound seq high-water (stamped as the ack on frames sent back to
// it, and by sendAck below). Returns false if the frame is a duplicate (a
// resent outbox entry after reconnect) — the caller must not reprocess its
// side effects — but seqHW is still advanced either way: a dup means we HAVE
// seen this seq before (possibly in an earlier connection, whose clientState
// this socket doesn't inherit), and #1988 needs every accepted-or-recognized
// frame to be ackable, not just first-time accepts.
func (b *convBinding) acceptInbound(client *wsClient, id string, seq int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.seen == nil {
		b.seen = make(map[string]struct{})
	}
	isNew := true
	if id != "" {
		if _, dup := b.seen[id]; dup {
			isNew = false
		} else {
			b.seen[id] = struct{}{}
			b.seenOrder = append(b.seenOrder, id)
			if len(b.seenOrder) > maxSeenInbound {
				old := b.seenOrder[0]
				b.seenOrder = b.seenOrder[1:]
				delete(b.seen, old)
			}
		}
	}
	// Created even if attach hasn't run yet: the gate can fire before
	// routeUserTurn attaches, and this client's seqHW must not be lost.
	if b.clientStates == nil {
		b.clientStates = make(map[*wsClient]*clientState)
	}
	st := b.clientStates[client]
	if st == nil {
		st = &clientState{}
		b.clientStates[client] = st
	}
	if seq > st.seqHW {
		st.seqHW = seq
	}
	return isNew
}

// sendAck delivers an explicit ConversationAck directly to `client`, carrying
// its current inbound high-water for this conversation as the envelope `ack`
// (see TypeConversationAck's doc for why this exists — #1988). Not
// buffered/persisted/broadcast: it carries no durable content of its own, so a
// drop in flight is harmless — the client's next reconnect resends the still-
// outboxed frame and gets another chance at an ack. A zero high-water (this
// client has sent nothing yet for this conversation) sends nothing.
func (b *convBinding) sendAck(client *wsClient) {
	b.mu.Lock()
	convID := b.convID
	var ack int64
	if st := b.clientStates[client]; st != nil {
		ack = st.seqHW
	}
	b.mu.Unlock()
	if ack <= 0 {
		return
	}
	wire, err := fap.Encode(fap.ConversationAck{ConversationID: convID}, 0, ack, "", "")
	if err != nil {
		appLog.Errorf("encode conversation.ack (conv=%s): %v", convID, err)
		return
	}
	client.enqueue(wire)
}

// substituteResolvedAsk rewrites the wire of an `interactive` frame whose prompt
// is in `orphaned` (closed, but with no stored resolve frame) into an
// `interactive.edit` at the same seq/id/ts. On a cold replay the prompt row was
// never inserted, so the client's resolve() UPDATE touches nothing and the ask
// silently doesn't render — instead of resurrecting as a live prompt. Same seq
// keeps the reliable stream contiguous (a dropped frame would stall the client's
// resume mark forever). Any other frame is returned unchanged.
func substituteResolvedAsk(wire string, orphaned map[string]struct{}) string {
	if len(orphaned) == 0 {
		return wire
	}
	var env fap.Envelope
	if json.Unmarshal([]byte(wire), &env) != nil || env.T != fap.TypeInteractive {
		return wire
	}
	var p struct {
		ConversationID string `json:"conversationId"`
		PromptID       string `json:"promptId"`
	}
	if json.Unmarshal(env.D, &p) != nil {
		return wire
	}
	if _, ok := orphaned[p.PromptID]; !ok {
		return wire
	}
	out, err := fap.Encode(
		fap.InteractiveEdit{ConversationID: p.ConversationID, PromptID: p.PromptID},
		env.Seq, env.Ack, env.ID, env.TS)
	if err != nil {
		return wire
	}
	return out
}

// toolCallPlaceholder returns wire unchanged unless it is a tool.call frame
// and client did not advertise featureToolCalls. Then it returns a
// conversation.ack for the same conversation at the same seq/id/ts: the frame
// type every client build knows and drops silently, which still closes the
// seq so the client's contiguous resume mark advances past it (#999). The
// canonical tool.call wire stays in the buffer and the durable store, so a
// capable device that replays later still gets the card.
func toolCallPlaceholder(wire string, client *wsClient) string {
	if !strings.HasPrefix(wire, `{"t":"`+fap.TypeToolCall+`"`) {
		return wire
	}
	client.mu.Lock()
	_, capable := client.features[featureToolCalls]
	client.mu.Unlock()
	if capable {
		return wire
	}
	var env fap.Envelope
	if json.Unmarshal([]byte(wire), &env) != nil || env.T != fap.TypeToolCall {
		return wire
	}
	var p struct {
		ConversationID string `json:"conversationId"`
	}
	if json.Unmarshal(env.D, &p) != nil {
		return wire
	}
	out, err := fap.Encode(fap.ConversationAck{ConversationID: p.ConversationID}, env.Seq, env.Ack, env.ID, env.TS)
	if err != nil {
		return wire
	}
	return out
}

// replayTo re-sends buffered frames with seq > fromSeq to the socket, in seq
// order — the reconnect resume path.
// replayTo pushes this conversation's frames above fromSeq to client. It
// returns false when the socket queue filled and the replay was cut short — the
// client holds a contiguous prefix and fetches the remainder via GET /app/replay.
func (b *convBinding) replayTo(client *wsClient, fromSeq int64) bool {
	b.mu.Lock()
	hasMem := len(b.buffer) > 0
	memFloor := int64(0) // lowest seq the in-memory buffer still holds
	if hasMem {
		memFloor = b.buffer[0].seq
	}
	pending := make([]string, 0, len(b.buffer))
	for _, bf := range b.buffer {
		if bf.seq > fromSeq {
			pending = append(pending, bf.wire)
		}
	}
	// Buffered/stored wire is the canonical ack=0 copy; stamp this client's own
	// inbound high-water so the replayed ack matches the live-send semantics.
	var ack int64
	if st := b.clientStates[client]; st != nil {
		ack = st.seqHW
	}
	store := b.store
	convID := b.convID
	b.mu.Unlock()

	// Asks closed on another platform (or before durable resolve tracking) have no
	// stored resolve frame, so their open `interactive` frame would resurrect as a
	// live prompt on cold replay. Rewrite each to a same-seq resolve so it renders
	// closed instead. Empty (the common case) makes the substitution a no-op.
	orphaned := store.OrphanedResolvedAsks(convID)

	// Backfill the gap the in-memory buffer can't cover — frames trimmed by
	// depth/TTL, or lost when this process restarted — from the durable store,
	// before the in-memory frames. memFloor is where memory takes over: store
	// frames at seq >= memFloor would duplicate `pending`, so stop there. No
	// in-memory frames (hasMem == false) → the store supplies everything > fromSeq.
	// A gap larger than maxResumeStoreReplay is finished by the client via GET /app/replay.
	// Bounded by the socket queue itself rather than by a frame count: the
	// per-conversation cap (maxResumeStoreReplay) bounds nothing once a hello
	// carries many conversations, because each one spends the cap again into the
	// SAME sendBuffer-slot queue. Stopping when the queue is full is
	// self-tuning — a fast client gets everything, a slow one gets a contiguous
	// prefix and pulls the rest (#1779).
	//
	// The store is read ONE page deep. Asking for one frame more than the page
	// tells whether the page reached the end of what this replay needs (#3075,
	// #2968 F14): a page that stops short of memFloor (or, with no memory, of the
	// store's end) is a truncation. Sending the in-memory frames after it would
	// skip the frames between, and the client would ack past the hole; so the
	// replay stops there and reports truncated, and the client pulls the rest.
	storeCount, sentBuffer, truncated := 0, 0, false
	if store != nil && (!hasMem || fromSeq < memFloor-1) {
		page := store.Range(convID, fromSeq, maxResumeStoreReplay+1)
		pageShort := false // a frame this replay needs lies beyond the page
		if len(page) > maxResumeStoreReplay {
			next := page[maxResumeStoreReplay]
			page = page[:maxResumeStoreReplay]
			pageShort = !hasMem || next.seq < memFloor
		}
		for _, sf := range page {
			if hasMem && sf.seq >= memFloor {
				pageShort = false
				break
			}
			if !client.enqueueReplay(stampAck(toolCallPlaceholder(substituteResolvedAsk(sf.wire, orphaned), client), ack)) {
				truncated = true
				break
			}
			storeCount++
		}
		truncated = truncated || pageShort
	}
	if !truncated {
		for _, wire := range pending {
			if !client.enqueueReplay(stampAck(toolCallPlaceholder(substituteResolvedAsk(wire, orphaned), client), ack)) {
				truncated = true
				break
			}
			sentBuffer++
		}
	}
	appLog.Debugf("replayTo: conv=%s fromSeq=%d memFloor=%d fromStore=%d fromBuffer=%d truncated=%t", convID, fromSeq, memFloor, storeCount, sentBuffer, truncated)
	return !truncated
}

// --- wsClient: one physical socket ---

type wsClient struct {
	ws      *websocket.Conn
	hub     *Hub
	send    chan []byte
	done    chan struct{}
	closeMu sync.Once

	// ip is the origin client address, resolved once at connect by
	// clientIPForLog (which prefers CF-Connecting-IP — behind the tunnel the
	// socket peer is a proxy). Written before the client is published to the
	// hub and never mutated, so the send path reads it without c.mu (#1782).
	ip string

	// blockWait overrides enqueueBlockWait when positive. Zero (every real
	// client) means the const. Tests set it so the stall path runs in
	// milliseconds rather than two real seconds (#2540).
	blockWait time.Duration

	// burst counts what is queued to this socket while its hello is handled
	// (#3407); nil outside that window, so the send path pays one atomic load.
	burst atomic.Pointer[connectBurst]

	mu sync.Mutex
	// No socket-wide "current agent": one socket multiplexes every agent's
	// conversations concurrently. Each inbound frame names its agent (or its
	// conversation's binding does), so the agent is resolved per-frame.
	deviceID string // authenticated device id from the Bearer token (ServeWS); a hello never overrides it (#3062)
	// helloIDConflictLogged: a hello reported a device id other than the
	// authenticated one and that was logged; logged once per socket (#3062).
	helloIDConflictLogged bool
	helloSeen             bool                    // a ClientHello was received on this socket (#1713)
	closeErr              string                  // why the read loop ended, for the hello-less diagnostic (#1713)
	features              map[string]struct{}     // advertised client capabilities (from the hello)
	palSent               map[string]struct{}     // palette ids defined on this socket (#3403)
	os                    string                  // ClientInfo.OS from the hello; the device-tool fallback for pre-"tool:" clients (#1079)
	helloAt               time.Time               // when the hello arrived; device-tool routing prefers the newest (#1079)
	convByID              map[string]*convBinding // conversationId → binding
	viewing               string                  // conversation the device has on screen, "" = none (ViewingPut, #2202)
	voiceMode             map[string]struct{}     // conversations this device has in persistent voice mode (VoiceModePut, #3047)
	// unknownTypes: inbound frame types this socket sent that the server does
	// not recognise, so each is logged once per socket, not per frame (#1884).
	unknownTypes map[string]struct{}
}

// firstUnknownType records t as an unknown inbound type seen on this socket and
// reports whether this is its first sighting.
func (c *wsClient) firstUnknownType(t string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, seen := c.unknownTypes[t]; seen {
		return false
	}
	if c.unknownTypes == nil {
		c.unknownTypes = make(map[string]struct{})
	}
	c.unknownTypes[t] = struct{}{}
	return true
}

// attachedBindings snapshots the conversations this socket is currently a live
// fan-out target for. Returned as a slice so callers touch b.mu without holding
// c.mu — attach takes b.mu then c.mu, so the reverse order would deadlock.
func (c *wsClient) attachedBindings() []*convBinding {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]*convBinding, 0, len(c.convByID))
	for _, b := range c.convByID {
		out = append(out, b)
	}
	return out
}

// paletteRefs reports whether the socket's hello advertised featurePaletteRefs.
func (c *wsClient) paletteRefs() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.features[featurePaletteRefs]
	return ok
}

// notePaletteSent records palette id as defined on this socket and reports
// whether it was new.
func (c *wsClient) notePaletteSent(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.palSent[id]; ok {
		return false
	}
	if c.palSent == nil {
		c.palSent = make(map[string]struct{})
	}
	c.palSent[id] = struct{}{}
	return true
}

// device returns the socket's device id under the mutex that guards it. Safe
// from the send path: no enqueue call site holds c.mu.
func (c *wsClient) device() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.deviceID
}

// supportsFeature reports whether the binding's app advertised feat. It reads the
// cached set from the last hello rather than the live socket, so it stays true
// across a disconnect — a known-capable but offline app still gets capability-gated
// frames, queued and replayed on reconnect. Canonical check: route all capability
// gating through it.
func (b *convBinding) supportsFeature(feat string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.features[feat]
	return ok
}

// featureSet builds a lookup set from the hello's advertised feature list.
func featureSet(feats []string) map[string]struct{} {
	if len(feats) == 0 {
		return nil
	}
	m := make(map[string]struct{}, len(feats))
	for _, f := range feats {
		m[f] = struct{}{}
	}
	return m
}

func newWsClient(ws *websocket.Conn, h *Hub, ip string) *wsClient {
	return &wsClient{
		ws:       ws,
		hub:      h,
		ip:       ip,
		send:     make(chan []byte, sendBuffer),
		done:     make(chan struct{}),
		convByID: make(map[string]*convBinding),
	}
}

func (c *wsClient) enqueue(wire string) {
	burst := c.burst.Load()
	// Fast path: space available (or already closed).
	select {
	case c.send <- []byte(wire):
		if burst != nil {
			burst.queued(wire, len(c.send))
		}
		return
	case <-c.done:
		return
	default:
	}
	// Queue full. Dropping here would punch an unrecoverable hole *below* the
	// client's resume high-water: the replay buffer holds the frame, but the
	// client acks past it and never asks for it again (see
	// docs/app-message-fragmentation.md). So never drop a live frame — block
	// briefly for space, and if the socket still won't drain it's stalled/dead:
	// close it so the client reconnects and replays from its true contiguous
	// mark, healing the gap.
	if burst != nil {
		burst.full(false)
	}
	wait := enqueueBlockWait
	if c.blockWait > 0 {
		wait = c.blockWait
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case c.send <- []byte(wire):
		if burst != nil {
			burst.queued(wire, len(c.send))
		}
	case <-c.done:
	case <-t.C:
		if burst != nil {
			burst.markStalled()
		}
		// Name the device AND the ip: this line is the ONLY record of the stall,
		// and without them the culprit can be identified only by correlating
		// adjacent connect / hello lines by timestamp (#1779, #1782). The ip
		// carries its own question — per the connect line's rationale (#1728) it
		// is what separates a client that BROKE from one that MOVED NETWORK, and
		// this is precisely where that gets asked.
		appLog.Warnf("outbound queue stalled %s, closing slow client to force resume: device=%s ip=%s",
			wait, c.device(), c.ip)
		go c.close() // async: close locks the hub; don't reenter from the send path
	}
}

// enqueueReplay is enqueue's bulk sibling, and its policy is the OPPOSITE on
// purpose.
//
// enqueue must never drop a LIVE frame: the replay buffer holds it, but the
// client acks past it and never asks again, so a drop punches an unrecoverable
// hole below the resume high-water. Blocking, then closing the socket, is the
// right price for that.
//
// A REPLAY frame has none of that risk. It is durable by construction, and the
// client is built to fetch it: FociRepository backfills the active conversation
// on every reconnect and every other conversation on open, treating the resume
// replay as an optimisation rather than the source of truth ("Other
// conversations backfill on open"). So when the socket queue is full, the right
// move is to STOP PUSHING, not to kill a healthy connection — which is what
// turned a slow drain into a reconnect loop (#1779).
//
// Returns false when nothing more should be sent for this conversation. The
// caller MUST stop rather than skip and continue: a contiguous short prefix is
// what the client's pull path expects, whereas a hole in the middle is the very
// thing enqueue's no-drop rule exists to prevent.
func (c *wsClient) enqueueReplay(wire string) bool {
	burst := c.burst.Load()
	select {
	case c.send <- []byte(wire):
		if burst != nil {
			burst.queued(wire, len(c.send))
		}
		return true
	case <-c.done:
		return false
	default:
		if burst != nil {
			burst.full(true)
		}
		return false // queue full: back-pressure, not failure
	}
}

func (c *wsClient) close() {
	c.closeMu.Do(func() {
		close(c.done)
		if c.ws != nil { // nil only for in-memory test clients
			_ = c.ws.Close()
		}
		if c.hub != nil {
			c.hub.removeClient(c)
		}
	})
}

// closeWithCode sends a WebSocket close frame with the given code/reason (so the
// client knows e.g. it was revoked vs a transient drop) then tears down.
func (c *wsClient) closeWithCode(code int, reason string) {
	if c.ws != nil {
		_ = c.ws.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(code, reason),
			time.Now().Add(writeWait),
		)
	}
	c.close()
}

func (c *wsClient) writePump() {
	ticker := time.NewTicker(pingPeriod)
	defer ticker.Stop()
	for {
		select {
		case msg, ok := <-c.send:
			_ = c.ws.SetWriteDeadline(time.Now().Add(writeWait))
			if !ok {
				_ = c.ws.WriteMessage(websocket.CloseMessage, nil)
				return
			}
			if err := c.ws.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		case <-ticker.C:
			_ = c.ws.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.ws.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		case <-c.done:
			return
		}
	}
}

func (c *wsClient) readPump() {
	defer c.close()
	c.ws.SetReadLimit(maxFrameSize)
	_ = c.ws.SetReadDeadline(time.Now().Add(pongWait))
	c.ws.SetPongHandler(func(string) error {
		_ = c.ws.SetReadDeadline(time.Now().Add(pongWait))
		return nil
	})
	for {
		mt, data, err := c.ws.ReadMessage()
		if err != nil {
			// 1006/EOF is how a mobile client normally vanishes — cell<->wifi
			// handoff, backgrounding, doze, tunnel drop: the socket dies with no
			// close frame, so there's never a clean 1000/1001. The commonest
			// source is none of those, though: FapClient.closeSocket() cancels
			// an in-flight handshake when a newer connect supersedes it, and an
			// incomplete upgrade cannot carry a close frame, so every abandoned
			// attempt arrives here as a sub-second 1006. Treat it (and the
			// clean closes) as expected; only genuinely anomalous close codes
			// (protocol error, oversize frame, ...) warrant a WARN.
			if websocket.IsUnexpectedCloseError(err,
				websocket.CloseGoingAway,
				websocket.CloseNormalClosure,
				websocket.CloseAbnormalClosure) {
				appLog.Warnf("read error: %v", err)
			} else {
				appLog.Debugf("client disconnected: %v", err)
			}
			c.mu.Lock()
			c.closeErr = err.Error()
			c.mu.Unlock()
			return
		}
		if mt != websocket.TextMessage {
			continue
		}
		c.hub.dispatchInbound(c, data)
	}
}

// --- HTTP endpoint ---

var upgrader = websocket.Upgrader{
	ReadBufferSize:  4096,
	WriteBufferSize: 4096,
	CheckOrigin:     checkOrigin,
	// Echo the fap.v1 subprotocol the client offers (wire §1). gorilla only
	// echoes a Sec-WebSocket-Protocol it is told to support; a strict proxy
	// (Traefik) or future client may assert the negotiated protocol.
	Subprotocols: []string{fap.Subprotocol},
}

// checkOrigin accepts the native client (no Origin header) and same-host
// upgrades; the Bearer key is the real authentication gate.
func checkOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	return strings.Contains(origin, r.Host)
}

// admitClient gives client its authenticated identity, publishes it in
// h.clients and evicts any older socket of the same device (4409). It reports false, with the socket already closed (4403), when dev
// was revoked after authenticate() but before the socket was published.
//
// That admission race (#3062): ServeRevoke removes the token and THEN scans
// h.clients in closeDeviceSockets. A socket published after that scan is missed
// by it, but the token removal happened before the scan, so re-checking the
// token after addClient catches every revoke the scan could miss.
func (h *Hub) admitClient(client *wsClient, dev *device) bool {
	client.mu.Lock()
	client.deviceID = dev.DeviceID
	client.mu.Unlock()
	h.addClient(client)
	if !h.devices.hasToken(dev.Token) {
		appLog.Infof("device connect refused: device=%s revoked during connect", dev.DeviceID)
		client.closeWithCode(fap.CloseForbidden, "device revoked")
		return false
	}
	// Device-token auth gives the deviceId up front, so a stale prior socket for
	// the same device can be evicted immediately rather than at hello time.
	h.evictOtherDeviceSockets(client, dev.DeviceID)
	return true
}

// ServeWS authenticates (Bearer device token) and upgrades the
// connection, then runs the socket's read/write pumps.
func (h *Hub) ServeWS(w http.ResponseWriter, r *http.Request) {
	dev, ok := h.authenticate(w, r)
	if !ok {
		return
	}

	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		appLog.Errorf("ws upgrade: %v", err)
		return
	}
	client := newWsClient(ws, h, h.clientIPForLog(r))
	// dev is never nil past this point: authenticate() returns ok only with a
	// device, because there is no master key any more (#862). Everything below
	// therefore uses it unconditionally — the `if dev != nil` guards that used
	// to wrap these three sites were dead, and the master-key fallbacks they
	// described (learn the deviceId from the hello instead) no longer exist.
	//
	// The authenticated deviceId is AUTHORITATIVE; the client hello's is
	// self-reported and never replaces it (#3062).
	if !h.admitClient(client, dev) {
		return
	}
	// Name the device. This is the ONLY identity available on a socket that dies
	// before its hello, and those are exactly the ones worth attributing: the
	// deviceID otherwise arrives in the hello frame, which such a socket never
	// sends. Without this, a burst of hello-less connects cannot be pinned to a
	// client from the server at all — which is what pushed the #1713 diagnosis
	// onto client-side logging and a device that was not always reachable.
	//
	// deviceID is an identifier, not a credential — auth is the separate Token
	// (authToken/byTok), which must never be logged.
	//
	// ip answers a question the deviceID cannot: whether a client that started
	// misbehaving BROKE or simply MOVED NETWORK. Those have different owners and
	// different fixes, and telling them apart from the log is what was missing on
	// 2026-08-17/18 (#1728). See clientIPForLog for why it differs from remoteIP.
	clientIP := client.ip
	appLog.Infof("device connected: device=%s ip=%s", dev.DeviceID, clientIP)
	safeGo("ws-writepump", client.writePump)
	connectedAt := time.Now()
	client.readPump() // blocks until the socket closes
	h.noteSocketClosed(client, time.Since(connectedAt))
	// Named for the same reason as the connect line: an unattributed
	// "device disconnected" cannot be paired with its connect in a log where
	// several clients reconnect concurrently.
	appLog.Infof("device disconnected: device=%s ip=%s", dev.DeviceID, clientIP)
}

// helloLessWarnAt is how many CONSECUTIVE hello-less sockets it takes to warn.
// A single one is ordinary (a probe, a racing reconnect); a run of them means
// the app is reaching the server and receiving nothing. At the app's observed
// ~30s reconnect backoff this is a few minutes of dead air before the first
// warning, and it repeats every helloLessWarnAt after that so a long outage
// keeps saying so rather than warning once and going quiet.
const helloLessWarnAt = 5

// helloQuietPeriod is how long the app must go with NO successful handshake
// before a run of hello-less sockets is treated as an outage.
//
// This second condition is load-bearing, and its absence was a defect in the
// first version of this warning. A hello-less 1006 is usually NOT a failure:
// the client aborts a superseded connect attempt with an OkHttp cancel(), which
// tears down TCP with no close frame, so every abandoned attempt reaches us
// looking exactly like a dead socket. Bursts of those are ordinary churn when
// several reconnect triggers fire together, and the 2026-08-16 13:26 burst —
// three aborts then a clean hello 8 seconds later — would have warned on count
// alone. What actually means "the user is getting nothing" is attempts
// continuing while NO hello succeeds, which is what this adds.
const helloQuietPeriod = 5 * time.Minute

// helloWarnBase/helloWarnMax bound how often ONE device's outage warning
// repeats. The first crossing warns immediately; after that the window doubles
// from base to max, and a successful handshake resets it (see WarnLimiter).
//
// A repeat's value decays with the age of the condition — minute two of an
// outage is news, minute ninety is not — so a fixed repeat interval either
// spams a long outage or under-reports a fresh one. The 2026-08-17 outage is
// the worked example: warning every 5th failed connect produced 31 WARN lines
// in 3 hours (82% of ALL warnings in the log), of which about 10 carried
// anything the previous line had not. These bounds turn that into ~5 lines per
// episode plus a recovery line.
//
// Note what is NOT throttled: the client keeps reconnecting at its own cadence
// and the server keeps accepting, counting and recovering at full rate. Only
// the announcing is rationed. Slowing the retry loop would have bought the same
// quiet by trading away reconnection responsiveness, which is the wrong layer.
const (
	helloWarnBase = time.Minute
	helloWarnMax  = 30 * time.Minute
)

// helloState is one device's handshake health.
//
// Keyed PER DEVICE because the fleet-wide version lied in both directions: on
// 2026-08-17 a healthy phone's occasional handshake reset the global run while
// the Mac was dead throughout, and the resulting warning named no device, so it
// read as a fleet outage when half the fleet was fine.
type helloState struct {
	run       int       // consecutive sockets closed without a hello
	lastHello time.Time // when this device last completed a handshake
	outage    bool      // true while this device's outage warning is active
}

// helloStateLocked returns the device's state, creating it on first sight.
// Caller must hold helloMu.
func (h *Hub) helloStateLocked(deviceID string) *helloState {
	if h.helloByDevice == nil {
		h.helloByDevice = map[string]*helloState{}
	}
	st := h.helloByDevice[deviceID]
	if st == nil {
		st = &helloState{}
		h.helloByDevice[deviceID] = st
	}
	return st
}

// helloWarnsLocked returns the warn limiter, creating it on first use so that a
// Hub built as a bare struct literal (as tests do) stays valid. Caller must
// hold helloMu. Tests substitute a clock-injecting limiter before first use.
func (h *Hub) helloWarnsLocked() *flog.WarnLimiter {
	if h.helloWarns == nil {
		h.helloWarns = flog.NewWarnLimiter(helloWarnBase, helloWarnMax)
	}
	return h.helloWarns
}

// noteHelloSeen records a completed handshake for deviceID: it resets that
// device's hello-less run, restarts the quiet-period clock, re-arms the warn
// limiter, and announces recovery if the device was in a warned outage.
//
// The recovery line is the closing half of the alarm, and it is WARN for the
// same reason the alarm is: anyone reading at WARN who sees the outage but
// never the all-clear is worse off than if neither had been logged. It is also
// what makes throttling safe — with both edges recorded, silence is
// unambiguous rather than a choice between "healthy" and "the logger ate it".
func (h *Hub) noteHelloSeen(deviceID string) {
	h.helloMu.Lock()
	st := h.helloStateLocked(deviceID)
	run, outage, prev := st.run, st.outage, st.lastHello
	st.run = 0
	st.outage = false
	st.lastHello = time.Now()
	lim := h.helloWarnsLocked()
	h.helloMu.Unlock()

	lim.Reset(deviceID)
	if !outage {
		return
	}
	down := "since this gateway started"
	if !prev.IsZero() {
		down = "after " + time.Since(prev).Round(time.Second).String()
	}
	appLog.Warnf("app handshakes RECOVERED for device=%s %s and %d consecutive failed connects (#1713)",
		deviceID, down, run)
}

// noteSocketClosed records whether a closing socket ever completed the app-level
// handshake, and warns on a run of failures. This exists because a 3-hour
// near-total app outage on 2026-08-14/15 produced ZERO log lines above DEBUG
// (#1713): the disconnects are DEBUG by design (#888, mobile 1006s are normal)
// and replayTo is DEBUG, so nothing above DEBUG could reveal that the app was
// connecting hundreds of times and receiving nothing.
func (h *Hub) noteSocketClosed(c *wsClient, lifetime time.Duration) {
	c.mu.Lock()
	seen := c.helloSeen
	deviceID := c.deviceID
	c.mu.Unlock()
	if seen {
		return
	}
	h.helloMu.Lock()
	st := h.helloStateLocked(deviceID)
	st.run++
	n := st.run
	last := st.lastHello
	lim := h.helloWarnsLocked()
	h.helloMu.Unlock()

	// closeCode is the discriminator between a client-abandoned attempt and a
	// genuinely killed socket, so it belongs on the same line as the lifetime.
	appLog.Debugf("socket closed without a hello after %s (device=%s, consecutive=%d, close=%q)",
		lifetime.Round(time.Millisecond), deviceID, n, c.closeReason())

	// helloLessWarnAt is now an ENTRY condition, not a repeat interval: it
	// decides when a run first becomes worth reporting, and the limiter decides
	// how often to say so afterwards. Repeating on every Nth failure made the
	// line count scale with how hard the client retried.
	if n < helloLessWarnAt {
		return
	}
	// Only an outage if attempts keep coming while nothing succeeds. A recent
	// hello means the app IS getting through and these are abandoned attempts.
	if !last.IsZero() {
		if quiet := time.Since(last); quiet < helloQuietPeriod {
			// Kept on the count so ordinary supersession churn does not multiply
			// this DEBUG line by the retry rate either.
			if n%helloLessWarnAt == 0 {
				appLog.Debugf("%d consecutive hello-less sockets for device=%s, but a handshake "+
					"succeeded %s ago — treating as supersession churn, not an outage (#1713)",
					n, deviceID, quiet.Round(time.Second))
			}
			return
		}
	}
	emit, dropped := lim.Allow(deviceID)
	h.helloMu.Lock()
	h.helloStateLocked(deviceID).outage = true
	h.helloMu.Unlock()
	if !emit {
		return
	}
	since := "since this gateway started"
	if !last.IsZero() {
		since = "for " + time.Since(last).Round(time.Second).String()
	}
	// Naming the suppressed count keeps the throttle honest: a reader can tell
	// that lines were dropped, so a gap never has to be read as either health
	// or a broken logger.
	andMore := ""
	if dropped > 0 {
		andMore = fmt.Sprintf(" (%d further failed connects since the last of these lines)", dropped)
	}
	appLog.Warnf("%d consecutive app connects from device=%s closed without completing the "+
		"handshake and NO handshake has succeeded %s — the app is reaching the server but "+
		"receiving nothing%s (#1713)", n, deviceID, since, andMore)
}

// closeReason reports why this socket's read loop ended ("" if it has not).
func (c *wsClient) closeReason() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closeErr
}
