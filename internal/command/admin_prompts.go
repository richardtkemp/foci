package command

import (
	"context"
	"crypto/md5" // #nosec G501 - used for content checksums, not security
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"foci/internal/config"
	"foci/internal/delegator"
	"foci/internal/display"
	"foci/internal/provider"
	"foci/internal/tempdir"
	"foci/internal/tools"
	"foci/shared/prompts"
)

type PromptInfo struct {
	Label    string // e.g. "compaction_summary"
	Path     string // resolved file path, or "" if inline/default/disabled
	Inline   string // inline value (for handoff_msg, braindead_prompt)
	Filename string // default prompt filename (e.g. "keepalive.md")
	Exists   bool   // whether the file exists on disk (only meaningful when Path != "")
	Default  bool   // true if resolved text matches embedded default
	Disabled bool   // true if explicitly set to "none"
	Script   bool   // Path is an executable whose stdout is the prompt (keepalive only, #1351)
}

// PromptFile describes a prompt file found on disk.
type PromptFile struct {
	Dir        string // parent directory
	Name       string // filename
	Configured bool   // true if referenced by config
}

// PromptsData holds all data for the /prompts command.
type PromptsData struct {
	AgentID             string
	Prompts             []PromptInfo
	PromptDirs          []string          // directories scanned
	Files               []PromptFile      // files found on disk
	KnownFilenames      map[string]bool   // recognised prompt filenames (embedded + first-run)
	WorkspacePromptsDir string            // {workspace}/prompts/ — target for reinstall
	SharedPromptsDir    string            // {workspace}/../shared/prompts/ — alternate target
	EmbeddedPrompts     map[string]string // filename → embedded text (for reinstall)
	ResolvedTexts       map[string]string // label → resolved text (for diff)
	DefaultTexts        map[string]string // label → embedded default text (for diff)
	FileMode            os.FileMode       // permission bits for written files
}

// PromptsCommand returns a /prompts command showing prompt config and files.
func PromptsCommand() *Command {
	cmd := &Command{
		Name:        "prompts",
		Description: "Prompt config. Subcommands: list, reinstall, diff",
		Category:    "diagnostics",
		Subcommands: []Subcommand{
			{
				Name:        "list",
				Description: "Show prompt config and files",
				Execute: func(_ context.Context, _ Request, cc CommandContext) (Response, error) {
					return Response{Text: promptsDisplay(resolvePromptsData(cc))}, nil
				},
			},
			{
				Name:        "reinstall",
				Description: "Reinstall embedded prompts to workspace",
				Execute: func(_ context.Context, req Request, cc CommandContext) (Response, error) {
					return promptsReinstall(resolvePromptsData(cc), req.Args)
				},
			},
			{
				Name:        "diff",
				Description: "Show diff between current and default prompt",
				Execute: func(ctx context.Context, req Request, cc CommandContext) (Response, error) {
					if strings.TrimSpace(req.Args) == "" {
						return Response{Text: "Usage: /prompts diff <name>"}, nil
					}
					return promptsDiff(ctx, resolvePromptsData(cc), req.Args, cc)
				},
			},
		},
		ChainKeyboard: func(_ context.Context, subcommand string, cc CommandContext) []KeyboardOption {
			if subcommand != "diff" {
				return nil
			}
			data := resolvePromptsData(cc)
			var opts []KeyboardOption
			for _, p := range data.Prompts {
				if _, ok := data.ResolvedTexts[p.Label]; ok {
					opts = append(opts, KeyboardOption{Label: p.Label, Data: "diff " + p.Label})
				}
			}
			return opts
		},
	}
	cmd.buildSubcommandDispatch()
	return cmd
}

// resolvePromptsData returns PromptsDataFn(cc) if set, otherwise buildPromptsData(cc).
func resolvePromptsData(cc CommandContext) PromptsData {
	if cc.PromptsDataFn != nil {
		return cc.PromptsDataFn(cc)
	}
	return buildPromptsData(cc)
}

// buildPromptsData constructs the data for the /prompts command.
func buildPromptsData(cc CommandContext) PromptsData {
	dirs := cc.PromptSearchDirs
	acfg := cc.AgentConfig
	cfg := cc.Config
	// The keepalive prompt as the runtime sees it: agent overlaid on global
	// (#1351 F1). The other rows keep their own (agent-only or explicit)
	// resolution unchanged.
	keepalivePath := config.ResolveKeepaliveFor(cfg, acfg).Prompt

	allPrompts := []PromptInfo{
		// compaction-summary is file-only now (no config path field): override
		// by dropping compaction-summary.md in the agent's prompts dir.
		resolvePromptInfo("compaction_summary",
			"", "compaction-summary.md", prompts.CompactionSummary(), dirs),
		resolvePromptInfo("branch_orient_facet",
			resolveString(derefStr(acfg.Sessions.BranchOrientationFacetPrompt), derefStr(cfg.Sessions.BranchOrientationFacetPrompt)),
			"branch-orientation-facet.md", prompts.BranchOrientationFacet(), dirs),
		resolvePromptInfo("branch_orient_headless",
			resolveString(derefStr(acfg.Sessions.BranchOrientationHeadlessPrompt), derefStr(cfg.Sessions.BranchOrientationHeadlessPrompt)),
			"branch-orientation-headless.md", prompts.BranchOrientationHeadless(), dirs),
		resolvePromptInfo("branch_orient_depth",
			resolveString(derefStr(acfg.Sessions.BranchOrientationDepthPrompt), derefStr(cfg.Sessions.BranchOrientationDepthPrompt)),
			"branch-orientation-depth.md", prompts.BranchOrientationDepth(), dirs),
		keepalivePromptInfo(keepalivePath, dirs),
		resolvePromptInfo("background",
			derefStr(acfg.Background.Prompt),
			"background.md", prompts.Background(), dirs),
		resolvePromptInfo("reflection",
			derefStr(acfg.Reflection.IntervalPrompt),
			"reflection.md", prompts.Reflection(), dirs),
		resolvePromptInfo("memory_consolidation",
			derefStr(acfg.Maintenance.ConsolidationPrompt),
			"memory-consolidation.md", prompts.MemoryConsolidation(), dirs),
		resolvePromptInfo("reflection_session_end",
			derefStr(acfg.Reflection.SessionEndPrompt),
			"reflection.md", prompts.Reflection(), dirs),
	}

	allPrompts = append(allPrompts,
		inlinePromptInfo("compaction_handoff",
			resolveString(derefStr(acfg.Sessions.CompactionHandoffMsg), derefStr(cfg.Sessions.CompactionHandoffMsg)),
			prompts.CompactionHandoff()),
		inlinePromptInfo("braindead_warning",
			derefStr(acfg.Nudge.NudgeDefaultBraindeadPrompt), ""),
	)

	embedded := map[string]string{
		"compaction-summary.md":          prompts.CompactionSummary(),
		"compaction-handoff.md":          prompts.CompactionHandoff(),
		"branch-orientation-facet.md":    prompts.BranchOrientationFacet(),
		"branch-orientation-headless.md": prompts.BranchOrientationHeadless(),
		"branch-orientation-depth.md":    prompts.BranchOrientationDepth(),
		"keepalive.md":                   prompts.Keepalive(),
		"background.md":                  prompts.Background(),
		"reflection.md":                  prompts.Reflection(),
		"memory-consolidation.md":        prompts.MemoryConsolidation(),
		"nudge-preamble.md":              prompts.NudgePreamble(),
		"nudge-reply-instruction.md":     prompts.NudgeReplyInstruction(),
		"nudge-user-boundary.md":         prompts.NudgeUserBoundary(),
	}

	type promptDef struct {
		label, configPath, filename string
		embeddedDefault             string
	}
	fileDefs := []promptDef{
		{"compaction_summary", "", "compaction-summary.md", prompts.CompactionSummary()},
		{"branch_orient_facet", resolveString(derefStr(acfg.Sessions.BranchOrientationFacetPrompt), derefStr(cfg.Sessions.BranchOrientationFacetPrompt)), "branch-orientation-facet.md", prompts.BranchOrientationFacet()},
		{"branch_orient_headless", resolveString(derefStr(acfg.Sessions.BranchOrientationHeadlessPrompt), derefStr(cfg.Sessions.BranchOrientationHeadlessPrompt)), "branch-orientation-headless.md", prompts.BranchOrientationHeadless()},
		{"branch_orient_depth", resolveString(derefStr(acfg.Sessions.BranchOrientationDepthPrompt), derefStr(cfg.Sessions.BranchOrientationDepthPrompt)), "branch-orientation-depth.md", prompts.BranchOrientationDepth()},
		{"keepalive", keepalivePath, "keepalive.md", prompts.Keepalive()},
		{"background", derefStr(acfg.Background.Prompt), "background.md", prompts.Background()},
		{"reflection", derefStr(acfg.Reflection.IntervalPrompt), "reflection.md", prompts.Reflection()},
		{"memory_consolidation", derefStr(acfg.Maintenance.ConsolidationPrompt), "memory-consolidation.md", prompts.MemoryConsolidation()},
		{"reflection_session_end", derefStr(acfg.Reflection.SessionEndPrompt), "reflection.md", prompts.Reflection()},
		// Nudge framing text — overridable only by dropping a file in the agent's
		// prompts dir (no config path field), so configPath is always "".
		{"nudge_preamble", "", "nudge-preamble.md", prompts.NudgePreamble()},
		{"nudge_reply_instruction", "", "nudge-reply-instruction.md", prompts.NudgeReplyInstruction()},
		{"nudge_user_boundary", "", "nudge-user-boundary.md", prompts.NudgeUserBoundary()},
	}
	resolvedTexts := make(map[string]string, len(fileDefs)+2)
	defaultTexts := make(map[string]string, len(fileDefs)+2)
	for _, d := range fileDefs {
		resolvedTexts[d.label] = prompts.ResolvePrompt(d.configPath, d.filename, d.embeddedDefault, dirs...)
		defaultTexts[d.label] = d.embeddedDefault
	}
	// A keepalive script's prompt exists only when it runs, per session; it is
	// never read as a file (#1351 F2), so diff shows what runs instead.
	if src := prompts.ResolveKeepaliveSource(keepalivePath, dirs...); src.Script != "" {
		resolvedTexts["keepalive"] = "[script " + src.Script + ": its stdout is the prompt, produced per session each keepalive]"
	}

	handoffVal := resolveString(derefStr(acfg.Sessions.CompactionHandoffMsg), derefStr(cfg.Sessions.CompactionHandoffMsg))
	if handoffVal == "" {
		resolvedTexts["compaction_handoff"] = prompts.CompactionHandoff()
	} else if handoffVal != "none" {
		resolvedTexts["compaction_handoff"] = handoffVal
	}
	defaultTexts["compaction_handoff"] = prompts.CompactionHandoff()
	bdp := derefStr(acfg.Nudge.NudgeDefaultBraindeadPrompt)
	if bdp != "" && bdp != "none" {
		resolvedTexts["braindead_warning"] = bdp
	}
	defaultTexts["braindead_warning"] = ""

	configuredPaths := make(map[string]bool)
	for _, pi := range allPrompts {
		if pi.Path != "" {
			configuredPaths[pi.Path] = true
		}
	}

	var promptDirs []string
	var files []PromptFile
	sharedDir := filepath.Join(filepath.Dir(acfg.Workspace), "shared", "prompts")
	wsDir := filepath.Join(acfg.Workspace, "prompts")
	for _, dir := range []string{sharedDir, wsDir} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		promptDirs = append(promptDirs, dir)
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
				continue
			}
			fullPath := filepath.Join(dir, e.Name())
			files = append(files, PromptFile{
				Dir:        dir,
				Name:       e.Name(),
				Configured: configuredPaths[fullPath],
			})
		}
	}

	knownFilenames := make(map[string]bool, len(embedded)+1)
	for name := range embedded {
		knownFilenames[name] = true
	}
	knownFilenames["first-run.md"] = true

	fileMode, _ := config.ParseFileMode(cfg.FileMode)
	return PromptsData{
		AgentID:             acfg.ID,
		Prompts:             allPrompts,
		PromptDirs:          promptDirs,
		Files:               files,
		KnownFilenames:      knownFilenames,
		WorkspacePromptsDir: filepath.Join(acfg.Workspace, "prompts"),
		SharedPromptsDir:    sharedDir,
		EmbeddedPrompts:     embedded,
		ResolvedTexts:       resolvedTexts,
		DefaultTexts:        defaultTexts,
		FileMode:            fileMode,
	}
}

// derefStr dereferences a *string, returning "" if nil.
func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// resolveString returns the first non-empty string.
func resolveString(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// isDefaultPrompt compares resolved text to the embedded default via MD5.
func isDefaultPrompt(resolved, embeddedDefault string) bool {
	return md5.Sum([]byte(resolved)) == md5.Sum([]byte(embeddedDefault)) // #nosec G401 - content comparison, not security
}

// resolvePromptInfo builds a PromptInfo for a file-path-based prompt.
func resolvePromptInfo(label, configPath, filename, embeddedDefault string, searchDirs []string) PromptInfo {
	if configPath == "none" {
		return PromptInfo{Label: label, Filename: filename, Disabled: true}
	}

	resolved := prompts.ResolvePrompt(configPath, filename, embeddedDefault, searchDirs...)
	def := isDefaultPrompt(resolved, embeddedDefault)

	path := configPath
	if path == "" || path == "default" {
		for _, dir := range searchDirs {
			fp := filepath.Join(dir, filename)
			if _, err := os.Stat(fp); err == nil {
				path = fp
				break
			}
		}
	}

	if path == "" || path == "default" {
		return PromptInfo{Label: label, Filename: filename, Default: def}
	}

	_, err := os.Stat(path)
	return PromptInfo{Label: label, Path: path, Filename: filename, Exists: err == nil, Default: def}
}

// keepalivePromptInfo builds the keepalive row from the same resolver the
// keepalive runner uses, so a script source shows as a script (#1351).
func keepalivePromptInfo(configPath string, searchDirs []string) PromptInfo {
	const label, filename = "keepalive", "keepalive.md"
	src := prompts.ResolveKeepaliveSource(configPath, searchDirs...)
	if src.Script != "" {
		return PromptInfo{Label: label, Path: src.Script, Filename: filename, Exists: true, Script: true}
	}
	return resolvePromptInfo(label, configPath, filename, prompts.Keepalive(), searchDirs)
}

// inlinePromptInfo builds a PromptInfo for an inline prompt value.
func inlinePromptInfo(label, value, embeddedDefault string) PromptInfo {
	if value == "" {
		return PromptInfo{Label: label, Inline: embeddedDefault, Default: true}
	}
	if value == "none" {
		return PromptInfo{Label: label, Disabled: true}
	}
	return PromptInfo{Label: label, Inline: value, Default: isDefaultPrompt(value, embeddedDefault)}
}

// relPath returns path relative to the current working directory.
func relPath(path string) string {
	pwd, err := os.Getwd()
	if err != nil {
		return path
	}
	rel, err := filepath.Rel(pwd, path)
	if err != nil || strings.HasPrefix(rel, "..") {
		return path
	}
	return rel
}

// promptsDisplay renders the /prompts output.
func promptsDisplay(data PromptsData) string {
	var sb strings.Builder

	fmt.Fprintf(&sb, "Prompts (agent: %s)\n\n", data.AgentID)

	cols := []display.Column{
		{Header: ""},
		{Header: "Prompt"},
		{Header: "Location"},
	}
	var rows [][]string
	for _, p := range data.Prompts {
		var emoji, location string
		switch {
		case p.Disabled:
			emoji = "⛔"
			location = "disabled"
		case p.Script:
			emoji = "✏️"
			location = relPath(p.Path) + " [script]"
		case p.Inline != "":
			tag := "default"
			if !p.Default {
				tag = "custom"
				emoji = "✏️"
			} else {
				emoji = "✅"
			}
			location = fmt.Sprintf("[%s inline: %d chars]", tag, len(p.Inline))
		case p.Path != "" && p.Exists:
			rel := relPath(p.Path)
			if p.Default {
				emoji = "✅"
			} else {
				emoji = "✏️"
			}
			if p.Filename != "" && filepath.Base(p.Path) == p.Filename {
				location = filepath.Dir(rel) + "/"
			} else {
				location = rel
			}
		case p.Path != "" && !p.Exists:
			emoji = "❌"
			location = relPath(p.Path) + " [not found]"
		default:
			emoji = "✅"
			location = "[default]"
		}
		rows = append(rows, []string{emoji, p.Label, location})
	}

	sb.WriteString(display.MarkdownTable(cols, rows))

	var unrecognised []PromptFile
	for _, f := range data.Files {
		if !data.KnownFilenames[f.Name] {
			unrecognised = append(unrecognised, f)
		}
	}
	if len(unrecognised) > 0 {
		sb.WriteString("\n\nUnrecognised prompt files\n\n")
		fileCols := []display.Column{
			{Header: "Dir"},
			{Header: "File"},
		}
		var fileRows [][]string
		for _, f := range unrecognised {
			fileRows = append(fileRows, []string{relPath(f.Dir) + "/", f.Name})
		}
		sb.WriteString(display.MarkdownTable(fileCols, fileRows))
	}

	return sb.String()
}

// sortedPromptNames returns embedded prompt filenames in sorted order for deterministic iteration.
func sortedPromptNames(embedded map[string]string) []string {
	names := make([]string, 0, len(embedded))
	for name := range embedded {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// promptFileStatus checks whether a prompt file exists and is modified (differs from embedded default)
// in both workspace and shared directories. Returns the directory where a modified version was found
// (empty string if unmodified or not present).
func promptFileStatus(name, embedded, wsDir, sharedDir string) string {
	for _, dir := range []string{wsDir, sharedDir} {
		if dir == "" {
			continue
		}
		existing, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		// #nosec G401 - content comparison only, not security
		if md5.Sum(existing) != md5.Sum([]byte(embedded)) {
			return dir
		}
	}
	return ""
}

// promptsReinstall implements the interactive reinstall flow.
// With no extra args, it starts from index 0. Callback args encode state as:
//
//	"<idx> <action>" where action is "agent", "shared", or "skip".
func promptsReinstall(data PromptsData, args string) (Response, error) {
	wsDir := data.WorkspacePromptsDir
	if wsDir == "" {
		return Response{}, fmt.Errorf("workspace prompts directory not configured")
	}

	names := sortedPromptNames(data.EmbeddedPrompts)
	if len(names) == 0 {
		return Response{Text: "No embedded prompts to reinstall."}, nil
	}

	// Parse state from args: "<idx> <action>" or just start at 0.
	startIdx := 0
	var actionMsg string

	fields := strings.Fields(args)
	if len(fields) >= 2 {
		idx, err := strconv.Atoi(fields[0])
		if err == nil && idx >= 0 && idx < len(names) {
			action := fields[1]
			name := names[idx]
			content := data.EmbeddedPrompts[name]
			fm := data.FileMode
			if fm == 0 {
				fm = 0640
			}

			switch action {
			case "agent":
				if err := os.MkdirAll(wsDir, 0o755); err != nil {
					return Response{}, fmt.Errorf("create prompts dir: %w", err)
				}
				if err := os.WriteFile(filepath.Join(wsDir, name), []byte(content), fm); err != nil {
					return Response{}, fmt.Errorf("write %s: %w", name, err)
				}
				actionMsg = fmt.Sprintf("Wrote %s → agent dir", name)
			case "shared":
				sharedDir := data.SharedPromptsDir
				if sharedDir == "" {
					return Response{}, fmt.Errorf("shared prompts directory not configured")
				}
				if err := os.MkdirAll(sharedDir, 0o755); err != nil {
					return Response{}, fmt.Errorf("create shared prompts dir: %w", err)
				}
				if err := os.WriteFile(filepath.Join(sharedDir, name), []byte(content), fm); err != nil {
					return Response{}, fmt.Errorf("write %s: %w", name, err)
				}
				actionMsg = fmt.Sprintf("Wrote %s → shared dir", name)
			case "skip":
				actionMsg = fmt.Sprintf("Skipped %s", name)
			}
			startIdx = idx + 1
		}
	}

	// Walk from startIdx, reporting unmodified prompts and stopping at the next modified one.
	var sb strings.Builder
	if actionMsg != "" {
		sb.WriteString(actionMsg)
		sb.WriteString("\n\n")
	}

	for i := startIdx; i < len(names); i++ {
		name := names[i]
		modDir := promptFileStatus(name, data.EmbeddedPrompts[name], wsDir, data.SharedPromptsDir)
		if modDir == "" {
			// Unmodified or not present — auto-skip and report.
			fmt.Fprintf(&sb, "✅ %s — default\n", name)
			continue
		}

		// Found a modified prompt — present it with buttons.
		fmt.Fprintf(&sb, "\n✏️ %s — modified in %s", name, relPath(modDir))
		return Response{
			Text: sb.String(),
			Keyboard: []KeyboardOption{
				{Label: "agent", Data: fmt.Sprintf("reinstall %d agent", i)},
				{Label: "shared", Data: fmt.Sprintf("reinstall %d shared", i)},
				{Label: "skip", Data: fmt.Sprintf("reinstall %d skip", i)},
			},
		}, nil
	}

	// All prompts reviewed.
	sb.WriteString("\nAll prompts reviewed.")
	return Response{Text: sb.String()}, nil
}

func promptsDiff(ctx context.Context, data PromptsData, name string, cc CommandContext) (Response, error) {
	label := promptsMatchLabel(name, data)
	if label == "" {
		var names []string
		for _, p := range data.Prompts {
			names = append(names, p.Label)
		}
		return Response{}, fmt.Errorf("no prompt matching %q — valid names: %s", name, strings.Join(names, ", "))
	}

	customText := data.ResolvedTexts[label]
	defaultText := data.DefaultTexts[label]

	diff := diffLines(defaultText, customText, "default", "current")
	if diff == "" {
		return Response{Text: fmt.Sprintf("Prompt %q matches the embedded default — no differences.", label)}, nil
	}

	// Get AI summary: delegated agents run it on their own backend, API agents
	// through their client. Neither → diff only.
	summary := ""
	if isDelegated(cc) || cc.Client != nil {
		var err error
		summary, err = buildDiffSummary(ctx, cc, customText, defaultText, label)
		if err != nil {
			summary = fmt.Sprintf("(summary unavailable: %v)", err)
		}
	}

	// Write combined output to temp file
	var content strings.Builder
	fmt.Fprintf(&content, "# Prompt diff: %s\n\n", label)
	if summary != "" {
		content.WriteString("## Summary\n\n")
		content.WriteString(summary)
		content.WriteString("\n\n")
	}
	content.WriteString("## Diff\n\n```diff\n")
	content.WriteString(diff)
	content.WriteString("\n```\n")

	tmpFile, err := tempdir.Create("prompt-diff-*.md")
	if err != nil {
		return Response{}, fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	if _, err := tmpFile.WriteString(content.String()); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return Response{}, fmt.Errorf("write temp file: %w", err)
	}
	_ = tmpFile.Close()

	changed := diffChangedLines(diff)
	return Response{
		Text:    fmt.Sprintf("Diff for %s sent (%d lines changed).", label, changed),
		DocPath: tmpPath,
	}, nil
}

// promptDiffSystemPrompt is the system prompt for the delegated batch diff
// summary. The user message carries the full instructions and the two prompt
// versions; this just sets tone and suppresses preamble.
const promptDiffSystemPrompt = "You are a concise technical assistant. Compare the two prompt versions in the user message and summarise them exactly as instructed. Output plain prose only — no preamble, no markdown headers."

// A delegated diff summary launches a fresh backend session (a CC or codex
// cold start) before it can answer, so it gets longer than an API call.
const (
	promptDiffAPITimeout       = 30 * time.Second
	promptDiffDelegatedTimeout = 90 * time.Second
	// promptDiffMaxTokens caps the summary, on the API and fast-model paths.
	promptDiffMaxTokens = 1024
)

func isDelegated(cc CommandContext) bool {
	return cc.Agent != nil && cc.Agent.DelegatedManager != nil
}

// buildDiffSummary generates an AI summary comparing custom vs default prompt text.
func buildDiffSummary(ctx context.Context, cc CommandContext, customText, defaultText, name string) (string, error) {
	prompt := fmt.Sprintf("Below are two versions of the %q prompt. These prompts are injected into AI agent sessions to guide agent behaviour during specific operations (compaction, keepalive, memory formation, etc).\n\n--- DEFAULT (embedded) ---\n%s\n\n--- CURRENT (resolved from config) ---\n%s\n\nConcisely summarise: 1) what the default version instructs the agent to do, 2) what the current version instructs, 3) key differences.", name, defaultText, customText)

	// Delegated agents have no model resolver or API client. With
	// batch_model set the summary runs as a batch on the agent's backend
	// (costed and traced like any turn, #2032); unset, foci's fast model
	// answers directly; with no fast model, a batch on the fallback model
	// (#3440, DelegatedManager.RunBackgroundJob).
	if isDelegated(cc) {
		callCtx, cancel := context.WithTimeout(ctx, promptDiffDelegatedTimeout)
		defer cancel()
		mgr := cc.Agent.DelegatedManager
		text, _, err := mgr.RunBackgroundJob(callCtx, delegator.BatchRequest{
			Prompt:          prompt,
			SystemPrompt:    promptDiffSystemPrompt,
			OwnerSessionKey: tools.SessionKeyFromContext(ctx),
			Purpose:         delegator.BatchPurposePromptDiff,
		}, delegator.FastCall{
			What:      "prompt diff summary",
			MaxTokens: promptDiffMaxTokens,
			MaxInput:  utf8.RuneCountInString(prompt) + 1, // both prompt versions, uncut
			Timeout:   promptDiffAPITimeout,
		})
		return strings.TrimSpace(text), err
	}
	if cc.GroupResolver == nil {
		return "", fmt.Errorf("no model resolver")
	}

	callCtx, cancel := context.WithTimeout(ctx, promptDiffAPITimeout)
	defer cancel()
	diffClient := cc.Client
	var cheapModel string
	if resolved := cc.GroupResolver.ResolveCall(config.CallPromptDiff); resolved != nil {
		cheapModel = resolved.Developer + "/" + resolved.ModelID
		if cc.ClientProvider != nil {
			if c := cc.ClientProvider.ResolveEndpointClient(resolved.Endpoint, resolved.Format); c != nil {
				diffClient = c
			}
		}
	}

	// The prompt-diff model's own [models.*.provider] table rides on the
	// request; a nil lookup (nil agent / no models configured) means no
	// routing, today's behaviour.
	var routingFor func(model string) *provider.ProviderRouting
	if cc.Agent != nil {
		routingFor = config.RoutingFor(cc.Agent.ModelDefaultsFn)
	}

	req := &provider.MessageRequest{
		Model:      cheapModel,
		MaxTokens:  promptDiffMaxTokens,
		Messages:   []provider.Message{{Role: "user", Content: provider.TextContent(prompt)}},
		RoutingFor: routingFor,
	}
	if routingFor != nil {
		req.ProviderRouting = routingFor(cheapModel)
	}

	resp, err := provider.Send(callCtx, diffClient, req, nil, cc.FallbackFunc, cc.ClientProvider, nil)
	if err != nil {
		return "", err
	}
	return provider.TextOf(resp.Content), nil
}

func promptsMatchLabel(name string, data PromptsData) string {
	norm := promptsNormalize(name)

	candidates := make([]string, 0, len(data.Prompts))
	for _, p := range data.Prompts {
		if _, ok := data.ResolvedTexts[p.Label]; ok {
			candidates = append(candidates, p.Label)
		}
	}

	for _, label := range candidates {
		if promptsNormalize(label) == norm {
			return label
		}
	}

	for fn, embeddedText := range data.EmbeddedPrompts {
		fnNorm := promptsNormalize(strings.TrimSuffix(fn, ".md"))
		if fnNorm == norm {
			for _, label := range candidates {
				if data.DefaultTexts[label] == embeddedText {
					return label
				}
			}
		}
	}

	for _, label := range candidates {
		labelNorm := promptsNormalize(label)
		if strings.Contains(labelNorm, norm) || strings.Contains(norm, labelNorm) {
			return label
		}
	}

	return ""
}

func promptsNormalize(s string) string {
	s = strings.TrimSuffix(s, ".md")
	s = strings.ToLower(s)
	s = strings.ReplaceAll(s, "-", "_")
	return s
}
