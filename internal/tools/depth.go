package tools

// Depth mode (#2588): a conversation fans out into leaf branches the user
// talks to one by one, one leaf at a time inside the starting (root) app conversation.
//
// A node is a forked branch session (branch type "depth") whose app output a
// leaf view routes into the root conversation, tagged with the node's leaf id
// (internal/app/depth.go). A node reports ONCE (depth_report); when every
// child of a fan-out has reported, been dismissed or lost, the parent gets ONE
// injected [DEPTH RESULTS] turn and carries on. The tree lives as small
// records in agent_metadata (key depth:<session key>), so it survives
// restarts; DepthManager.Restore rebuilds the leaf views and finishes what the
// last process could not.
//
// Design: /home/foci/clutch/notes/2588-design.md (§2 model, §3 pieces).

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"foci/internal/fap"
	"foci/internal/log"
	"foci/internal/session"
)

var depthLog = log.NewComponentLogger("depth")

// depthMetaPrefix heads the agent_metadata key of each persisted depth node.
const depthMetaPrefix = "depth:"

// depthApprovalLevel is the deepest level a node may fan out from without the
// user's approval (ruling 14:46): a fan-out from a node at this level or
// deeper waits for Approve / Deny.
const depthApprovalLevel = 5

// depthRetention is how long a finished tree's records are kept: a tree whose
// nodes are all done and untouched for longer is deleted at startup (its
// reports stay in the root's transcript).
const depthRetention = 30 * 24 * time.Hour

// depthCostTTL bounds how often one node's spend is re-read from the ledger
// for the feed, which is re-sent on every leaf message.
const depthCostTTL = 30 * time.Second

// Node states: the persisted ones of fap.DepthState*.
const (
	depthActive    = fap.DepthStateActive
	depthFanned    = fap.DepthStateFanned
	depthReported  = fap.DepthStateReported
	depthDismissed = fap.DepthStateDismissed
	depthSide      = fap.DepthStateSide
	depthLost      = fap.DepthStateLost
	depthDropped   = fap.DepthStateDropped
)

// DepthAckText is the turn the feed's Ack (the client's "Complete" button) runs on a
// leaf. Complete means the user agrees: what the leaf recommended is their decision,
// and the leaf carries it out itself rather than only telling its parent.
const DepthAckText = "The user pressed Complete on this leaf: 👍 they agree. If this leaf recommended or proposed something, that is now their decision: do it now, in this same turn, then report with foci_depth_report what you did. If the work is more than a quick step, start a background spawn to do it and report at once, naming the spawn: its result passes to your parent. If only the parent can do it, report the decision so that the parent acts on it. If you proposed nothing, report what you have. Do not ask anything further."

// DepthSurface is the app side of depth mode (app.DepthSurface).
type DepthSurface interface {
	// RootBound reports whether rootKey has an app conversation of its own.
	RootBound(rootKey string) bool
	// RegisterLeaf binds branchKey to leaf leafID's own app conversation
	// under rootKey's (#2611): convID, or a new one when "" (the first
	// registration). Returns the conversation id. UnregisterLeaf drops the
	// hooks; the conversation and its history stay.
	RegisterLeaf(rootKey, branchKey, leafID, title, convID string) (string, error)
	UnregisterLeaf(branchKey string)
	// PushFeed sends the whole tree to rootKey's conversation.
	PushFeed(rootKey, rootState string, nodes []fap.DepthNode)
	// ShowQuestion opens a leaf's conversation with its question to the user,
	// shown as the leaf agent's first message (#2617).
	ShowQuestion(branchKey, text string)
	// A task leaf (#2998) has no Show call: its task goes to the leaf agent
	// only, and its first visible message is its own reply (#3095).
	// LeafBusy reports whether the leaf on branchKey has a turn running.
	LeafBusy(branchKey string) bool
}

// DepthDeps is what a DepthManager needs from the gateway.
type DepthDeps struct {
	AgentID string
	// Enabled is the live [depth] enabled switch (#2603); nil = always on.
	// While it is off the tools refuse, a parked approval answered Approve is
	// refused, and Restore waits for OnEnable.
	Enabled func() bool
	Store   SpawnStore
	Surface DepthSurface
	// Sessions forks the caller into each leaf (ForkSession).
	Sessions SessionBrancher
	// CanBranch reports whether the agent's backend can fork a conversation.
	CanBranch func() bool
	// SetNoCompact marks a node's branch no_compact (§3.9).
	SetNoCompact func(sessionKey string, value bool)
	// OrientationTemplate is the resolved leaf orientation; its {report_rule}
	// takes each leaf's own orientation text.
	OrientationTemplate string
	// RunTurn queues text as an injected turn on sessionKey whose output goes
	// to that session's app binding (a leaf's goes to its item). started runs
	// when the turn begins; done(true) once it ran, done(false) when the inbox
	// refused it (shutdown, full inbox). A question leaf never gets one at
	// creation (#2617): its first turn is the user's reply to its question. A
	// task leaf's first turn is its task (#2998). Nil = task leaves refused.
	RunTurn func(sessionKey, text, trigger string, started func(), done func(ran bool))
	// TakeUndelivered returns, and forgets, the inputs written to a leaf's
	// backend that it never consumed, so a resumed task turn carries them
	// (as Spawner deps). Nil = none.
	TakeUndelivered func(branchKey string) []string
	// MaxConcurrent bounds how many task leaves run their task turn at once
	// (the live max_concurrent_spawns), so a wide fan-out does not start every
	// backend in the same second; the rest wait their turn, shown as working.
	// Nil or <= 0 = no bound.
	MaxConcurrent func() int
	// Notifier delivers the [DEPTH RESULTS] fan-in durably (InjectToAgentThen).
	Notifier *AsyncNotifier
	// CancelAsk ends every foci_ask of the session (the one on screen and any
	// queued behind it) and takes its prompt off the user's screen, so nothing
	// can answer into a leaf that is closing (#3000). tell: the agent is told
	// its ask was cancelled (Ack, Dismiss, reset); a leaf that reported itself
	// is not, as nothing is listening for it and the notice would start a turn
	// outside the tree.
	CancelAsk func(sessionKey string, tell bool)
	// StopTurn stops the session's running turn, if any (Dismiss, reset).
	StopTurn func(sessionKey string)
	// CostUSD returns a session's spend so far; ok=false when unknown.
	CostUSD func(sessionKey string) (usd float64, ok bool)
	// ContextTokens returns a session's current context size (0 = unknown).
	ContextTokens func(sessionKey string) int
	// CanResume reports whether a branch still has a conversation to continue.
	CanResume func(branchKey string) bool
	// Approve asks the user, in sessionKey's chat (a leaf's item), to approve
	// a fan-out; cb runs once with the answer. Nil = approval impossible: deep
	// fan-outs are refused.
	Approve func(sessionKey, promptID, text string, cb func(approved bool)) error
	// Now is the clock; nil = time.Now.
	Now func() time.Time
	// OnHandover runs after each point where the owner of a node's spawns
	// may change (#2624, #3206): a node reported or dismissed, a fan-in turn
	// taken, a reset, a restore, depth mode turned off (#2628, OnDisable) or
	// back on. The spawner re-reads every spawn's owner, moves what the app
	// shows, and delivers the results it held (Spawner.Reown). Nil = none.
	OnHandover func()
	// TakeHeld takes the spawn results held for fanParent's fan-in, to go
	// inside its [DEPTH RESULTS] after each leaf's report (#3447,
	// Spawner.TakeHeldForFanIn); commit clears them once the message is
	// persisted. Nil = none.
	TakeHeld func(fanParent string) (held []HeldFanInResult, commit func())
	// AwaitingApproval returns the labels of the shell jobs sessionKey
	// started that wait for the user's approval (#3417,
	// Spawner.ShellJobsAwaitingApproval), and of the scheduled checks whose
	// approval request is in its chat (#3504): depth_report is refused while
	// there are any, as their prompt is in the leaf's chat, which reporting
	// closes. Nil = none.
	AwaitingApproval func(sessionKey string) []string
	// UsageHold reports whether sessionKey's account is in a usage hold (or
	// stop), and when it lifts (zero = unknown) (#3256, #3214): a leaf's turn
	// waits for the lift then, and status and fan-out say so. Nil = never.
	UsageHold func(sessionKey string) (held bool, liftAt time.Time)
}

// usageHold reports sessionKey's usage hold by the deps (#3256).
func (m *DepthManager) usageHold(sessionKey string) (bool, time.Time) {
	if m.deps.UsageHold == nil {
		return false, time.Time{}
	}
	return m.deps.UsageHold(sessionKey)
}

// depthHoldUntil names when a usage hold lifts, for an agent to read.
func depthHoldUntil(liftAt time.Time) string {
	if liftAt.IsZero() {
		return "until it lifts"
	}
	return "until " + liftAt.Local().Format("Mon 2 Jan 15:04 MST")
}

// depthLeafSpec is one leaf a fan-out asks for. Prompt is the leaf's opening
// text, Opening how it opens (#2998):
//   - a question (Opening ""): the message the caller would otherwise have
//     sent the user for that point, shown as the leaf's first agent message
//     (#2617); the leaf runs no turn until the user answers. The tool takes it
//     as "question" ("prompt" is still read, and is the stored name).
//   - a task (Opening "task"): a message TO the leaf agent, which runs its
//     first turn on it at once. The user never sees the task (#3095): the
//     leaf's reply is its first visible message. The tool takes it as "task".
type depthLeafSpec struct {
	Title       string `json:"title"`
	Prompt      string `json:"prompt"`
	Question    string `json:"question,omitempty"`
	Task        string `json:"task,omitempty"`
	Opening     string `json:"opening,omitempty"`
	Orientation string `json:"orientation,omitempty"`
}

// depthOpenTask is depthNode.Opening (and depthLeafSpec.Opening) of a leaf
// that opens with a task to the leaf agent (#2998); "" is a question to the
// user, the default.
const depthOpenTask = "task"

// normalize folds Question or Task into Prompt and sets Opening. A leaf that
// gives both is refused: the caller must choose who speaks first.
func (l *depthLeafSpec) normalize() error {
	q, t := strings.TrimSpace(l.Question) != "", strings.TrimSpace(l.Task) != ""
	switch {
	case q && t:
		return fmt.Errorf("give a question (to the user) or a task (to the leaf), not both")
	case t:
		l.Prompt, l.Opening = l.Task, depthOpenTask
	case q:
		l.Prompt, l.Opening = l.Question, ""
	case l.Opening != depthOpenTask:
		l.Opening = "" // the older "prompt" alone is a question
	}
	l.Question, l.Task = "", ""
	return nil
}

// depthCallMarker names the fan-out call in a parent's transcript: the API and
// MCP tool (depth_fanout) and the shell function (foci_depth_fanout) both
// contain it.
const depthCallMarker = "depth_fanout"

// depthOpeningRuleVar is the leaf orientation's placeholder for how this leaf
// opened (#2998), filled per leaf by openingRule.
const depthOpeningRuleVar = "{opening_rule}"

// openingRule tells a leaf how it opened: with its own question to the user,
// or with a task to it.
func openingRule(opening string) string {
	if opening == depthOpenTask {
		return "- This leaf opened with a TASK for you: the message after this orientation. The user does NOT see it: your reply is the first message they see in this leaf. Do that work now, then give the user your result here as one message that stands on its own, saying what you were asked to look at. Then discuss ONLY that point with them. Other leaves have the others."
	}
	return "- This leaf opened with your own message to the user (the last agent message above, or the opening below); what follows this orientation is their reply. Discuss ONLY that point. Other leaves have the others."
}

// depthTaskReady is a task leaf's opening agent text (#2998): the fork keeps
// the user/agent alternation (the API transport repairs two user messages in a
// row) and the task follows as the next user message.
const depthTaskReady = "Ready for this leaf's task."

// leafOpening is how leaf c's fork ends (#2617): the parent's fan-out call
// answered, then c's question as the leaf agent's own message. Fallback carries
// the question on the user's first reply where the backend cannot write that.
// A task leaf (#2998) ends on a short ready line instead, and needs no
// fallback: its task is its first user message.
func leafOpening(c *depthNode, leaves int) *session.BranchOpening {
	if c.Opening == depthOpenTask {
		return &session.BranchOpening{
			CallMarker: depthCallMarker,
			ToolResult: fmt.Sprintf("Fanned out into %d leaves. This conversation is the leaf %q. Its task follows as the next message.", leaves, c.Title),
			AgentText:  depthTaskReady,
		}
	}
	return &session.BranchOpening{
		CallMarker: depthCallMarker,
		ToolResult: fmt.Sprintf("Fanned out into %d leaves. This conversation is the leaf %q.", leaves, c.Title),
		AgentText:  c.Prompt,
		Fallback: "### Your opening message\n" +
			"You opened this leaf by sending the user the message between the lines below; they saw it as yours, and the text after this orientation is their reply.\n\n" +
			"---\n" + c.Prompt + "\n---",
	}
}

// depthApproval is a fan-out waiting for the user's approval (level > 5).
type depthApproval struct {
	PromptID    string          `json:"prompt_id"`
	Leaves      []depthLeafSpec `json:"leaves"`
	Orientation string          `json:"orientation,omitempty"`
}

// depthClaim is one entry of a tree's claims board (ruling 3).
type depthClaim struct {
	Node string    `json:"node"`
	Text string    `json:"text"`
	At   time.Time `json:"at"`
}

// depthNode is the persisted record of one node. The root (the chat that first
// fanned out) is a node too, with no LeafID and Level 0.
type depthNode struct {
	Key    string `json:"key"`               // the node's session key
	LeafID string `json:"leaf_id,omitempty"` // "" for the root
	ConvID string `json:"conv_id,omitempty"` // the leaf's own app conversation (#2611); "" for the root
	Tree   string `json:"tree"`              // the root's session key (the root conversation)
	// TreeID names the tree the node belongs to (#2614): each fan-out from
	// the root starts a new one, so a root chat holds a series of trees, of
	// which only the root's current one (the root's own TreeID) is live.
	// Nested fan-outs inherit their parent's. "" = a record from before
	// #2614 (restore splits those, legacySplitLocked).
	TreeID string `json:"tree_id,omitempty"`
	Parent string `json:"parent,omitempty"` // the parent node's session key
	Level  int    `json:"level"`
	Title  string `json:"title,omitempty"`
	Prompt string `json:"prompt,omitempty"`
	// Opening is how the leaf opened (#2998): depthOpenTask, or "" for a
	// question to the user.
	Opening     string    `json:"opening,omitempty"`
	Orientation string    `json:"orientation,omitempty"`
	State       string    `json:"state"`
	Report      string    `json:"report,omitempty"`
	Created     time.Time `json:"created"`
	Updated     time.Time `json:"updated"`
	ReportedAt  time.Time `json:"reported_at,omitempty"`
	// Reason says why a node is lost or dropped.
	Reason string `json:"reason,omitempty"`

	// TaskStarted: a task leaf's task turn began running (#2998). A restart
	// runs a task whose turn never started (it never reached the backend); one
	// that started and is not TaskDone is resumed, not run again as a fresh
	// task.
	TaskStarted bool `json:"task_started,omitempty"`
	// TaskDone: the task turn (or its resume after a restart) ran to its end.
	// A restart that finds it started and not done resumes it (#2998).
	TaskDone bool `json:"task_done,omitempty"`
	// TaskResumes counts the restarts that resumed the task turn.
	TaskResumes int `json:"task_resumes,omitempty"`
	// ResumeInputs are the inputs the leaf's backend never consumed, taken
	// at restore for the resumed task turn (#3099). They stay here until that
	// turn gets its slot, so a second restart during the wait keeps them.
	ResumeInputs []string `json:"resume_inputs,omitempty"`
	// AckPending: the user acknowledged; the report has not landed yet.
	AckPending      bool      `json:"ack_pending,omitempty"`
	AckAt           time.Time `json:"ack_at,omitempty"`
	AckTurnStarted  bool      `json:"ack_turn_started,omitempty"`
	LastLine        string    `json:"last_line,omitempty"`
	LastLineAt      time.Time `json:"last_line_at,omitempty"`
	ContextAtFanout int       `json:"context_at_fanout,omitempty"`

	// Children are the session keys of the node's CURRENT fan-out.
	Children []string `json:"children,omitempty"`
	// Results is a [DEPTH RESULTS] message the node has not taken yet; a
	// restart delivers it.
	Results string `json:"results,omitempty"`
	// ResultsTaken marks that the node's turn has taken Results (the turn
	// began, or it was steered into one) but has not ended yet, so Results
	// is still kept for a restart. The leaves' report has reached the node
	// then: their spawns are its from that moment (#3447). In memory only:
	// after a restart Results is delivered again and taken anew.
	ResultsTaken bool           `json:"-"`
	Approval     *depthApproval `json:"approval,omitempty"`
	// Claims is the tree's claims board (root only).
	Claims []depthClaim `json:"claims,omitempty"`
}

// done reports whether a node counts as finished for its parent's fan-in.
func (n *depthNode) done() bool {
	switch n.State {
	case depthReported, depthDismissed, depthLost, depthDropped, depthSide:
		return true
	}
	return false
}

// DepthManager owns one agent's depth-mode trees.
type DepthManager struct {
	deps DepthDeps

	mu     sync.Mutex
	nodes  map[string]*depthNode // session key → node
	queued map[string]int        // session key → turns queued by the manager, not yet ended
	costs  map[string]depthCost  // session key → cached spend
	// tasksRunning counts task turns running under MaxConcurrent;
	// tasksWaiting holds, in order, the task leaves waiting for a slot.
	tasksRunning int
	tasksWaiting []string
	// fanning marks a parent whose fan-in is being built (between its state
	// leaving fanned and its Results being set), so SpawnRoute holds its
	// children's spawns through that gap too.
	fanning  map[string]bool
	restored bool
	// restoreDue is set by the startup Restore call: from then on, turning
	// depth mode on (OnEnable) runs the restore it skipped while off.
	restoreDue bool

	// handoverMu guards handoverCh, the channel the next handover point
	// closes (HandoverSignal, #2647). Apart from mu: handover runs with mu
	// free, and a waiter reads it before taking mu for the route.
	handoverMu sync.Mutex
	handoverCh chan struct{}
}

type depthCost struct {
	text string
	at   time.Time
}

// NewDepthManager builds an agent's depth manager and registers it for the app
// hub's callbacks (DepthDispatch).
func NewDepthManager(deps DepthDeps) *DepthManager {
	m := &DepthManager{
		deps:    deps,
		nodes:   make(map[string]*depthNode),
		queued:  make(map[string]int),
		costs:   make(map[string]depthCost),
		fanning: make(map[string]bool),
	}
	registerDepthManager(deps.AgentID, m)
	return m
}

// Enabled reports the live [depth] enabled switch.
func (m *DepthManager) Enabled() bool {
	return m.deps.Enabled == nil || m.deps.Enabled()
}

// OnEnable is called when [depth] enabled turns on (#2603): it restores the
// persisted trees a startup Restore skipped while depth mode was off. Before
// that startup point (the platforms may not be up) and after a restore it
// does nothing.
func (m *DepthManager) OnEnable() {
	m.mu.Lock()
	due := m.restoreDue
	m.mu.Unlock()
	if due {
		m.restore()
		return
	}
	// Turning depth back on can hold again what was handed over while it
	// was off (SpawnRoute), so spawn owners are re-read (#3206).
	m.handover()
}

// OnDisable is called when [depth] enabled turns off (#2628): no fan-in can
// happen while it is off, so the spawn results held for one are released at
// once to the first open node up their tree (SpawnRoute holds nothing while
// off).
func (m *DepthManager) OnDisable() {
	m.handover()
}

func (m *DepthManager) now() time.Time {
	if m.deps.Now != nil {
		return m.deps.Now()
	}
	return time.Now()
}

func newDepthID(prefix string) string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:])
}

// --- persistence ---

// registerLeaf binds node key's leaf conversation through the surface (a
// first registration mints it) and records the conversation id on the node.
// A node from before #2611 has none, so its first restore mints one: its
// earlier exchange stays in the root conversation's history.
func (m *DepthManager) registerLeaf(key string) {
	m.mu.Lock()
	n := m.nodes[key]
	if n == nil {
		m.mu.Unlock()
		return
	}
	tree, leafID, title, conv := n.Tree, n.LeafID, n.Title, n.ConvID
	m.mu.Unlock()
	id, err := m.deps.Surface.RegisterLeaf(tree, key, leafID, title, conv)
	if err != nil {
		depthLog.Warnf("register leaf %s (tree %s): %v", key, tree, err)
		return
	}
	if id == conv {
		return
	}
	m.mu.Lock()
	n = m.nodes[key]
	var rec []depthNode
	if n != nil {
		n.ConvID = id
		rec = append(rec, *n)
	}
	m.mu.Unlock()
	m.persist(rec...)
}

// persist writes the given nodes' records (snapshots taken under m.mu).
func (m *DepthManager) persist(recs ...depthNode) {
	if m.deps.Store == nil {
		return
	}
	for _, r := range recs {
		b, err := json.Marshal(r)
		if err != nil {
			depthLog.Errorf("encode node %s: %v", r.Key, err)
			continue
		}
		if err := m.deps.Store.SetAgentMetadata(m.deps.AgentID, depthMetaPrefix+r.Key, string(b)); err != nil {
			depthLog.Errorf("persist node %s: %v", r.Key, err)
		}
	}
}

func (m *DepthManager) forget(keys ...string) {
	if m.deps.Store == nil {
		return
	}
	for _, k := range keys {
		if err := m.deps.Store.DeleteAgentMetadata(m.deps.AgentID, depthMetaPrefix+k); err != nil {
			depthLog.Warnf("delete node %s: %v", k, err)
		}
	}
}

// snap copies nodes under m.mu for persist.
func snap(ns ...*depthNode) []depthNode {
	out := make([]depthNode, 0, len(ns))
	for _, n := range ns {
		if n != nil {
			c := *n
			c.Children = append([]string(nil), n.Children...)
			c.Claims = append([]depthClaim(nil), n.Claims...)
			c.ResumeInputs = append([]string(nil), n.ResumeInputs...)
			out = append(out, c)
		}
	}
	return out
}

// --- tree queries (m.mu held) ---

// treeNodesLocked is one tree (#2614): the root of the root conversation tree
// and the nodes of its tree treeID, oldest first.
func (m *DepthManager) treeNodesLocked(tree, treeID string) []*depthNode {
	var out []*depthNode
	for _, n := range m.nodes {
		if n.Tree == tree && (n.Key == tree || n.TreeID == treeID) {
			out = append(out, n)
		}
	}
	sortDepthNodes(out)
	return out
}

// rootNodesLocked is every node of the root conversation tree, of all its
// trees (reset, restore).
func (m *DepthManager) rootNodesLocked(tree string) []*depthNode {
	var out []*depthNode
	for _, n := range m.nodes {
		if n.Tree == tree {
			out = append(out, n)
		}
	}
	sortDepthNodes(out)
	return out
}

// currentTreeLocked is the id of the root conversation tree's live tree.
func (m *DepthManager) currentTreeLocked(tree string) string {
	if r := m.nodes[tree]; r != nil {
		return r.TreeID
	}
	return ""
}

func sortDepthNodes(out []*depthNode) {
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Created.Equal(out[j].Created) {
			return out[i].Created.Before(out[j].Created)
		}
		return out[i].Key < out[j].Key
	})
}

func (m *DepthManager) leafLocked(tree, leafID string) *depthNode {
	for _, n := range m.nodes {
		if n.Tree == tree && n.LeafID == leafID && leafID != "" {
			return n
		}
	}
	return nil
}

// --- feed ---

// pushFeed sends tree's whole state to its root conversation.
func (m *DepthManager) pushFeed(tree string) {
	if m.deps.Surface == nil || tree == "" {
		return
	}
	m.mu.Lock()
	ns := m.treeNodesLocked(tree, m.currentTreeLocked(tree))
	root := m.nodes[tree]
	type row struct {
		n      depthNode
		parent string
		queued bool
	}
	rows := make([]row, 0, len(ns))
	for _, n := range ns {
		if n.LeafID == "" {
			continue
		}
		var parentLeaf string
		if p := m.nodes[n.Parent]; p != nil {
			parentLeaf = p.LeafID
		}
		rows = append(rows, row{n: *n, parent: parentLeaf, queued: m.queued[n.Key] > 0})
	}
	rootState := depthActive
	if root != nil {
		rootState = root.State
	}
	m.mu.Unlock()

	nodes := make([]fap.DepthNode, 0, len(rows))
	for _, r := range rows {
		n := r.n
		dn := fap.DepthNode{
			LeafID:         n.LeafID,
			ConversationID: n.ConvID,
			ParentLeafID:   r.parent,
			Title:          n.Title,
			Level:          n.Level,
			State:          n.State,
			AckPending:     n.AckPending && n.State == depthActive,
			LastLine:       n.LastLine,
			CostText:       m.costText(n.Key),
			UpdatedMs:      n.Updated.UnixMilli(),
		}
		if n.State == depthActive && !n.AckPending && !r.queued && !m.deps.Surface.LeafBusy(n.Key) {
			dn.WaitingForUser = true
		}
		if n.done() {
			dn.ReportPreview = depthPreview(n.reportLine(), 240)
		}
		nodes = append(nodes, dn)
	}
	m.deps.Surface.PushFeed(tree, rootState, nodes)
}

// reportLine is what a done node handed (or failed to hand) its parent.
func (n *depthNode) reportLine() string {
	switch n.State {
	case depthDismissed:
		return "(cancelled by the user)"
	case depthLost:
		return "(lost: " + n.Reason + ")"
	case depthDropped:
		return "(dropped by reset)"
	}
	return n.Report
}

func depthPreview(s string, max int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) > max {
		return string(r[:max]) + "…"
	}
	return string(r)
}

// costText is the node's spend, e.g. "$0.31", or "" when unknown.
func (m *DepthManager) costText(key string) string {
	if m.deps.CostUSD == nil {
		return ""
	}
	now := m.now()
	m.mu.Lock()
	c, ok := m.costs[key]
	m.mu.Unlock()
	if ok && now.Sub(c.at) < depthCostTTL {
		return c.text
	}
	text := ""
	if usd, ok := m.deps.CostUSD(key); ok {
		text = fmt.Sprintf("$%.2f", usd)
	}
	m.mu.Lock()
	m.costs[key] = depthCost{text: text, at: now}
	m.mu.Unlock()
	return text
}

// --- fan-out ---

// fanout implements depth_fanout for caller.
func (m *DepthManager) fanout(ctx context.Context, caller string, leaves []depthLeafSpec, orientation string) (string, error) {
	if caller == "" {
		return "", fmt.Errorf("depth_fanout: no session in context")
	}
	if len(leaves) == 0 {
		return "", fmt.Errorf("depth_fanout: give at least one leaf")
	}
	tasks := 0
	for i := range leaves {
		if err := leaves[i].normalize(); err != nil {
			return "", fmt.Errorf("depth_fanout: leaf %d: %w", i+1, err)
		}
		if strings.TrimSpace(leaves[i].Title) == "" || strings.TrimSpace(leaves[i].Prompt) == "" {
			return "", fmt.Errorf("depth_fanout: leaf %d needs a title and a question or a task", i+1)
		}
		if leaves[i].Opening == depthOpenTask {
			tasks++
		}
	}
	if tasks > 0 && m.deps.RunTurn == nil {
		return "", fmt.Errorf("depth_fanout: this agent cannot start a leaf's turn from a task here, so no leaf was made; give those leaves a question to the user instead")
	}
	if m.deps.CanBranch != nil && !m.deps.CanBranch() {
		return "", fmt.Errorf("depth_fanout: this agent's backend cannot fork a conversation, which depth mode needs")
	}

	m.mu.Lock()
	n := m.nodes[caller]
	m.mu.Unlock()
	if n == nil {
		if m.deps.Surface == nil || !m.deps.Surface.RootBound(caller) {
			return "", fmt.Errorf("depth_fanout: depth mode starts only from an app conversation (this session has none); fan-out from Telegram, Discord or a headless session is not supported")
		}
	} else {
		switch n.State {
		case depthActive:
		case depthFanned:
			return "", fmt.Errorf("depth_fanout: you are already waiting on leaves; a second fan-out has to wait for their [DEPTH RESULTS]")
		default:
			return "", fmt.Errorf("depth_fanout: this thread is outside the tree (%s); it cannot fan out", n.State)
		}
		if n.Approval != nil {
			return "", fmt.Errorf("depth_fanout: a fan-out of yours is already waiting for the user's approval; end your turn")
		}
	}

	level := 0
	if n != nil {
		level = n.Level
	}
	if n != nil && n.LeafID != "" && level >= depthApprovalLevel {
		return m.requestApproval(caller, leaves, orientation)
	}
	return m.doFanout(ctx, caller, leaves, orientation)
}

// requestApproval parks a fan-out from a level-5+ node until the user answers.
func (m *DepthManager) requestApproval(caller string, leaves []depthLeafSpec, orientation string) (string, error) {
	if m.deps.Approve == nil {
		return "", fmt.Errorf("depth_fanout: the tree is %d levels deep and the user cannot be asked to approve more here", depthApprovalLevel)
	}
	ap := &depthApproval{PromptID: newDepthID("depthok-"), Leaves: leaves, Orientation: orientation}
	m.mu.Lock()
	n := m.nodes[caller]
	if n == nil {
		m.mu.Unlock()
		return "", fmt.Errorf("depth_fanout: node gone")
	}
	n.Approval = ap
	n.Updated = m.now()
	rec := snap(n)
	m.mu.Unlock()
	m.persist(rec...)
	if err := m.presentApproval(caller, ap); err != nil {
		m.mu.Lock()
		if n := m.nodes[caller]; n != nil {
			n.Approval = nil
			rec = snap(n)
		}
		m.mu.Unlock()
		m.persist(rec...)
		return "", fmt.Errorf("depth_fanout: could not ask the user to approve: %w", err)
	}
	return fmt.Sprintf("Your fan-out into %d leaves is pending the user's approval (the tree is past %d levels). End your turn; you will be told the answer.", len(leaves), depthApprovalLevel), nil
}

func (m *DepthManager) presentApproval(caller string, ap *depthApproval) error {
	m.mu.Lock()
	n := m.nodes[caller]
	if n == nil {
		m.mu.Unlock()
		return fmt.Errorf("node gone")
	}
	ns := m.treeNodesLocked(n.Tree, n.TreeID)
	leaves, maxLevel := 0, 0
	for _, x := range ns {
		if x.LeafID != "" {
			leaves++
		}
		if x.Level > maxLevel {
			maxLevel = x.Level
		}
	}
	m.mu.Unlock()
	text := fmt.Sprintf("This leaf wants to fan out again into %d leaves. The tree already has %d leaves across %d levels. Approve or deny?", len(ap.Leaves), leaves, maxLevel)
	return m.deps.Approve(caller, ap.PromptID, text, func(ok bool) { m.resolveApproval(caller, ap.PromptID, ok) })
}

// resolveApproval runs or drops a parked fan-out on the user's answer, and
// tells the requester.
func (m *DepthManager) resolveApproval(caller, promptID string, approved bool) {
	m.mu.Lock()
	n := m.nodes[caller]
	if n == nil || n.Approval == nil || n.Approval.PromptID != promptID {
		m.mu.Unlock()
		return
	}
	ap := *n.Approval
	n.Approval = nil
	n.Updated = m.now()
	rec := snap(n)
	m.mu.Unlock()
	m.persist(rec...)
	if approved && !m.Enabled() {
		m.runTurn(caller, "[DEPTH] The user approved your fan-out, but depth mode has since been turned off, so it did not run; you stay a leaf. Carry on with your point.")
		return
	}
	if !approved {
		m.runTurn(caller, "[DEPTH] Fan-out denied by the user; you stay a leaf. Carry on with your point.")
		return
	}
	msg, err := m.doFanout(context.Background(), caller, ap.Leaves, ap.Orientation)
	if err != nil {
		m.runTurn(caller, "[DEPTH] The user approved your fan-out, but it failed: "+err.Error())
		return
	}
	m.runTurn(caller, "[DEPTH] The user approved your fan-out. "+msg)
}

// doFanout forks caller into one branch per leaf and starts each leaf.
func (m *DepthManager) doFanout(ctx context.Context, caller string, leaves []depthLeafSpec, orientation string) (string, error) {
	if m.deps.Sessions == nil {
		return "", fmt.Errorf("depth_fanout: no session brancher")
	}
	// Fork every leaf first, so a failed fork leaves the caller untouched.
	type forked struct {
		spec depthLeafSpec
		key  string
	}
	var made []forked
	for _, l := range leaves {
		orient := l.Orientation
		if orient == "" {
			orient = orientation
		}
		tmpl := strings.ReplaceAll(m.deps.OrientationTemplate, session.ReportRuleVar, orient)
		tmpl = strings.ReplaceAll(tmpl, depthOpeningRuleVar, openingRule(l.Opening))
		bk, ok, err := m.deps.Sessions.ForkSession(ctx, caller, BranchOptions{
			NoResetHook:         true,
			BranchType:          "depth",
			OrientationTemplate: tmpl,
			Opening:             leafOpening(&depthNode{Title: strings.TrimSpace(l.Title), Prompt: l.Prompt, Opening: l.Opening}, len(leaves)),
		})
		if err != nil {
			return "", fmt.Errorf("depth_fanout: fork for %q: %w", l.Title, err)
		}
		if !ok {
			return "", fmt.Errorf("depth_fanout: the backend could not fork this session (has it started yet?)")
		}
		made = append(made, forked{spec: l, key: bk})
	}
	ctxTokens := 0
	if m.deps.ContextTokens != nil {
		ctxTokens = m.deps.ContextTokens(caller)
	}

	now := m.now()
	m.mu.Lock()
	parent := m.nodes[caller]
	if parent == nil {
		// The caller's first fan-out makes it a tree root.
		parent = &depthNode{Key: caller, Tree: caller, State: depthActive, Created: now}
		m.nodes[caller] = parent
	}
	if parent.State != depthActive {
		m.mu.Unlock()
		return "", fmt.Errorf("depth_fanout: you are no longer able to fan out (%s)", parent.State)
	}
	tree := parent.Tree
	if parent.LeafID == "" {
		// Each fan-out from the root is a tree of its own (#2614): the
		// earlier ones, all finished, drop out of the feed, status and
		// claims board. Their records stay until they expire.
		parent.TreeID = newDepthID("tree-")
		parent.Claims = nil
	}
	var children []*depthNode
	for i, f := range made {
		c := &depthNode{
			Key: f.key, LeafID: newDepthID("leaf-"), Tree: tree, TreeID: parent.TreeID, Parent: caller,
			Level: parent.Level + 1, Title: strings.TrimSpace(f.spec.Title), Prompt: f.spec.Prompt,
			Opening: f.spec.Opening, Orientation: f.spec.Orientation, State: depthActive,
			// Distinct creation stamps keep the feed in the order asked for.
			Created: now.Add(time.Duration(i) * time.Microsecond), Updated: now,
		}
		m.nodes[f.key] = c
		children = append(children, c)
	}
	parent.State = depthFanned
	parent.Children = parent.Children[:0]
	for _, c := range children {
		parent.Children = append(parent.Children, c.Key)
	}
	// parent.Results stays: results of an earlier fan-out still queued behind
	// this turn, or the very [DEPTH RESULTS] turn now fanning out again, are
	// cleared by their own delivery (#2873).
	parent.ContextAtFanout = ctxTokens
	parent.Updated = now
	recs := snap(append([]*depthNode{parent}, children...)...)
	m.mu.Unlock()
	m.persist(recs...)

	var tasks []string
	for _, c := range children {
		if m.deps.SetNoCompact != nil {
			m.deps.SetNoCompact(c.Key, true)
		}
		if m.deps.Surface != nil {
			m.registerLeaf(c.Key)
			// A task leaf shows the user nothing yet (#3095, Dick
			// 2026-11-13): its first visible message is its reply.
			if c.Opening != depthOpenTask {
				m.deps.Surface.ShowQuestion(c.Key, c.Prompt)
			}
		}
		if c.Opening == depthOpenTask {
			tasks = append(tasks, c.Key)
		}
	}
	// A question leaf runs no turn now (#2617): its fork ends on its
	// question, and its first turn is the user's reply. A task leaf (#2998)
	// runs its task at once; it is counted as running before the feed goes
	// out, so the app never shows it waiting for the user.
	m.mu.Lock()
	for _, k := range tasks {
		m.queued[k]++
	}
	m.mu.Unlock()
	m.pushFeed(tree)
	for _, k := range tasks {
		m.startTask(k, "", true)
	}
	depthLog.Infof("fan-out %s → %d leaves, %d with a task (tree %s, level %d)", caller, len(children), len(tasks), tree, children[0].Level)

	held, lift := false, time.Time{}
	if len(tasks) > 0 {
		held, lift = m.usageHold(caller)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "You are now waiting on %d leaves; end your turn. You will get one [DEPTH RESULTS] message when all have reported.\n", len(children))
	for _, c := range children {
		how := "question: shown to the user as the leaf's opening message; the leaf waits for their answer"
		if c.Opening == depthOpenTask {
			how = "task: the leaf is working on it now; the user does not see the task, only the leaf's result"
			if held {
				how = "task: the leaf starts on it when the usage hold lifts; the user does not see the task, only the leaf's result"
			}
		}
		fmt.Fprintf(&b, "- %s (%s) — %s\n", c.Title, c.LeafID, how)
	}
	if parent.LeafID == "" {
		b.WriteString("The user can keep talking to you in this chat while the leaves are open: answer as normal. Nothing said here reaches the leaves, and they reach you only through that message, which may arrive after the chat has moved on.\n")
	}
	if ctxTokens > 0 {
		fmt.Fprintf(&b, "Each leaf started from a copy of your context: %d tokens.\n", ctxTokens)
	}
	if held {
		// #3214: the task turns wait for the lift; do not report them as
		// running.
		fmt.Fprintf(&b, "Warning: the usage hold is on %s. The task leaves will not start until it lifts; foci_depth_status shows them as held until then.\n", depthHoldUntil(lift))
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// startTask runs task leaf key's task turn (#2998), or, with resume set, the
// turn that carries it on after a restart cut it off (resume is then the
// restart notice; runTask adds the node's ResumeInputs once it has a slot).
// Under MaxConcurrent it waits for a slot, still shown as working.
// counted says the caller already counted it in m.queued.
func (m *DepthManager) startTask(key, resume string, counted bool) {
	m.mu.Lock()
	if !counted {
		m.queued[key]++
	}
	if limit := m.maxConcurrent(); limit > 0 && m.tasksRunning >= limit {
		m.tasksWaiting = append(m.tasksWaiting, key+"\x00"+resume)
		m.mu.Unlock()
		return
	}
	m.tasksRunning++
	m.mu.Unlock()
	m.runTask(key, resume)
}

func (m *DepthManager) maxConcurrent() int {
	if m.deps.MaxConcurrent == nil {
		return 0
	}
	return m.deps.MaxConcurrent()
}

// runTask runs one task turn in a slot startTask took. A leaf closed while it
// waited (cancelled, dropped by a reset) runs nothing.
func (m *DepthManager) runTask(key, resume string) {
	m.mu.Lock()
	n := m.nodes[key]
	var text string
	var rec []depthNode
	if n != nil && n.State == depthActive && !n.AckPending {
		text = n.Prompt
		if resume != "" {
			// The resume turn now has its slot: it takes the inputs restore
			// kept in the record (#3099), and the record forgets them, so
			// each is delivered once.
			text = strings.Join(append([]string{resume}, n.ResumeInputs...), "\n\n")
			if len(n.ResumeInputs) > 0 {
				n.ResumeInputs = nil
				rec = snap(n)
			}
		}
	}
	m.mu.Unlock()
	m.persist(rec...)
	if text == "" || m.deps.RunTurn == nil {
		m.taskEnded(key)
		return
	}
	m.deps.RunTurn(key, text, "depth_task", func() {
		m.mu.Lock()
		var rec []depthNode
		if n := m.nodes[key]; n != nil {
			n.TaskStarted = true
			n.TaskDone = false
			rec = snap(n)
		}
		m.mu.Unlock()
		m.persist(rec...)
	}, func(ran bool) {
		if ran {
			m.mu.Lock()
			var rec []depthNode
			if n := m.nodes[key]; n != nil {
				n.TaskDone = true
				rec = snap(n)
			}
			m.mu.Unlock()
			m.persist(rec...)
		}
		m.taskEnded(key)
	})
}

// taskEnded frees the task's slot, starts the next waiting task, and ends the
// task's count in m.queued.
func (m *DepthManager) taskEnded(key string) {
	m.mu.Lock()
	if m.tasksRunning > 0 {
		m.tasksRunning--
	}
	var next string
	if len(m.tasksWaiting) > 0 && (m.maxConcurrent() <= 0 || m.tasksRunning < m.maxConcurrent()) {
		next = m.tasksWaiting[0]
		m.tasksWaiting = m.tasksWaiting[1:]
		m.tasksRunning++
	}
	m.mu.Unlock()
	m.turnEnded(key)
	if next != "" {
		k, resume, _ := strings.Cut(next, "\x00")
		go m.runTask(k, resume)
	}
}

// depthTaskRestartNotice is the turn that carries a task leaf on after a
// restart cut its task turn off (#2998): the leaf's conversation is kept, and
// its task is quoted in case the backend lost that turn (the API transport
// saves a turn only when it ends). The user does not see the task again.
func depthTaskRestartNotice(task string) string {
	return "[SYSTEM: FOCI RESTARTED] foci restarted while you were working on this leaf's task, so your last turn was cut off. " +
		"Carry on from where you left off; check what you already did before redoing any of it. Then give the user your result here, as before.\n\n" +
		"Your task, for reference:\n\n" + task
}

// maxDepthTaskResumes is how many restarts in a row may resume one task
// leaf's turn (maxSpawnRestartResumes for spawns): a task that crashes foci
// cannot crash it forever. Past it the leaf just waits for the user.
const maxDepthTaskResumes = maxSpawnRestartResumes

// runTurn queues a manager-originated turn on key (trigger "depth"), counted
// as running for the feed until it ends.
func (m *DepthManager) runTurn(key, text string) {
	if m.deps.RunTurn == nil {
		return
	}
	m.mu.Lock()
	m.queued[key]++
	m.mu.Unlock()
	m.deps.RunTurn(key, text, "depth", nil, func(bool) { m.turnEnded(key) })
}

func (m *DepthManager) turnEnded(key string) {
	m.mu.Lock()
	if m.queued[key] > 0 {
		m.queued[key]--
		if m.queued[key] == 0 {
			delete(m.queued, key)
		}
	}
	n := m.nodes[key]
	tree := ""
	if n != nil {
		tree = n.Tree
	}
	m.mu.Unlock()
	m.pushFeed(tree)
}

// --- report and fan-in ---

func (m *DepthManager) report(caller, text string) (string, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", fmt.Errorf("depth_report: the report is empty")
	}
	// Read before m.mu: the spawn tracker's route resolver takes m.mu.
	var waiting []string
	if m.deps.AwaitingApproval != nil {
		waiting = m.deps.AwaitingApproval(caller)
	}
	m.mu.Lock()
	n := m.nodes[caller]
	if n == nil {
		m.mu.Unlock()
		return "", fmt.Errorf("depth_report: this session is not a depth-mode leaf")
	}
	if n.LeafID == "" {
		m.mu.Unlock()
		return "", fmt.Errorf("depth_report: you are the root; answer the user")
	}
	switch n.State {
	case depthActive:
	case depthFanned:
		m.mu.Unlock()
		return "", fmt.Errorf("depth_report: you have open leaves; wait for [DEPTH RESULTS] first")
	default:
		m.mu.Unlock()
		return "", fmt.Errorf("depth_report: already reported; this thread is outside the tree")
	}
	if len(waiting) > 0 {
		// #3417 (Dick 2026-12-19): the prompt stays in this leaf for the
		// user to answer; reporting would close the chat it is in.
		m.mu.Unlock()
		return "", fmt.Errorf("depth_report: NOT reported: a request of your own (a shell job or a scheduled check) is waiting for the user's approval in this chat (%s). "+
			"End your turn now. Report after the user has answered it: a shell job's [SPAWN RESULT] tells you; for a check, foci_todo get <id> shows it armed (or you are told it was denied)", strings.Join(waiting, ", "))
	}
	m.finishLocked(n, depthReported, text)
	rec := snap(n)
	parent, tree := n.Parent, n.Tree
	m.mu.Unlock()
	m.persist(rec...)
	m.handover() // its spawns' owner may change now (#3206)
	m.closeAsks(caller)
	m.checkFanIn(parent)
	m.pushFeed(tree)
	return "Reported. This thread is now outside the tree; end your turn.", nil
}

// finishLocked moves n to a done state. Caller holds m.mu.
func (m *DepthManager) finishLocked(n *depthNode, state, report string) {
	now := m.now()
	n.State = state
	if report != "" {
		n.Report = report
	}
	n.AckPending = false
	n.ReportedAt = now
	n.Updated = now
}

// checkFanIn delivers [DEPTH RESULTS] to parent once every child of its
// current fan-out is done.
func (m *DepthManager) checkFanIn(parentKey string) {
	if parentKey == "" {
		return
	}
	m.mu.Lock()
	p := m.nodes[parentKey]
	if p == nil || p.State != depthFanned || len(p.Children) == 0 {
		m.mu.Unlock()
		return
	}
	var kids []depthNode
	for _, k := range p.Children {
		c := m.nodes[k]
		if c == nil {
			continue
		}
		if !c.done() {
			m.mu.Unlock()
			return
		}
		kids = append(kids, *c)
	}
	p.State = depthActive
	p.Updated = m.now()
	m.fanning[parentKey] = true
	m.mu.Unlock()

	// Spawn results held for this fan-in go inside it (#3447). Taken while
	// fanning, so none is handed over separately meanwhile.
	var held []HeldFanInResult
	commit := func() {}
	if m.deps.TakeHeld != nil {
		held, commit = m.deps.TakeHeld(parentKey)
	}
	msg := m.resultsMessage(kids, held)
	m.mu.Lock()
	delete(m.fanning, parentKey)
	p.Results = msg
	p.ResultsTaken = false
	rec := snap(p)
	tree := p.Tree
	m.mu.Unlock()
	m.persist(rec...)
	// The message (with the held results) is stored: their own records may go.
	commit()
	m.pushFeed(tree)
	m.deliverResults(parentKey, msg)
}

// depthFanoutTimeFormat is how a [DEPTH RESULTS] message names its fan-out.
const depthFanoutTimeFormat = "2 Jan 15:04"

// resultsMessage builds the one [DEPTH RESULTS] turn of a fan-out. Each
// spawn result held for a leaf (held, #3447) follows that leaf's report as
// a block of its own.
func (m *DepthManager) resultsMessage(kids []depthNode, held []HeldFanInResult) string {
	blocks := map[string][]string{}
	for _, h := range held {
		blocks[h.Node] = append(blocks[h.Node], h.Text)
	}
	var b strings.Builder
	started := ""
	if len(kids) > 0 {
		started = " of " + kids[0].Created.Local().Format(depthFanoutTimeFormat)
	}
	fmt.Fprintf(&b, "[DEPTH RESULTS] All %d leaves of your fan-out%s have reported.\n", len(kids), started)
	b.WriteString("The chat may have moved on since you fanned out, so say which fan-out this is when you reply.\n")
	for _, c := range kids {
		b.WriteString("\n## ")
		b.WriteString(c.Title)
		m.writeLeafResult(&b, c)
		for _, blk := range blocks[c.Key] {
			b.WriteString("\n")
			b.WriteString(blk)
			b.WriteString("\n")
		}
		delete(blocks, c.Key)
	}
	// A held result whose leaf is not in this fan-out (not expected): kept
	// at the end rather than lost.
	for _, h := range held {
		if _, left := blocks[h.Node]; left {
			b.WriteString("\n")
			b.WriteString(h.Text)
			b.WriteString("\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// writeLeafResult writes leaf c's outcome after its "## <title>" heading.
func (m *DepthManager) writeLeafResult(b *strings.Builder, c depthNode) {
	switch c.State {
	case depthDismissed:
		b.WriteString(" — cancelled by the user\n")
		return
	case depthLost:
		b.WriteString(" — lost: " + c.Reason + "\n")
		return
	case depthDropped:
		b.WriteString(" — dropped by reset\n")
		return
	}
	meta := []string{fmt.Sprintf("level %d", c.Level)}
	if !c.ReportedAt.IsZero() {
		meta = append(meta, "reported "+c.ReportedAt.Local().Format("15:04"))
	}
	if cost := m.costText(c.Key); cost != "" {
		meta = append(meta, cost)
	}
	fmt.Fprintf(b, " (%s)\n%s\n", strings.Join(meta, ", "), c.Report)
}

// deliverResults injects msg into parentKey; the record keeps it until a turn
// took it, so a refused delivery is retried by the next process.
//
// The handover point (#2624) is the parent RECEIVING its leaves' reports:
// the moment its turn takes msg, before that turn's prompt is built (#3447).
// So the [DEPTH RESULTS] turn itself owns the reported leaves' spawns on
// every surface ([running], spawn_status, spawn_send/stop), and their held
// results are released then: they reach the parent after the fan-in, folded
// or steered into that turn or queued behind it, never before it.
func (m *DepthManager) deliverResults(parentKey, msg string) {
	if m.deps.Notifier == nil {
		return
	}
	taken := func() {
		m.mu.Lock()
		p := m.nodes[parentKey]
		ok := p != nil && p.Results == msg
		if ok {
			p.ResultsTaken = true
		}
		m.mu.Unlock()
		if ok {
			// The parent has received its leaves' reports: their spawns
			// are its now (#2624, #3447).
			m.handover()
		}
	}
	m.deps.Notifier.InjectToAgentTakenThen(parentKey, msg, "depth_results", taken, func(delivered bool) {
		if !delivered {
			depthLog.Infof("[DEPTH RESULTS] for %s not taken (shutting down?) — left for the next process", parentKey)
			return
		}
		m.mu.Lock()
		p := m.nodes[parentKey]
		if p == nil || p.Results != msg {
			m.mu.Unlock()
			return
		}
		p.Results = ""
		p.ResultsTaken = false
		rec := snap(p)
		m.mu.Unlock()
		m.persist(rec...)
		// Normally a no-op: taken already handed the spawns over. Kept for
		// a delivery that reports done without taken.
		m.handover()
	})
}

// --- hub callbacks ---

// LeafUserMessage: a user message to a done leaf reopens it as a side thread
// (ruling 8): nothing from it reaches the parent.
func (m *DepthManager) LeafUserMessage(key string) {
	m.mu.Lock()
	n := m.nodes[key]
	if n == nil || (n.State != depthReported && n.State != depthDismissed) {
		m.mu.Unlock()
		return
	}
	n.State = depthSide
	n.Updated = m.now()
	rec := snap(n)
	tree := n.Tree
	m.mu.Unlock()
	m.persist(rec...)
	m.pushFeed(tree)
}

// LeafText records the leaf's latest message for its feed item.
func (m *DepthManager) LeafText(key, text string) {
	m.mu.Lock()
	n := m.nodes[key]
	if n == nil {
		m.mu.Unlock()
		return
	}
	now := m.now()
	n.LastLine = text
	n.LastLineAt = now
	n.Updated = now
	rec := snap(n)
	tree := n.Tree
	m.mu.Unlock()
	m.persist(rec...)
	m.pushFeed(tree)
}

// LeafBusy re-sends the feed when a leaf's turn starts or ends.
func (m *DepthManager) LeafBusy(key string, _ bool) {
	m.mu.Lock()
	n := m.nodes[key]
	tree := ""
	if n != nil {
		tree = n.Tree
	}
	m.mu.Unlock()
	m.pushFeed(tree)
}

// Ack is the feed's Ack (NQ1): cancel the leaf's pending ask and run one turn
// telling it to report now. If that turn ends without a report, its final
// text becomes the report, so one tap always closes the leaf.
func (m *DepthManager) Ack(rootKey, leafID string) error {
	m.mu.Lock()
	n := m.leafLocked(rootKey, leafID)
	if n == nil {
		m.mu.Unlock()
		return fmt.Errorf("no leaf %s in this conversation", leafID)
	}
	tree := n.Tree
	switch {
	case n.State == depthFanned:
		m.mu.Unlock()
		return fmt.Errorf("this leaf has open leaves of its own; it reports once they have")
	case n.State != depthActive || n.AckPending:
		m.mu.Unlock()
		m.pushFeed(tree) // idempotent: answer with the current feed
		return nil
	}
	n.AckPending = true
	n.AckAt = m.now()
	n.AckTurnStarted = false
	n.Updated = n.AckAt
	rec := snap(n)
	key := n.Key
	m.mu.Unlock()
	m.persist(rec...)
	if m.deps.CancelAsk != nil {
		m.deps.CancelAsk(key, true)
	}
	m.pushFeed(tree)
	m.runAck(key)
	return nil
}

func (m *DepthManager) runAck(key string) {
	if m.deps.RunTurn == nil {
		return
	}
	m.mu.Lock()
	m.queued[key]++
	m.mu.Unlock()
	m.deps.RunTurn(key, DepthAckText, "depth_ack", func() {
		m.mu.Lock()
		n := m.nodes[key]
		var rec []depthNode
		if n != nil && n.AckPending {
			n.AckTurnStarted = true
			rec = snap(n)
		}
		m.mu.Unlock()
		m.persist(rec...)
	}, func(ran bool) {
		if ran {
			m.autoReport(key)
		}
		m.turnEnded(key)
	})
}

// autoReport closes an acknowledged leaf whose ack turn ended without a
// report, with its latest message since the ack.
func (m *DepthManager) autoReport(key string) {
	m.mu.Lock()
	n := m.nodes[key]
	if n == nil || n.State != depthActive || !n.AckPending {
		m.mu.Unlock()
		return
	}
	text := "(completed by the user; the leaf gave no summary)"
	if strings.TrimSpace(n.LastLine) != "" && !n.LastLineAt.Before(n.AckAt) {
		text = n.LastLine + "\n\n(auto-reported after the user marked it complete)"
	}
	m.finishLocked(n, depthReported, text)
	rec := snap(n)
	parent, tree := n.Parent, n.Tree
	m.mu.Unlock()
	m.persist(rec...)
	m.handover() // its spawns' owner may change now (#3206)
	m.closeAsks(key)
	m.checkFanIn(parent)
	m.pushFeed(tree)
}

// closeAsks ends the asks a leaf left open when it reported (#3000): the
// user can no longer answer into a leaf that is outside the tree, and the
// prompt leaves their screen. The leaf is not told.
func (m *DepthManager) closeAsks(key string) {
	if m.deps.CancelAsk != nil {
		m.deps.CancelAsk(key, false)
	}
}

// Dismiss is the feed's Dismiss (Q3): the node ends with no report, after its
// unreported descendants. It counts as reported for its parent.
func (m *DepthManager) Dismiss(rootKey, leafID string) error {
	m.mu.Lock()
	n := m.leafLocked(rootKey, leafID)
	if n == nil {
		m.mu.Unlock()
		return fmt.Errorf("no leaf %s in this conversation", leafID)
	}
	tree, parent := n.Tree, n.Parent
	if n.done() {
		m.mu.Unlock()
		m.pushFeed(tree)
		return nil
	}
	var stop []string
	var recs []*depthNode
	var walk func(x *depthNode)
	walk = func(x *depthNode) {
		for _, k := range x.Children {
			if c := m.nodes[k]; c != nil && !c.done() {
				walk(c)
			}
		}
		m.finishLocked(x, depthDismissed, "")
		x.Approval = nil
		stop = append(stop, x.Key)
		recs = append(recs, x)
	}
	walk(n)
	rec := snap(recs...)
	m.mu.Unlock()
	m.persist(rec...)
	m.handover() // the dismissed nodes' spawns' owner may change now (#3206)
	for _, k := range stop {
		if m.deps.StopTurn != nil {
			m.deps.StopTurn(k)
		}
		if m.deps.CancelAsk != nil {
			m.deps.CancelAsk(k, true)
		}
	}
	m.checkFanIn(parent)
	m.pushFeed(tree)
	return nil
}

// OnReset drops the whole tree of a root being reset (Dick: a reset is
// permitted and ends every node, with no fan-in). A reset of a session that is
// not a tree root does nothing here.
func (m *DepthManager) OnReset(rootKey string) {
	m.mu.Lock()
	root := m.nodes[rootKey]
	if root == nil || root.LeafID != "" {
		m.mu.Unlock()
		return
	}
	var recs []*depthNode
	var open, all []string
	for _, n := range m.rootNodesLocked(rootKey) {
		if n.LeafID == "" {
			continue
		}
		all = append(all, n.Key)
		if !n.done() || n.State == depthSide {
			if n.State != depthSide {
				open = append(open, n.Key)
			}
			m.finishLocked(n, depthDropped, "")
			n.Reason = "the root was reset"
			n.Approval = nil
			recs = append(recs, n)
		}
	}
	root.State = depthActive
	root.Children = nil
	root.Results = ""
	root.ResultsTaken = false
	root.Updated = m.now()
	recs = append(recs, root)
	rec := snap(recs...)
	m.mu.Unlock()
	m.persist(rec...)
	for _, k := range open {
		if m.deps.StopTurn != nil {
			m.deps.StopTurn(k)
		}
		if m.deps.CancelAsk != nil {
			m.deps.CancelAsk(k, true)
		}
	}
	m.pushFeed(rootKey)
	if m.deps.Surface != nil {
		for _, k := range all {
			m.deps.Surface.UnregisterLeaf(k)
		}
	}
	if len(open) > 0 {
		depthLog.Infof("reset of %s dropped %d open node(s) of its tree", rootKey, len(open))
	}
	// No fan-in comes after a reset: the root takes its tree's spawns now.
	m.handover()
}

// --- restart ---

// Restore loads the agent's trees after a restart: it rebuilds the leaf
// views, marks nodes whose branch cannot resume lost, re-runs first turns and
// acks the last process never started, re-presents pending approvals,
// delivers [DEPTH RESULTS] it could not, and deletes trees finished long ago.
// Call once, after the app platform is up. While depth mode is off it only
// marks the startup point, and OnEnable restores once it is turned on.
func (m *DepthManager) Restore() {
	m.mu.Lock()
	m.restoreDue = true
	m.mu.Unlock()
	if m.Enabled() {
		m.restore()
	}
}

// restore is Restore's work, run once.
func (m *DepthManager) restore() {
	if m.deps.Store == nil {
		return
	}
	rows, err := m.deps.Store.AgentMetadataByPrefix(m.deps.AgentID, depthMetaPrefix)
	if err != nil {
		depthLog.Errorf("load depth nodes: %v", err)
		return
	}
	m.mu.Lock()
	if m.restored {
		m.mu.Unlock()
		return
	}
	m.restored = true
	for _, v := range rows {
		var n depthNode
		if err := json.Unmarshal([]byte(v), &n); err != nil || n.Key == "" {
			depthLog.Warnf("skip unreadable depth node record: %v", err)
			continue
		}
		m.nodes[n.Key] = &n
	}
	trees := map[string]bool{}
	for _, n := range m.nodes {
		trees[n.Tree] = true
	}
	var split []*depthNode
	for tree := range trees {
		split = append(split, m.legacySplitLocked(tree)...)
	}
	expired := m.expireLocked(trees)
	var (
		register     []*depthNode
		tasks        []string
		taskResumes  []string
		acks         []string
		approvals    []string
		results      []string
		fanInParents []string
		recs         []*depthNode
	)
	for _, n := range m.nodes {
		if n.LeafID != "" && n.State != depthDropped {
			register = append(register, n)
		}
		live := n.State == depthActive || n.State == depthFanned
		if n.LeafID != "" && live && m.deps.CanResume != nil && !m.deps.CanResume(n.Key) {
			m.finishLocked(n, depthLost, "")
			n.Reason = "its branch could not be resumed after a restart"
			n.Approval = nil
			recs = append(recs, n)
			fanInParents = append(fanInParents, n.Parent)
			continue
		}
		if n.LeafID != "" && n.State == depthActive && n.AckPending {
			acks = append(acks, n.Key)
		}
		// A task leaf (#2998) whose task never started runs it now; one whose
		// task turn a restart cut off is resumed, its conversation kept and
		// its task not shown again. An acknowledged leaf runs its ack instead.
		if n.LeafID != "" && n.State == depthActive && !n.AckPending && n.Opening == depthOpenTask && !n.TaskDone {
			switch {
			case !n.TaskStarted:
				tasks = append(tasks, n.Key)
			case n.TaskResumes >= maxDepthTaskResumes:
				depthLog.Warnf("task leaf %s: restarts already interrupted its task %d times; not resumed, it waits for the user", n.Key, n.TaskResumes)
			default:
				n.TaskResumes++
				recs = append(recs, n)
				taskResumes = append(taskResumes, n.Key)
			}
		}
		if n.Approval != nil && live {
			approvals = append(approvals, n.Key)
		}
		if n.Results != "" {
			results = append(results, n.Key)
		}
		if n.State == depthFanned {
			fanInParents = append(fanInParents, n.Key)
		}
	}
	var kept []*depthNode
	for _, n := range split {
		if m.nodes[n.Key] == n {
			kept = append(kept, n)
		}
	}
	rec := snap(append(kept, recs...)...)
	m.mu.Unlock()

	m.forget(expired...)
	m.persist(rec...)
	if m.deps.Surface != nil {
		for _, n := range register {
			m.registerLeaf(n.Key)
		}
	}
	for _, k := range tasks {
		m.startTask(k, "", false)
	}
	for _, k := range taskResumes {
		m.mu.Lock()
		task := ""
		if n := m.nodes[k]; n != nil {
			task = n.Prompt
		}
		m.mu.Unlock()
		if m.deps.TakeUndelivered != nil {
			// What the backend never consumed rides on the resume turn, as
			// a spawn's does (RestoreSpawns), instead of a redelivery of its
			// own. It is kept in the node's record until the turn gets its
			// slot (runTask), so a second restart in the wait keeps it (#3099).
			if taken := m.deps.TakeUndelivered(k); len(taken) > 0 {
				m.mu.Lock()
				var rec []depthNode
				if n := m.nodes[k]; n != nil {
					n.ResumeInputs = append(n.ResumeInputs, taken...)
					rec = snap(n)
				}
				m.mu.Unlock()
				m.persist(rec...)
			}
		}
		depthLog.Infof("task leaf %s: resuming its task turn after a restart", k)
		m.startTask(k, depthTaskRestartNotice(task), false)
	}
	for _, k := range acks {
		m.mu.Lock()
		n := m.nodes[k]
		started := n != nil && n.AckTurnStarted
		m.mu.Unlock()
		if started {
			// The ack turn ran (at least partly) in the last process: close the
			// leaf with what it said, as the ack promised.
			m.autoReport(k)
		} else {
			m.runAck(k)
		}
	}
	for _, k := range approvals {
		m.mu.Lock()
		var ap *depthApproval
		if n := m.nodes[k]; n != nil && n.Approval != nil {
			c := *n.Approval
			ap = &c
		}
		m.mu.Unlock()
		if ap != nil && m.deps.Approve != nil {
			if err := m.presentApproval(k, ap); err != nil {
				depthLog.Warnf("re-present fan-out approval for %s: %v", k, err)
			}
		}
	}
	for _, k := range results {
		m.mu.Lock()
		msg := ""
		if n := m.nodes[k]; n != nil {
			msg = n.Results
		}
		m.mu.Unlock()
		if msg != "" {
			m.deliverResults(k, msg)
		}
	}
	for _, k := range fanInParents {
		m.checkFanIn(k)
	}
	for tree := range trees {
		m.pushFeed(tree)
	}
	// Spawn results restored (and held) before the trees: deliver those
	// whose handover already happened.
	m.handover()
	if len(m.nodes) > 0 || len(expired) > 0 {
		depthLog.Infof("restored %d depth node(s) in %d tree(s); %d expired record(s) deleted", len(register), len(trees), len(expired))
	}
}

// legacySplitLocked gives the root conversation tree's records from before
// #2614 (no TreeID) tree ids: the root's current fan-out, the descendants of
// its Children, becomes a tree of its own with the claims made since it
// began; every earlier fan-out stays in the unnamed tree "", out of view.
// Returns the nodes it changed.
func (m *DepthManager) legacySplitLocked(tree string) []*depthNode {
	root := m.nodes[tree]
	if root == nil || root.LeafID != "" || root.TreeID != "" {
		return nil
	}
	kids := map[string][]*depthNode{}
	for _, n := range m.nodes {
		if n.Tree == tree && n.LeafID != "" && n.TreeID == "" {
			kids[n.Parent] = append(kids[n.Parent], n)
		}
	}
	id := newDepthID("tree-")
	root.TreeID = id
	changed := []*depthNode{root}
	var since time.Time
	var walk func(n *depthNode)
	walk = func(n *depthNode) {
		n.TreeID = id
		changed = append(changed, n)
		if since.IsZero() || n.Created.Before(since) {
			since = n.Created
		}
		for _, c := range kids[n.Key] {
			walk(c)
		}
	}
	for _, k := range root.Children {
		if c := m.nodes[k]; c != nil && c.Tree == tree && c.TreeID == "" {
			walk(c)
		}
	}
	var claims []depthClaim
	for _, c := range root.Claims {
		if !since.IsZero() && !c.At.Before(since) {
			claims = append(claims, c)
		}
	}
	root.Claims = claims
	return changed
}

// expireLocked deletes from m.nodes each tree finished and untouched for
// longer than depthRetention, and returns the deleted keys. A root
// conversation's earlier trees expire on their own; its current tree goes,
// with the root record, only once nothing else of the root conversation is
// left. trees loses the root conversations that are wholly gone.
func (m *DepthManager) expireLocked(trees map[string]bool) []string {
	now := m.now()
	var expired []string
	expirable := func(ns []*depthNode) bool {
		newest := time.Time{}
		for _, n := range ns {
			if n.LeafID != "" && !n.done() {
				return false
			}
			if n.LeafID == "" && (n.State != depthActive || n.Results != "") {
				return false
			}
			if n.Updated.After(newest) {
				newest = n.Updated
			}
		}
		return len(ns) > 0 && now.Sub(newest) > depthRetention
	}
	drop := func(ns []*depthNode) {
		for _, n := range ns {
			expired = append(expired, n.Key)
			delete(m.nodes, n.Key)
		}
	}
	for tree := range trees {
		root := m.nodes[tree]
		groups := map[string][]*depthNode{}
		for _, n := range m.rootNodesLocked(tree) {
			if n != root {
				groups[n.TreeID] = append(groups[n.TreeID], n)
			}
		}
		cur := m.currentTreeLocked(tree)
		left := 0
		for id, ns := range groups {
			if root != nil && id == cur {
				continue
			}
			if expirable(ns) {
				drop(ns)
			} else {
				left++
			}
		}
		if root != nil && left == 0 {
			if ns := append([]*depthNode{root}, groups[cur]...); expirable(ns) {
				drop(ns)
			}
		}
		if len(m.rootNodesLocked(tree)) == 0 {
			delete(trees, tree)
		}
	}
	return expired
}

// --- claims and status ---

func (m *DepthManager) claims(caller, action, text string) (string, error) {
	out, rec, err := m.claimsLocked(caller, action, text)
	m.persist(rec...)
	return out, err
}

func (m *DepthManager) claimsLocked(caller, action, text string) (string, []depthNode, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := m.nodes[caller]
	if n == nil {
		return "", nil, fmt.Errorf("depth_claims: this session is not part of a depth-mode tree")
	}
	root := m.nodes[n.Tree]
	if root == nil {
		return "", nil, fmt.Errorf("depth_claims: the tree's root record is missing")
	}
	if n.LeafID != "" && n.TreeID != root.TreeID {
		return "", nil, fmt.Errorf("depth_claims: your tree has finished (the root has fanned out again since); its claims board is closed")
	}
	switch action {
	case "", "list":
		if len(root.Claims) == 0 {
			return "No claims yet.", nil, nil
		}
		var b strings.Builder
		for _, c := range root.Claims {
			fmt.Fprintf(&b, "- [%s] %s (%s)\n", c.Node, c.Text, c.At.Local().Format("15:04"))
		}
		return strings.TrimRight(b.String(), "\n"), nil, nil
	case "add":
		text = strings.TrimSpace(text)
		if text == "" {
			return "", nil, fmt.Errorf("depth_claims add: say what you claim")
		}
		var overlap []depthClaim
		words := claimWords(text)
		for _, c := range root.Claims {
			for w := range claimWords(c.Text) {
				if words[w] {
					overlap = append(overlap, c)
					break
				}
			}
		}
		title := n.Title
		if n.LeafID == "" {
			title = "root"
		}
		now := m.now()
		root.Claims = append(root.Claims, depthClaim{Node: title, Text: text, At: now})
		root.Updated = now
		rec := snap(root)
		if len(overlap) == 0 {
			return "Claimed.", rec, nil
		}
		var b strings.Builder
		b.WriteString("Claimed. Existing claims that share a word with yours:\n")
		for _, c := range overlap {
			fmt.Fprintf(&b, "- [%s] %s\n", c.Node, c.Text)
		}
		return strings.TrimRight(b.String(), "\n"), rec, nil
	}
	return "", nil, fmt.Errorf("depth_claims: action must be list or add")
}

// claimWords are the words of a claim that count for overlap: lowercased,
// four letters or more.
func claimWords(s string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r > 127)
	}) {
		if len([]rune(w)) >= 4 {
			out[w] = true
		}
	}
	return out
}

func (m *DepthManager) status(caller string) string {
	m.mu.Lock()
	n := m.nodes[caller]
	if n == nil {
		m.mu.Unlock()
		return "This session is not part of a depth-mode tree."
	}
	ns := m.treeNodesLocked(n.Tree, n.TreeID)
	cp := make([]depthNode, len(ns))
	queued := make([]bool, len(ns))
	for i, x := range ns {
		cp[i] = *x
		queued[i] = m.queued[x.Key] > 0
	}
	byKey := map[string][]int{}
	rootIdx := -1
	for i, x := range cp {
		if x.LeafID == "" {
			rootIdx = i
			continue
		}
		byKey[x.Parent] = append(byKey[x.Parent], i)
	}
	m.mu.Unlock()

	var b strings.Builder
	if rootIdx >= 0 {
		r := cp[rootIdx]
		fmt.Fprintf(&b, "Tree of %s (root: %s", r.Key, r.State)
		if r.ContextAtFanout > 0 {
			fmt.Fprintf(&b, ", context at last fan-out %d tokens", r.ContextAtFanout)
		}
		b.WriteString(")\n")
	}
	var walk func(parent string, depth int)
	walk = func(parent string, depth int) {
		for _, i := range byKey[parent] {
			x := cp[i]
			ind := strings.Repeat("  ", depth)
			state := x.State
			if x.State == depthActive {
				switch {
				case x.AckPending:
					state = "active, wrapping up after the user marked it complete"
				case m.deps.Surface != nil && m.deps.Surface.LeafBusy(x.Key):
					state = "active, running"
				case queued[i]:
					// A queued turn does not start while the usage hold is on
					// (#3214): the leaf is held, not running.
					if held, lift := m.usageHold(x.Key); held {
						state = "active, held by the usage hold " + depthHoldUntil(lift) + " (its turn starts when the hold lifts)"
					} else {
						state = "active, running"
					}
				default:
					state = "active, waiting for the user"
				}
			}
			if x.State == depthFanned {
				open := 0
				for _, k := range x.Children {
					for _, j := range byKey[x.Key] {
						if cp[j].Key == k && !cp[j].done() {
							open++
						}
					}
				}
				state = fmt.Sprintf("fanned, waiting on %d leaves", open)
			}
			if x.Approval != nil {
				state += ", fan-out pending the user's approval"
			}
			fmt.Fprintf(&b, "%s- %s [%s] level %d, %s", ind, x.Title, x.LeafID, x.Level, state)
			if c := m.costText(x.Key); c != "" {
				fmt.Fprintf(&b, ", %s", c)
			}
			if x.Key == caller {
				b.WriteString(" (you)")
			}
			b.WriteString("\n")
			if x.done() {
				fmt.Fprintf(&b, "%s  report: %s\n", ind, depthPreview(x.reportLine(), 160))
			}
			walk(x.Key, depth+1)
		}
	}
	walk(n.Tree, 0)
	return strings.TrimRight(b.String(), "\n")
}

// --- the hub's controller: one per process, routing by agent ---

var (
	depthMgrMu sync.RWMutex
	depthMgrs  = map[string]*DepthManager{}
)

func registerDepthManager(agentID string, m *DepthManager) {
	depthMgrMu.Lock()
	depthMgrs[agentID] = m
	depthMgrMu.Unlock()
}

// UnregisterDepthManager forgets agentID's depth manager: the live stop of
// that agent (#2787). Its trees stay on disk; the agent's next start (the
// renamed agent's, after a live rename) rebuilds them (DepthRestore).
func UnregisterDepthManager(agentID string) {
	depthMgrMu.Lock()
	delete(depthMgrs, agentID)
	depthMgrMu.Unlock()
}

// InDepthLeaf reports whether sessionKey is a leaf of a depth tree (open or
// reported; the root chat is not a leaf). A leaf's chat belongs to the tree,
// so tools that act on "this chat" check it (#2623: close_session).
func InDepthLeaf(sessionKey string) bool {
	m := DepthManagerFor(sessionKey)
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	n := m.nodes[sessionKey]
	return n != nil && n.LeafID != ""
}

// DepthManagerFor returns the depth manager of sessionKey's agent, or nil.
func DepthManagerFor(sessionKey string) *DepthManager {
	return DepthManagerForAgent(session.AgentIDFromAnyKey(sessionKey))
}

// DepthManagerForAgent returns the agent's depth manager, or nil.
func DepthManagerForAgent(agentID string) *DepthManager {
	depthMgrMu.RLock()
	defer depthMgrMu.RUnlock()
	return depthMgrs[agentID]
}

// DepthDispatch implements app.DepthController: it hands each hub callback
// to the depth manager of the session's agent.
type DepthDispatch struct{}

func (DepthDispatch) LeafUserMessage(key string) {
	if m := DepthManagerFor(key); m != nil {
		m.LeafUserMessage(key)
	}
}

func (DepthDispatch) LeafText(key, text string) {
	if m := DepthManagerFor(key); m != nil {
		m.LeafText(key, text)
	}
}

func (DepthDispatch) LeafBusy(key string, busy bool) {
	if m := DepthManagerFor(key); m != nil {
		m.LeafBusy(key, busy)
	}
}

func (DepthDispatch) Ack(rootKey, leafID string) error {
	m := DepthManagerFor(rootKey)
	if m == nil {
		return fmt.Errorf("depth mode is not enabled for this agent")
	}
	return m.Ack(rootKey, leafID)
}

func (DepthDispatch) Dismiss(rootKey, leafID string) error {
	m := DepthManagerFor(rootKey)
	if m == nil {
		return fmt.Errorf("depth mode is not enabled for this agent")
	}
	return m.Dismiss(rootKey, leafID)
}
