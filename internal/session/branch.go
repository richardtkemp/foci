package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"foci/internal/provider"
	"foci/internal/timeutil"
)

// errBranchFileExists is returned when a branch file already exists (key collision).
var errBranchFileExists = errors.New("branch file already exists")

// BranchMeta is stored as the first line of a branch session file.
type BranchMeta struct {
	Type        string `json:"type"` // always "branch_meta"
	ParentKey   string `json:"parent_key"`
	BranchPoint int    `json:"branch_point"`
	NoResetHook bool   `json:"no_reset_hook,omitempty"` // skip pre-reset memory hook
	Orientation string `json:"orientation,omitempty"`   // orientation text for first turn
	// BranchType is the creation-time purpose (facet, reflection, keepalive,
	// spawn, …). Persisted so a scan/rebuild recovers the fine-grained
	// session_type from disk — the key alone can't express it. Empty for
	// legacy branch files created before this field existed (→ unknown).
	BranchType string `json:"branch_type,omitempty"`
}

// Template placeholders for orientation text. These are substituted by
// CreateBranchWithOptions when creating the branch file.
const (
	BranchKeyVar  = "{branch_key}"
	ParentKeyVar  = "{parent_key}"
	BranchTypeVar = "{branch_type}"
	ReportRuleVar = "{report_rule}"
)

// BranchOptions configures a new branch session.
type BranchOptions struct {
	// Persistent opts a disposable worker into durable backend history.
	Persistent          bool
	NoResetHook         bool   // skip pre-reset memory hook when this branch is reclaimed
	BranchType          string // e.g. "cron", "compaction-memory" — resolves {branch_type}
	OrientationTemplate string // template with {branch_key}, {parent_key}, {branch_type}, {report_rule} placeholders
	// Opening, when set, is what the fork ends on before its first turn
	// (#2617, depth leaves). Only Agent.ForkSession reads it; the store does not.
	Opening *BranchOpening
	// Fresh makes the branch start empty (branch point 0): a child of the
	// parent that reads none of its conversation (#2643, background
	// character spawns).
	Fresh bool
}

// BackendEphemeral separates disposable workers from conversations and fresh spawns.
// Unknown purposes stay durable; persistence is independent of reset-hook policy.
func (o BranchOptions) BackendEphemeral() bool {
	if o.Persistent || o.Fresh {
		return false
	}
	switch o.BranchType {
	case "reflection", "keepalive", "background", "consolidation", "spawn", "branch", "compaction-memory", "nudge-extraction", "jit-judge":
		return true
	default:
		return false
	}
}

// resolveOrientation substitutes template placeholders in the orientation text.
func resolveOrientation(template, branchKey, parentKey, branchType string) string {
	if template == "" {
		return ""
	}
	r := strings.NewReplacer(
		BranchKeyVar, branchKey,
		ParentKeyVar, parentKey,
		BranchTypeVar, branchType,
		ReportRuleVar, reportRule(parentKey, branchType),
	)
	return r.Replace(template)
}

// reportRule renders {report_rule}: how a headless branch should report back.
// One orientation template serves every headless branch type, but #1409 bars
// reflection/keepalive branches from send_to_session, so a static instruction
// to use it told those branches to call a tool they don't have — and each one
// found out by calling it (#1951). Deriving the rule from the same predicate
// the tool enforces keeps the prompt and the bar from drifting apart.
func reportRule(parentKey, branchType string) string {
	if SessionTypeForBranch(branchType).IsBarredFromSessionSend() {
		rule := "- **You cannot message the main session or other branches** — `send_to_session` is disabled for " + branchType + " branches, and you have no chat. " +
			"Anything the main session needs from you (a commit you made, a branch you left unlanded, a finding, an error you couldn't resolve) must be left somewhere durable that gets read — " +
			"use whatever channel your task instructions name; failing that, a file on disk."
		// The one exception (#3159): a reflection pass may send its parent
		// chat the single follow-up its task describes. The tool enforces
		// the same limits (session.IsChatFollowUpBranchType + the tool's
		// once-per-branch claim).
		if IsChatFollowUpBranchType(branchType) {
			rule += "\n- **One exception: the chat follow-up your task describes.** If your task asks for it, you may send exactly ONE message to your parent chat `" + parentKey + "` with `send_to_session`, `reply_to` = `session`. " +
				"Only that follow-up: never a status update, a summary of this pass, or a second message."
		}
		return rule
	}
	return "- **Report significant work** to the main session via `send_to_session` targeting `" + parentKey + "`. Keep it brief — the message header already identifies your session.\n" +
		"- **Report errors you can't resolve** to the main session the same way."
}

// Test seam for CreateBranchWithOptions: branch keys are b<unix seconds>, so
// forcing a collision deterministically needs control of the base key.
var newBranchKey = branchFromSession

// maxBranchKeyAttempts bounds the walk to the next free second. Each attempt
// is an O_EXCL create with no sleep, so a burst of N concurrent branches in one
// chat costs N attempts at most for the last caller; the cap only stops a
// runaway loop.
const maxBranchKeyAttempts = 256

// nextBranchKey moves key's timestamp to the first second above the highest
// one this store has handed out under the same root (#3201). Every branch of
// every session in a chat shares the root's b<seconds> namespace, so without
// this, concurrent callers in one second all collide.
func (s *Store) nextBranchKey(key string) (string, error) {
	k, err := ParseSessionKey(key)
	if err != nil {
		return "", err
	}
	root := k.Root().String()
	s.mu.Lock()
	defer s.mu.Unlock()
	if hw, ok := s.branchHighWater[root]; ok && k.ChildTS <= hw {
		k.ChildTS = hw + 1
	}
	if s.branchHighWater == nil {
		s.branchHighWater = map[string]int64{}
	}
	s.branchHighWater[root] = k.ChildTS
	return k.String(), nil
}

// CreateBranchWithOptions creates a branch session from parentKey.
// Generates the branch key internally, resolves orientation template
// placeholders, and writes the branch file. A key already taken (by a
// concurrent caller, or a file from another process) moves on to the next
// free second at once, with no sleep (#3201).
// Returns the branch key used.
func (s *Store) CreateBranchWithOptions(parentKey string, opts BranchOptions) (string, error) {
	base, err := newBranchKey(parentKey)
	if err != nil {
		return "", fmt.Errorf("generate branch key: %w", err)
	}
	for attempt := 0; attempt < maxBranchKeyAttempts; attempt++ {
		branchKey, err := s.nextBranchKey(base)
		if err != nil {
			return "", fmt.Errorf("generate branch key: %w", err)
		}
		if attempt > 0 {
			// INFO, not WARN: a concurrent branch in the same chat is routine
			// and the next second resolves it (#2024).
			sessionLog(parentKey).Infof("branch key collision on %s, trying %s (attempt %d)", parentKey, branchKey, attempt+1)
		}

		orientation := resolveOrientation(opts.OrientationTemplate, branchKey, parentKey, opts.BranchType)
		err = s.createBranchFile(parentKey, branchKey, opts.NoResetHook, orientation, opts.BranchType, opts.Fresh)
		if err == nil {
			return branchKey, nil
		}
		if !errors.Is(err, errBranchFileExists) {
			return "", err
		}
	}
	sessionLog(parentKey).Warnf("branch key collision on %s, giving up after %d attempts", parentKey, maxBranchKeyAttempts)
	return "", fmt.Errorf("branch creation failed: key collision after %d attempts (parent=%s)", maxBranchKeyAttempts, parentKey)
}

// createBranchFile performs a single attempt to create a branch file with
// exclusive semantics. Returns errBranchFileExists if the file already exists.
func (s *Store) createBranchFile(parentKey, branchKey string, noResetHook bool, orientation, branchType string, fresh bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	branchPoint := 0
	if !fresh {
		parentMsgs, err := s.loadUnlocked(parentKey)
		if err != nil {
			return fmt.Errorf("load parent: %w", err)
		}
		branchPoint = len(parentMsgs)
	}

	meta := BranchMeta{
		Type:        "branch_meta",
		ParentKey:   parentKey,
		BranchPoint: branchPoint,
		NoResetHook: noResetHook,
		Orientation: orientation,
		BranchType:  branchType,
	}

	path, err := s.SessionPath(branchKey)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return fmt.Errorf("create branch dir: %w", err)
	}

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, s.fileMode)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return errBranchFileExists
		}
		return fmt.Errorf("create branch file: %w", err)
	}
	defer func() { _ = f.Close() }()

	data, err := json.Marshal(meta)
	if err != nil {
		return fmt.Errorf("marshal branch meta: %w", err)
	}

	if _, err := f.Write(append(data, '\n')); err != nil {
		return fmt.Errorf("write branch meta: %w", err)
	}

	sessionLog(branchKey).Infof("branch created key=%s parent=%s branch_point=%d no_reset_hook=%v orientation=%v",
		branchKey, parentKey, meta.BranchPoint, noResetHook, orientation != "")
	s.fireEvent(SessionEvent{
		Key:       branchKey,
		Type:      SessionTypeForBranch(branchType),
		Status:    SessionStatusActive,
		ParentKey: parentKey,
		FilePath:  path,
		CreatedAt: timeutil.Now(),
	})
	return nil
}

// GetBranchMeta returns the branch metadata for a session key, or nil if not a branch.
func (s *Store) GetBranchMeta(key string) (*BranchMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readBranchMeta(key)
}

// ConsumeOrientation returns the orientation text for a branch session,
// marking it as consumed in the SessionIndex so subsequent calls return "".
// If idx is nil, falls back to in-memory tracking (lost on restart — acceptable
// for delegated backends which start fresh; API branches are protected by the
// index persisting across restarts).
func (s *Store) ConsumeOrientation(key string, idx *SessionIndex) string {
	// Check consumed flag first (cheap DB lookup, no file I/O).
	if idx != nil {
		if v, _ := idx.GetSessionMetadata(key, MetaKeyOrientationConsumed); v != "" {
			return ""
		}
	}

	s.mu.Lock()
	meta, err := s.readBranchMeta(key)
	s.mu.Unlock()
	if err != nil || meta == nil || meta.Orientation == "" {
		return ""
	}

	// Mark consumed in the index.
	if idx != nil {
		if err := idx.SetSessionMetadata(key, MetaKeyOrientationConsumed, "1"); err != nil {
			sessionLog(key).Warnf("failed to mark orientation consumed for %s: %v", key, err)
		}
	}

	return meta.Orientation
}

// LoadFull loads the full message history for a session.
// For branch sessions, this is parent[:branch_point] + branch messages.
// For regular sessions, this is the same as Load.
func (s *Store) LoadFull(key string) ([]provider.Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Check if this is a branch by reading the first line
	meta, err := s.readBranchMeta(key)
	if err != nil {
		return nil, err
	}
	if meta == nil {
		// Regular session
		return s.loadUnlocked(key)
	}

	// Branch session: load parent prefix + own messages
	parentMsgs, err := s.loadUnlocked(meta.ParentKey)
	if err != nil {
		return nil, fmt.Errorf("load parent for branch: %w", err)
	}

	// If the live parent has fewer messages than the branch point needs, its
	// root.jsonl was rotated/compacted away after the branch was created.
	// Recover the pre-rotation prefix from the parent's newest archive rather
	// than silently truncating to an empty/short prefix. BranchPoint indexes the
	// pre-rotation list, so we must NOT repoint ParentKey. (P2-5.)
	if len(parentMsgs) < meta.BranchPoint {
		if archived, ok := s.loadParentArchiveUnlocked(meta.ParentKey); ok && len(archived) > len(parentMsgs) {
			parentMsgs = archived
		}
	}

	branchPoint := meta.BranchPoint
	if branchPoint > len(parentMsgs) {
		branchPoint = len(parentMsgs)
	}

	prefix := parentMsgs[:branchPoint]
	ownMsgs, err := s.loadUnlocked(key)
	if err != nil {
		return nil, fmt.Errorf("load branch messages: %w", err)
	}

	result := make([]provider.Message, 0, len(prefix)+len(ownMsgs))
	result = append(result, prefix...)
	result = append(result, ownMsgs...)
	sessionLog(key).Debugf("branch loaded key=%s parent_msgs=%d own_msgs=%d total=%d", key, len(prefix), len(ownMsgs), len(result))
	return result, nil
}

// readBranchMeta reads branch metadata from the first line of a session file.
// Returns nil, nil if the session is not a branch.
func (s *Store) readBranchMeta(key string) (*BranchMeta, error) {
	path, err := s.SessionPath(key)
	if err != nil {
		return nil, err
	}

	// Read the first line with no length limit: orientation text is stored
	// in the meta JSON, and the writer caps nothing (#3065 F18).
	line, _, err := readFirstLine(path, false)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open for branch check: %w", err)
	}
	if len(line) == 0 {
		return nil, nil
	}

	var meta BranchMeta
	if json.Unmarshal(line, &meta) == nil && meta.Type == "branch_meta" {
		return &meta, nil
	}
	return nil, nil
}
