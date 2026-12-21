package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"foci/internal/display"
	"foci/internal/memory"
)

// NewTodoTool creates the todo management tool. checks returns the agent's
// check engine (#3505), read at each call because the gateway builds it after
// the tool; nil, or a nil result, means this agent's todos cannot carry
// checks.
func NewTodoTool(store *memory.TodoStore, agentID string, checks func() TodoChecks) *Tool {
	engine := func() TodoChecks {
		if checks == nil {
			return nil
		}
		return checks()
	}
	return &Tool{
		Name:       "todo",
		ExecExport: true,
		Positional: []string{"action"},
		JSONOutput: `list, list-all, search and get: JSONL, exactly as --format jsonl (see below). Other actions: {"result": "<the text output>"}.`,
		Description: "Manage a persistent todo list. Supports adding, listing, searching, getting, completing, dropping, reopening, starting, editing, and removing items. Items have priority (high/medium/low) and optional tags. Items survive restarts. " +
			"A todo can carry a scheduled check (add or edit with --check and --check-due): shell commands foci runs at that time with no model, for \"confirm this later\" work. " +
			"Until it runs the todo is hidden from your open list. All commands exit 0 = green: the todo closes itself with the output as its reason, silently. " +
			"A non-zero exit (red) or a command that cannot run to its end (failed) puts the todo back in your list and opens a new chat with the results.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"action": {
					"type": "string",
					"enum": ["add", "list", "search", "get", "complete", "drop", "reopen", "start", "edit", "remove"],
					"description": "The operation to perform"
				},
				"text": {
					"type": "string",
					"description": "Text for the todo item — required on add unless title is given. On edit it replaces the body: an item with a bold '*Title*' line keeps that title (change it with title); an item without one has its whole text replaced. On complete/drop it aliases --reason"
				},
				"title": {
					"type": "string",
					"description": "The item's headline — on add, a bold '*Title*' line composed at the front of text. On edit, renames it: replaces just that leading title line (prepending one if the item doesn't have one yet); the rest of the text is untouched. Empty/absent is always a no-op — a title can never be cleared by omission, or by passing an empty string."
				},
				"append": {
					"type": "boolean",
					"description": "Append 'text' to the item's existing text (newline-joined) instead of replacing it. Default false. No effect without 'text'."
				},
				"priority": {
					"type": "string",
					"enum": ["high", "medium", "low"],
					"description": "Priority level (default: medium). Case-insensitive; hi, med, mid, lo are accepted and stored as the canonical value."
				},
				"tag": {
					"type": "string",
					"description": "Comma-separated tags, or repeat --tag per tag. Sets tags on add/edit, filters on list. E.g. 'background'. On edit it REPLACES the whole set; use add_tag/remove_tag to change one tag"
				},
				"add_tag": {
					"type": "string",
					"description": "edit only: add these tags (comma-separated, or repeat --add-tag) to each item's existing tags, keeping the rest. Already-present tags are left as is. Cannot be combined with tag"
				},
				"remove_tag": {
					"type": "string",
					"description": "edit only: remove these tags (comma-separated, or repeat --remove-tag) from each item's existing tags, keeping the rest. Absent tags are ignored. Cannot be combined with tag"
				},
				"id": {
					"type": "integer",
					"description": "Todo item ID"
				},
				"ids": {
					"type": "array",
					"items": {"type": "integer"},
					"description": "Array of todo item IDs — batch alternative to 'id'"
				},
				"status": {
					"type": "string",
					"description": "Filter by status. Values: 'active' (open or started), 'open', 'started', 'closed' (done or dropped), 'done', 'dropped', 'checking' (open todos hidden by a check that has not run yet), 'all'. active, open and started leave out the todos a pending check hides. Default: active for list, all for search. An unknown value is rejected. On edit (alias update) it changes the item's status instead, by the same path as the verb: done = complete, dropped = drop, open = reopen, started = start"
				},
				"query": {
					"type": "string",
					"description": "Search query — full-text with stemming; may also be given positionally. Any part of a code identifier matches (FociRepository.seedReliabilityFromDb is found by seedReliabilityFromDb or reliability). A \"double-quoted phrase\" matches those words in order, and those hits come first"
				},
				"limit": {
					"type": "integer",
					"description": "Max results (default: 10)"
				},
				"reason": {
					"type": "string",
					"description": "Reason for closing — required on complete/drop, and on edit with status done/dropped, e.g. 'implemented in abc1234', 'no longer relevant'"
				},
				"sort": {
					"type": "string",
					"enum": ["priority", "created", "updated", "closed", "id", "due", "relevance"],
					"description": "Sort order. Default 'created' when listing ('due' for --status checking), 'relevance' when searching ('relevance' is search-only and is REJECTED by list; 'due', a check's due time, soonest first, is list-only). 'id' is issue order, which is not the same as 'created' once an item is edited. An unrecognised value is rejected, not silently defaulted. All sort descending (newest/highest first) unless reversed"
				},
				"reverse": {
					"type": "boolean",
					"description": "Reverse the sort order (default: false). E.g. sorting by created date reversed returns oldest first"
				},
				"truncate": {
					"type": "integer",
					"description": "list/search: show at most this many characters of each item's text; a cut item ends with a marker naming the id to get. Default 300, or no truncation when stdout is piped. 0 = no truncation"
				},
				"check": {
					"type": "string",
					"description": "add/edit: give the todo a scheduled check: shell commands, one per line (bash), all run in order at check_due whatever each exits with. One check per issue: put every test of it here. They run as you, in your workspace, under your permission rules; a command no rule allows is put to the user for approval now, in this chat. On edit it replaces the commands (and needs approval again if they leave your rules); editing the todo's text never touches the check"
				},
				"check_script": {
					"type": "string",
					"description": "add/edit: an executable script the check runs after its commands (absolute, or relative to your workspace), for a check too complex for a few commands. Its content is pinned by hash now: a changed script is refused at run time. An empty value on edit removes it"
				},
				"check_due": {
					"type": "string",
					"description": "add/edit: when the check runs: a duration (30m, 2h, 3d, 1w), a local date and time in foci's timezone (2026-12-22 09:00), a date (midnight) or an ISO timestamp with a zone. Required for a new check; on edit alone it re-times the check (or re-arms one that already ran, with the same commands and approval)"
				},
				"check_timeout": {
					"type": "string",
					"description": "add/edit: time limit for each check command: a duration (90s, 5m). Default 10m, at most 1h"
				},
				"check_cancel": {
					"type": "boolean",
					"description": "edit: remove the todo's check (it shows in your open list again). Closing or removing the todo also cancels a check that has not run"
				}
			},
			"required": ["action"]
		}`),
		Execute: func(ctx context.Context, params json.RawMessage) (ToolResult, error) {
			p, err := UnmarshalParams[struct {
				Action   string  `json:"action"`
				Text     string  `json:"text"`
				Title    string  `json:"title"`
				Append   bool    `json:"append"`
				Priority string  `json:"priority"`
				Tag      string  `json:"tag"`
				AddTag   string  `json:"add_tag"`
				RmTag    string  `json:"remove_tag"`
				ID       int64   `json:"id"`
				IDs      []int64 `json:"ids"`
				Status   string  `json:"status"`
				State    string  `json:"state"`
				Query    string  `json:"query"`
				Reason   string  `json:"reason"`
				Sort     string  `json:"sort"`
				Reverse  bool    `json:"reverse"`
				Limit    int     `json:"limit"`
				Truncate *int    `json:"truncate"`
				todoCheckParams
			}](params)
			if err != nil {
				return ToolResult{}, err
			}

			// Normalize action aliases (e.g. "create" → "add") so direct
			// tool callers reach the canonical dispatch. The shell layer
			// applies the same normalization in bash; this is defense-in-
			// depth for CC tool calls. Source: todoActionAliases in
			// execbridge.go.
			p.Action = resolveTodoAction(p.Action)

			if p.todoCheckParams.given() && p.Action != "add" && p.Action != "edit" {
				return ToolResult{}, fmt.Errorf("the check fields (check, check_script, check_due, check_timeout, check_cancel) go with add or edit, not %s", p.Action)
			}

			switch p.Action {
			case "add":
				if p.todoCheckParams.given() {
					return todoAddWithCheck(ctx, store, engine(), agentID, p.Text, p.Title, p.Priority, p.Tag, p.todoCheckParams)
				}
				return todoAdd(store, agentID, p.Text, p.Title, p.Priority, p.Tag)
			case "list":
				jsonl, err := todoWantsJSONL(ctx)
				if err != nil {
					return ToolResult{}, err
				}
				status, err := normalizeStatusFilter(p.Status)
				if err != nil {
					return ToolResult{}, err
				}
				return todoMarkJSONL(jsonl)(todoList(store, agentID, status, p.Tag, p.Priority, p.Sort, p.Reverse, p.Limit, jsonl, todoTruncateFor(ctx, p.Truncate)))
			case "search":
				jsonl, err := todoWantsJSONL(ctx)
				if err != nil {
					return ToolResult{}, err
				}
				return todoMarkJSONL(jsonl)(todoSearch(store, agentID, p.Query, p.Status, p.Sort, p.Reverse, p.Limit, jsonl, todoTruncateFor(ctx, p.Truncate)))
			case "get":
				jsonl, err := todoWantsJSONL(ctx)
				if err != nil {
					return ToolResult{}, err
				}
				return todoMarkJSONL(jsonl)(todoGet(store, agentID, p.ID, jsonl))
			case "complete":
				return todoTransition(store, agentID, p.ID, p.IDs, "done", p.Reason)
			case "drop":
				return todoTransition(store, agentID, p.ID, p.IDs, "dropped", p.Reason)
			case "reopen":
				// No reason required: reopen isn't a close action, and
				// Transition clears completed_at/close_reason for "open".
				return todoTransition(store, agentID, p.ID, p.IDs, "open", "")
			case "start":
				return todoTransition(store, agentID, p.ID, p.IDs, "started", "")
			case "transition":
				// Back-compat: undocumented action for callers that send the
				// raw transition+state pair (older API agents, format tests).
				// New callers should use 'complete' or 'drop'.
				return todoTransition(store, agentID, p.ID, p.IDs, p.State, p.Reason)
			case "edit":
				if p.todoCheckParams.given() {
					if p.Status != "" {
						return ToolResult{}, fmt.Errorf("edit: the check fields cannot be combined with status; change them in separate edits")
					}
					otherFields := p.Text != "" || p.Title != "" || p.Priority != "" || p.Tag != "" || p.AddTag != "" || p.RmTag != ""
					return todoEditWithCheck(ctx, engine(), p.ID, p.IDs, p.todoCheckParams, otherFields, func() (ToolResult, error) {
						return todoEdit(store, agentID, p.ID, p.IDs, p.Text, p.Title, p.Append, p.Priority, p.Tag, p.AddTag, p.RmTag, params)
					})
				}
				if p.Status != "" {
					return todoEditStatus(store, agentID, p.ID, p.IDs, p.Status, p.Reason, p.Text, p.Title, p.Append, p.Priority, p.Tag, p.AddTag, p.RmTag, params)
				}
				return todoEdit(store, agentID, p.ID, p.IDs, p.Text, p.Title, p.Append, p.Priority, p.Tag, p.AddTag, p.RmTag, params)
			case "remove":
				return todoRemove(store, agentID, p.ID, p.IDs)
			default:
				return ToolResult{}, fmt.Errorf("unknown action: %s (use add, list, search, get, complete, drop, reopen, start, edit, or remove)", p.Action)
			}
		},
	}
}

// FormatTodoLine formats a single todo item as a markdown line.
func FormatTodoLine(item memory.TodoItem) string {
	return formatTodoLineOpts(item, true)
}

func formatTodoLineOpts(item memory.TodoItem, showMarker bool) string {
	pri := item.Priority
	if pri == "medium" {
		pri = "med"
	}
	// First line: metadata (ID, marker, priority, tags, age).
	var meta []string
	if showMarker {
		marker := "[ ]"
		switch item.Status {
		case "started":
			marker = "[>]"
		case "done":
			marker = "[x]"
		case "dropped":
			marker = "[-]"
		}
		meta = append(meta, fmt.Sprintf("**#%d** %s `%s`", item.ID, marker, pri))
	} else {
		meta = append(meta, fmt.Sprintf("**#%d** `%s`", item.ID, pri))
	}
	if item.Tags != "" {
		var tags []string
		for _, t := range strings.Split(item.Tags, ",") {
			t = strings.TrimSpace(t)
			if t != "" {
				tags = append(tags, t)
			}
		}
		if len(tags) > 0 {
			meta = append(meta, fmt.Sprintf("`%s`", strings.Join(tags, ", ")))
		}
	}
	if badge := todoCheckBadge(item.Check); badge != "" {
		meta = append(meta, "`"+badge+"`")
	}
	line := strings.Join(meta, " ")
	ts := formatTodoAge(item)
	if (item.Status == "done" || item.Status == "dropped") && item.CloseReason != "" {
		line += fmt.Sprintf(" — *%s — %s*", ts, item.CloseReason)
	} else {
		line += fmt.Sprintf(" — *%s*", ts)
	}
	// Second line: description text.
	line += "\n" + item.Text
	return line
}

// FormatTodoLines formats a slice of todo items, separated by divider lines.
// Status markers are omitted when all items share the same status.
func FormatTodoLines(items []memory.TodoItem) string {
	showMarker := !allSameStatus(items)
	lines := make([]string, len(items))
	for i, item := range items {
		lines[i] = formatTodoLineOpts(item, showMarker)
	}
	return strings.Join(lines, "\n---\n")
}

// allSameStatus returns true if all items have the same status.
func allSameStatus(items []memory.TodoItem) bool {
	if len(items) <= 1 {
		return true
	}
	s := items[0].Status
	for _, item := range items[1:] {
		if item.Status != s {
			return false
		}
	}
	return true
}

// FormatTodoTable formats a slice of todo items as a markdown table.
func FormatTodoTable(items []memory.TodoItem) string {
	// Check if any items have tags.
	hasTags := false
	for _, item := range items {
		if item.Tags != "" {
			hasTags = true
			break
		}
	}

	cols := []display.Column{
		{Header: "#", Align: display.AlignRight},
		{Header: ""},
		{Header: "Pri"},
	}
	if hasTags {
		cols = append(cols, display.Column{Header: "Tags"})
	}
	cols = append(cols, display.Column{Header: "Text"}, display.Column{Header: "Age"})

	rows := make([][]string, len(items))
	for i, item := range items {
		marker := "[ ]"
		switch item.Status {
		case "started":
			marker = "[>]"
		case "done":
			marker = "[x]"
		case "dropped":
			marker = "[-]"
		}
		text := item.Text
		if badge := todoCheckBadge(item.Check); badge != "" {
			text = "[" + badge + "] " + text
		}
		if (item.Status == "done" || item.Status == "dropped") && item.CloseReason != "" {
			text += " — " + item.CloseReason
		}
		pri := item.Priority
		if pri == "medium" {
			pri = "med"
		}
		row := []string{
			fmt.Sprintf("%d", item.ID),
			marker,
			pri,
		}
		if hasTags {
			var parts []string
			for _, t := range strings.Split(item.Tags, ",") {
				t = strings.TrimSpace(t)
				if t == "" {
					continue
				}
				if len(t) > 8 {
					t = t[:8]
				}
				parts = append(parts, t)
			}
			row = append(row, strings.Join(parts, " "))
		}
		row = append(row, text, formatCompactAge(item))
		rows[i] = row
	}
	return display.MarkdownTable(cols, rows)
}

// formatCompactAge returns a compact age string for a todo item.
func formatCompactAge(item memory.TodoItem) string {
	if (item.Status == "done" || item.Status == "dropped") && item.CompletedAt != nil {
		return display.CompactRelativeTime(*item.CompletedAt)
	}
	if !item.UpdatedAt.IsZero() && !item.CreatedAt.IsZero() && !item.UpdatedAt.Equal(item.CreatedAt) {
		return display.CompactRelativeTime(item.UpdatedAt)
	}
	return display.CompactRelativeTime(item.CreatedAt)
}

func todoAdd(store *memory.TodoStore, agentID, text, title, priority, tag string) (ToolResult, error) {
	id, pri, err := addTodoItem(store, agentID, text, title, priority, tag)
	if err != nil {
		return ToolResult{}, err
	}
	return TextResult(fmt.Sprintf("Added #%d (%s)", id, pri)), nil
}

// addTodoItem stores a new item and returns its id and stored priority.
func addTodoItem(store *memory.TodoStore, agentID, text, title, priority, tag string) (int64, string, error) {
	if text == "" && title == "" {
		return 0, "", fmt.Errorf("text (or title) is required for add")
	}
	// #2075: title used to be composed in the foci_todo bash only, so a direct
	// tool call's title was dropped. Composing here serves every caller.
	if title != "" {
		text = composeTitledText(title, text)
	}
	// Normalised here too (the store repeats it) so the echo names what was
	// stored — "Added #N (medium)", not the caller's "med".
	pri, err := memory.NormalizePriority(priority)
	if err != nil {
		return 0, "", err
	}
	id, err := store.Add(agentID, text, pri, tag)
	if err != nil {
		return 0, "", fmt.Errorf("add todo: %w", err)
	}
	if pri == "" {
		pri = "medium"
	}
	return id, pri, nil
}

// Sort orders each action accepts. Kept as explicit lists rather than derived from
// the schema enum because they DIFFER: "relevance" is meaningful only when there is
// a query to be relevant to.
//
// Validated rather than defaulted (#1773-adjacent, found via 217d8772): the store's
// ORDER BY switch falls through to PRIORITY for anything it does not recognise, so a
// typo — or `relevance` passed to list — quietly returned priority order. That is
// worse than a hard failure, because the caller gets a well-formed, plausibly-ordered
// list that answers a different question than the one they asked.
var (
	listSortOrders   = []string{"created", "updated", "closed", "priority", "id", "due"}
	searchSortOrders = []string{"relevance", "created", "updated", "closed", "priority", "id"}
)

// checkSort rejects a sort value the action cannot honour. An empty value means
// "use the default" and is always allowed.
func checkSort(action, sort string, valid []string) error {
	if sort == "" {
		return nil
	}
	for _, v := range valid {
		if sort == v {
			return nil
		}
	}
	return fmt.Errorf("unknown sort %q for %s; valid: %s", sort, action, strings.Join(valid, ", "))
}

func todoList(store *memory.TodoStore, agentID, status, tag, priority, sort string, reverse bool, limit int, jsonl bool, truncate int) (ToolResult, error) {
	if err := checkSort("list", sort, listSortOrders); err != nil {
		return ToolResult{}, err
	}
	// Defaults: 10 most recently created active todos; for the todos a
	// pending check hides, the order their checks run in.
	if sort == "" {
		sort = "created"
		if status == memory.StatusChecking {
			sort = "due"
		}
	}
	if limit == 0 {
		limit = 10
	}
	var tags []string
	if tag != "" {
		tags = []string{tag}
	}
	items, err := store.List(agentID, status, tags, priority, sort, reverse, limit)
	if err != nil {
		return ToolResult{}, fmt.Errorf("list todos: %w", err)
	}
	if jsonl {
		out := todoJSONL(items, truncate)
		if len(items) == limit {
			if total, cerr := store.CountList(agentID, status, tags, priority); cerr == nil && total > len(items) {
				out += jsonLine(map[string]any{"truncated": true, "shown": len(items), "total": total,
					"note": "pass --limit higher to see the rest"})
			}
		}
		return TextResult(out), nil
	}
	if len(items) == 0 {
		switch status {
		case "":
			return TextResult("No todos."), nil
		case "active":
			return TextResult("No active todos."), nil
		case memory.StatusChecking:
			return TextResult("No todos waiting on a check."), nil
		default:
			return TextResult(fmt.Sprintf("No %s todos.", status)), nil
		}
	}
	out := formatTodoLinesTruncated(items, truncate)
	// A capped result and a complete one are otherwise byte-for-byte
	// identical (#1957) — the reader's only defence is already knowing the
	// population size, which is exactly what they were asking to find out.
	// Only worth a COUNT query when the cap was actually hit.
	if len(items) == limit {
		if total, cerr := store.CountList(agentID, status, tags, priority); cerr == nil && total > len(items) {
			out += fmt.Sprintf("\n\n— showing %d of %d matches; pass --limit higher to see the rest", len(items), total)
		}
	}
	return TextResult(out), nil
}

func todoSearch(store *memory.TodoStore, agentID, query, status, sort string, reverse bool, limit int, jsonl bool, truncate int) (ToolResult, error) {
	if query == "" {
		return ToolResult{}, fmt.Errorf("query is required for search")
	}
	// Normalize status filter for search (same aliases as list).
	statusFilter, err := normalizeStatusFilter(status)
	if err != nil {
		return ToolResult{}, err
	}
	// normalizeStatusFilter returns "active" for empty — but for search
	// we default to no filter (search all statuses) unless explicitly set.
	if status == "" {
		statusFilter = ""
	}
	if err := checkSort("search", sort, searchSortOrders); err != nil {
		return ToolResult{}, err
	}
	if sort == "" {
		sort = "relevance"
	}
	items, err := store.Search(agentID, query, &memory.TodoSearchOpts{
		Status:  statusFilter,
		Sort:    sort,
		Reverse: reverse,
		Limit:   limit,
	})
	if err != nil {
		return ToolResult{}, fmt.Errorf("search todos: %w", err)
	}
	if jsonl {
		out := todoJSONL(items, truncate)
		if effective := searchEffectiveLimit(limit); len(items) == effective {
			out += jsonLine(map[string]any{"truncated": true, "shown": len(items),
				"note": fmt.Sprintf("result may be truncated at the --limit of %d; pass --limit higher to see more", effective)})
		}
		return TextResult(out), nil
	}
	if len(items) == 0 {
		return TextResult(fmt.Sprintf("No todos matching %q.", query)), nil
	}
	out := formatTodoLinesTruncated(items, truncate)
	// Search has no cheap exact total: bleve doesn't index status/tags/
	// priority, so results are post-filtered in Go after an overfetch and an
	// exact count would need to reconstruct that overfetch itself. Per
	// #1957, a bare truncation marker (no total) still fixes the dangerous
	// case — the harm is the silence, not the missing number — so flag it
	// whenever the cap was hit rather than pretend to know the true count.
	if effectiveLimit := searchEffectiveLimit(limit); len(items) == effectiveLimit {
		out += fmt.Sprintf("\n\n— result may be truncated at the --limit of %d; pass --limit higher to see more", effectiveLimit)
	}
	return TextResult(out), nil
}

func todoGet(store *memory.TodoStore, agentID string, id int64, jsonl bool) (ToolResult, error) {
	if id == 0 {
		return ToolResult{}, fmt.Errorf("id is required for get")
	}
	item, err := store.Get(agentID, id)
	if err != nil {
		return ToolResult{}, fmt.Errorf("get todo: %w", err)
	}
	if jsonl {
		return TextResult(jsonLine(todoJSONRecordFor(*item, 0))), nil
	}
	out := FormatTodoLine(*item)
	if item.Check != nil {
		out += "\n\n" + TodoCheckSummary(item.Check)
	}
	return TextResult(out), nil
}

// searchEffectiveLimit is the cap store.Search applies for a given --limit.
func searchEffectiveLimit(limit int) int {
	if limit <= 0 {
		return 10
	}
	return limit
}

// JSONL output (#2048). list/list-all/search/get switch to one JSON object per
// line when the caller pipes foci_todo's stdout (so head/grep/jq work per item)
// or passes --format jsonl. The markdown path is untouched.
const (
	todoJSONLTitleMax = 120 // runes; list titles, only when truncating — get is never cut
)

// todoTruncateDefault is the per-item character cap list/search apply to an
// unpiped call. Measured 2026-10-08: the open list's item texts had a median
// of ~640 chars and a p90 of ~2,000, so a full 141-item list printed 160KB;
// 300 keeps roughly the title and first paragraph.
const todoTruncateDefault = 300

// todoTruncateFor resolves --truncate: an explicit value wins (0 = none);
// otherwise a piped stdout gets the full text (the pipe's consumer filters)
// and every other caller, the API tool path included, gets the default cap.
func todoTruncateFor(ctx context.Context, explicit *int) int {
	if explicit != nil {
		if *explicit < 0 {
			return 0
		}
		return *explicit
	}
	if OutputHintsFromContext(ctx).StdoutPiped {
		return 0
	}
	return todoTruncateDefault
}

// formatTodoLinesTruncated is FormatTodoLines with each item's text cut to n
// runes (n <= 0: untouched). A cut item ends with a marker carrying the hidden
// length and the id to fetch the rest with.
func formatTodoLinesTruncated(items []memory.TodoItem, n int) string {
	if n > 0 {
		cut := make([]memory.TodoItem, len(items))
		for i, item := range items {
			if r := []rune(item.Text); len(r) > n {
				item.Text = fmt.Sprintf("%s… [+%d chars: get %d]", string(r[:n]), len(r)-n, item.ID)
			}
			cut[i] = item
		}
		items = cut
	}
	return FormatTodoLines(items)
}

// todoWantsJSONL resolves the output form from the exec-bridge hints: an
// explicit --format wins, otherwise a piped stdout means JSONL. Callers
// without hints (the API tool path, a plain shell call) get markdown.
func todoWantsJSONL(ctx context.Context) (bool, error) {
	h := OutputHintsFromContext(ctx)
	switch h.Format {
	case "jsonl", OutputFormatJSON: // --json is todo's JSONL (#1215)
		return true, nil
	case "md":
		return false, nil
	case "":
		return h.StdoutPiped, nil
	default:
		return false, fmt.Errorf("unknown output format %q (use jsonl or md)", h.Format)
	}
}

// todoMarkJSONL flags a JSONL result as already machine-readable, so the exec
// bridge passes it through to a --json caller instead of wrapping it.
func todoMarkJSONL(jsonl bool) func(ToolResult, error) (ToolResult, error) {
	return func(r ToolResult, err error) (ToolResult, error) {
		r.JSON = jsonl && err == nil
		return r, err
	}
}

// todoJSONRecord is one JSONL line. Tags is always an array (never null) so
// `jq '.tags[]'` works on untagged items.
type todoJSONRecord struct {
	ID          int64    `json:"id"`
	Status      string   `json:"status"`
	Priority    string   `json:"priority"`
	Tags        []string `json:"tags"`
	Title       string   `json:"title"`
	CreatedAt   string   `json:"created_at"`
	UpdatedAt   string   `json:"updated_at"`
	ClosedAt    string   `json:"closed_at,omitempty"`
	CloseReason string   `json:"close_reason,omitempty"`
	Body        string   `json:"body"`
	// Check is the todo's scheduled check (#3505), absent when it has none.
	Check *todoCheckJSON `json:"check,omitempty"`
}

// todoJSONRecordFor builds the record for item. excerpt > 0 (list/search
// with --truncate) shortens the title and collapses the body to a one-line
// excerpt of that many runes; 0 (get, or no truncation) keeps both verbatim.
func todoJSONRecordFor(item memory.TodoItem, excerpt int) todoJSONRecord {
	title, body := splitTodoTitle(item.Text)
	if excerpt > 0 {
		title = truncateRunes(title, todoJSONLTitleMax)
		body = truncateRunes(strings.Join(strings.Fields(body), " "), excerpt)
	}
	tags := []string{}
	for _, t := range strings.Split(item.Tags, ",") {
		if t = strings.TrimSpace(t); t != "" {
			tags = append(tags, t)
		}
	}
	rec := todoJSONRecord{
		ID:          item.ID,
		Status:      item.Status,
		Priority:    item.Priority,
		Tags:        tags,
		Title:       title,
		CreatedAt:   item.CreatedAt.UTC().Format(time.RFC3339),
		UpdatedAt:   item.UpdatedAt.UTC().Format(time.RFC3339),
		CloseReason: item.CloseReason,
		Body:        body,
		Check:       todoCheckJSONFor(item.Check),
	}
	if item.CompletedAt != nil {
		rec.ClosedAt = item.CompletedAt.UTC().Format(time.RFC3339)
	}
	return rec
}

// splitTodoTitle splits item text into its headline and the rest: the first
// line, with the bold "*Title*" markers add --title writes stripped off.
func splitTodoTitle(text string) (title, body string) {
	title, body, _ = strings.Cut(text, "\n")
	if len(title) >= 2 && strings.HasPrefix(title, "*") && strings.HasSuffix(title, "*") && !strings.Contains(title[1:len(title)-1], "*") {
		title = title[1 : len(title)-1]
	}
	return title, strings.TrimLeft(body, "\n")
}

// todoJSONL renders items one record per line; no items is empty output.
func todoJSONL(items []memory.TodoItem, excerpt int) string {
	var b strings.Builder
	for _, item := range items {
		b.WriteString(jsonLine(todoJSONRecordFor(item, excerpt)))
	}
	return b.String()
}

// jsonLine marshals v as one newline-terminated line. Every line, the last
// included, ends in a newline so `wc -l` and `while read` see every record.
//
// HTML escaping is off so angle brackets and ampersands stay literal for grep.
func jsonLine(v any) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		// Only reachable for unmarshalable types, which the callers never pass.
		return fmt.Sprintf("{\"error\":%q}\n", err.Error())
	}
	return b.String()
}

// normalizeStatusFilter maps status filter aliases to canonical values for
// list and search. Returns "active" for empty (excludes done/dropped) and the
// empty string for "all" (show everything). As a FILTER "closed" means done
// or dropped (#2817); it is only ambiguous as a target state (normalizeState).
// An unknown value is an error: it used to pass through and match nothing,
// so a typo read as "No <typo> todos."
func normalizeStatusFilter(s string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "all":
		return "", nil
	case "active":
		return "active", nil
	case "closed":
		return "closed", nil
	case "open", "reopen", "reopened":
		return "open", nil
	case "started", "in_progress", "in-progress", "wip", "working":
		return "started", nil
	case "done", "complete", "completed":
		return "done", nil
	case "dropped", "drop", "cancelled", "canceled":
		return "dropped", nil
	case memory.StatusChecking, "checks", "checked":
		return memory.StatusChecking, nil
	case "":
		return "active", nil
	default:
		return "", fmt.Errorf("unknown status %q; valid: active, open, started, closed, done, dropped, checking, all", s)
	}
}

// normalizeState maps state aliases to canonical values.
// "closed" is deliberately not mapped — it's ambiguous (could mean done or dropped).
func normalizeState(s string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "open", "reopen", "reopened":
		return "open", nil
	case "started", "in_progress", "in-progress", "wip", "working":
		return "started", nil
	case "done", "complete", "completed":
		return "done", nil
	case "dropped", "drop", "cancelled", "canceled":
		return "dropped", nil
	case "":
		return "", fmt.Errorf("state is required for transition (use 'open', 'started', 'done', or 'dropped')")
	default:
		return "", fmt.Errorf("unknown state %q (use 'open', 'started', 'done', or 'dropped')", s)
	}
}

func todoTransition(store *memory.TodoStore, agentID string, id int64, ids []int64, state, reason string) (ToolResult, error) {
	target, err := normalizeState(state)
	if err != nil {
		return ToolResult{}, err
	}
	if err := memory.RequireCloseReason(target, reason); err != nil {
		return ToolResult{}, err
	}
	resolved, err := resolveIDs(id, ids)
	if err != nil {
		return ToolResult{}, err
	}
	var results []string
	for _, rid := range resolved {
		if err := store.Transition(agentID, rid, target, reason); err != nil {
			results = append(results, fmt.Sprintf("#%d: error: %v", rid, err))
		} else {
			results = append(results, fmt.Sprintf("#%d: %s", rid, target))
		}
	}
	return TextResult(strings.Join(results, "\n")), nil
}

// todoEditStatus serves edit (and its alias update) with a status (#3392,
// Dick 2026-12-16): "--status X calls the existing verb for X
// (complete/drop/reopen/start), never sets the field directly". The status
// goes through normalizeState and todoTransition, the same path those four
// verbs take, so the close-reason rule and the completed_at/close_reason
// bookkeeping are theirs. Any other edit fields given are applied first, by
// todoEdit; everything that can be refused is checked before either write, so
// a missing close reason does not leave a half-applied edit.
//
// reason is the close reason for done/dropped, as on complete/drop. For
// open/started (whose verbs take no reason) a reason is appended to the body,
// as --note does on a plain edit, rather than dropped.
func todoEditStatus(store *memory.TodoStore, agentID string, id int64, ids []int64, status, reason, text, title string, appendText bool, priority, tag, addTag, removeTag string, params json.RawMessage) (ToolResult, error) {
	target, err := normalizeState(status)
	if err != nil {
		return ToolResult{}, fmt.Errorf("edit --status: %w", err)
	}
	if target != "done" && target != "dropped" && reason != "" {
		if text != "" {
			return ToolResult{}, fmt.Errorf("edit: status %s takes no close reason, and text was also given; put the note in text", target)
		}
		text, appendText, reason = reason, true, ""
	}
	if err := memory.RequireCloseReason(target, reason); err != nil {
		return ToolResult{}, err
	}
	if _, err := resolveIDs(id, ids); err != nil {
		return ToolResult{}, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(params, &raw); err != nil {
		return ToolResult{}, fmt.Errorf("unmarshal params: %w", err)
	}
	_, setTags := raw["tag"]
	var out []string
	if text != "" || title != "" || priority != "" || setTags || addTag != "" || removeTag != "" {
		res, err := todoEdit(store, agentID, id, ids, text, title, appendText, priority, tag, addTag, removeTag, params)
		if err != nil {
			return ToolResult{}, err
		}
		out = append(out, res.Text)
	}
	res, err := todoTransition(store, agentID, id, ids, target, reason)
	if err != nil {
		return ToolResult{}, err
	}
	out = append(out, res.Text)
	return TextResult(strings.Join(out, "\n")), nil
}

func todoEdit(store *memory.TodoStore, agentID string, id int64, ids []int64, text, title string, appendText bool, priority, tag, addTag, removeTag string, params json.RawMessage) (ToolResult, error) {
	resolved, err := resolveIDs(id, ids)
	if err != nil {
		return ToolResult{}, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(params, &raw); err != nil {
		return ToolResult{}, fmt.Errorf("unmarshal params: %w", err)
	}
	_, setTags := raw["tag"]

	// title follows the same sentinel convention as text/priority (empty means
	// "leave alone"), NOT tag's raw-JSON-presence convention (empty + present
	// means "clear"). A title must never be settable to empty — neither by
	// omission nor by an explicit "" — so there is deliberately no way to ask
	// for the tag-style "clear" behaviour here.
	// #2198: add_tag/remove_tag change single tags against each item's OWN
	// current set (so a bulk --ids edit keeps every item's other tags), where
	// tag replaces the set. Mixing the two has no single sensible meaning.
	addTags, rmTags := splitTags(addTag), splitTags(removeTag)
	deltaTags := len(addTags) > 0 || len(rmTags) > 0
	if deltaTags && setTags {
		return ToolResult{}, fmt.Errorf("edit: tag replaces the whole tag set; use it OR add_tag/remove_tag, not both")
	}
	for _, a := range addTags {
		if slices.Contains(rmTags, a) {
			return ToolResult{}, fmt.Errorf("edit: tag %q is in both add_tag and remove_tag", a)
		}
	}
	if text == "" && title == "" && priority == "" && !setTags && !deltaTags {
		return ToolResult{}, fmt.Errorf("edit requires at least one of: text, title, priority, tag, add_tag, remove_tag")
	}
	// Validate once up front: a bad priority is the caller's error, not a
	// per-item one, and must not half-apply a bulk edit's other fields.
	if priority, err = memory.NormalizePriority(priority); err != nil {
		return ToolResult{}, err
	}
	if appendText && text == "" {
		return ToolResult{}, fmt.Errorf("edit: append requires text")
	}
	if appendText && title != "" {
		return ToolResult{}, fmt.Errorf("edit: title cannot be combined with append — retitle in a separate edit")
	}
	var results []string
	for _, rid := range resolved {
		oldItem, getErr := store.Get(agentID, rid)
		finalText := text
		if title != "" {
			base := text
			if base == "" {
				// No simultaneous text replacement — retitle the item's
				// CURRENT text. Requires the just-fetched oldItem; if that
				// fetch failed, do NOT fall back to an empty base, which
				// would silently discard the existing body instead of just
				// failing this item.
				if getErr != nil {
					results = append(results, fmt.Sprintf("#%d: error: %v", rid, getErr))
					continue
				}
				base = oldItem.Text
			}
			finalText = retitleItemText(base, title)
		}
		// #3388 (Dick, 2026-12-16): without --title, a --text replace keeps
		// the item's bold *Title* line and replaces only the body. Before,
		// it replaced the whole stored text, so a multi-line value silently
		// became a new title. Needs the just-fetched oldItem: without it the
		// title cannot be kept, and replacing the whole text is the clobber
		// this guards against.
		keptTitle, titleKept := "", false
		if title == "" && text != "" && !appendText {
			if getErr != nil {
				results = append(results, fmt.Sprintf("#%d: error: %v", rid, getErr))
				continue
			}
			if t, ok := itemTitleLine(oldItem.Text); ok {
				keptTitle, titleKept = t, true
				finalText = composeTitledText(t, text)
			}
		}
		itemTag, itemSetTags := tag, setTags
		if deltaTags {
			// Computed from the just-fetched oldItem; without it there is no
			// set to apply the delta to, and an empty base would wipe the
			// item's other tags, the exact failure #2198 exists to prevent.
			if getErr != nil {
				results = append(results, fmt.Sprintf("#%d: error: %v", rid, getErr))
				continue
			}
			itemTag, itemSetTags = applyTagDelta(oldItem.Tags, addTags, rmTags), true
		}
		item, err := store.Edit(agentID, rid, finalText, priority, itemTag, itemSetTags, appendText)
		if err != nil {
			results = append(results, fmt.Sprintf("#%d: error: %v", rid, err))
			continue
		}
		if getErr != nil {
			tags := memory.FormatTags(item.Tags)
			results = append(results, fmt.Sprintf("#%d: updated [%s]%s %s", item.ID, item.Priority, tags, item.Text))
			continue
		}
		var changes []string
		switch {
		case title != "":
			// The composed text also carries any --text change in the same
			// call; leading with the title is the useful headline, and the
			// underlying text diff for a rename-only edit is just the title
			// line moving, which describeTextChange would render unhelpfully.
			changes = append(changes, fmt.Sprintf("title: → %q", title))
		case titleKept:
			// Describe the BODY change: the title line did not move, and
			// naming it kept tells a caller used to the old whole-text
			// replace what happened to it.
			oldBody := todoTitleLineRe.FindStringSubmatch(oldItem.Text)[1]
			if oldBody != text {
				changes = append(changes, describeTextChange(oldBody, text, false)+fmt.Sprintf(" (title %q kept)", keptTitle))
			}
		case text != "" && oldItem.Text != item.Text:
			changes = append(changes, describeTextChange(oldItem.Text, item.Text, appendText))
		}
		if priority != "" && oldItem.Priority != item.Priority {
			changes = append(changes, fmt.Sprintf("priority: %s → %s", oldItem.Priority, item.Priority))
		}
		if itemSetTags && oldItem.Tags != item.Tags {
			oldTags := memory.FormatTags(oldItem.Tags)
			newTags := memory.FormatTags(item.Tags)
			if oldTags == "" {
				oldTags = "(none)"
			}
			if newTags == "" {
				newTags = "(none)"
			}
			change := fmt.Sprintf("tags: %s → %s", oldTags, newTags)
			// tag REPLACES the set, so name what the caller dropped: a tag
			// not repeated is otherwise lost without a word (Dick, 2026-09-30).
			if removed := removedTags(oldItem.Tags, item.Tags); len(removed) > 0 {
				change += " (removed: " + strings.Join(removed, ",") + ")"
			}
			changes = append(changes, change)
		}
		if len(changes) == 0 {
			results = append(results, fmt.Sprintf("#%d: no changes", rid))
		} else {
			results = append(results, fmt.Sprintf("#%d: %s", rid, strings.Join(changes, ", ")))
		}
	}
	return TextResult(strings.Join(results, "\n")), nil
}

// todoTitleLineRe matches the bold "*Title*" headline line that todoAdd's
// title composes at the front of an item's text (#941: `*%s*\n\n%s`, or
// bare `*%s*` when there's no body). Captures the body that follows, if any.
var todoTitleLineRe = regexp.MustCompile(`(?s)\A\*[^\n]*\*(?:\n\n(.*))?\z`)

// retitleItemText returns text with its leading bold title line replaced by
// newTitle, preserving everything after it untouched. If text has no such
// line yet (or is empty), newTitle is prepended as a new title line ahead of
// whatever text there was — so retitling an item that predates the --title
// convention, or was never given one, still does something useful (#1714).
func retitleItemText(text, newTitle string) string {
	body := text
	if m := todoTitleLineRe.FindStringSubmatch(text); m != nil {
		body = m[1]
	}
	return composeTitledText(newTitle, body)
}

// itemTitleLine returns the title held in text's leading bold "*Title*" line
// (the form todoTitleLineRe matches), and false when text has none.
func itemTitleLine(text string) (string, bool) {
	if todoTitleLineRe.FindStringSubmatch(text) == nil {
		return "", false
	}
	line, _, _ := strings.Cut(text, "\n")
	return line[1 : len(line)-1], true
}

// composeTitledText builds item text from a headline and a body in the bold
// "*Title*" form splitTodoTitle and todoTitleLineRe read.
func composeTitledText(title, body string) string {
	if body == "" {
		return "*" + title + "*"
	}
	return "*" + title + "*\n\n" + body
}

// editSummaryTextBudget is the combined old+new length below which an edit
// summary still quotes both bodies verbatim. Small edits are the interactive
// case where seeing the exact before and after IS the confirmation; the terse
// form exists to stop a LARGE body being echoed, not to withhold information.
const editSummaryTextBudget = 200

// describeTextChange renders an edit's text change without echoing a large body
// back at the caller (#1764).
//
// The old summary printed `text: <old> → <new>` unconditionally, so appending a
// ~900-char note to a 50KB ticket returned ~100KB — enough to trip the
// oversized-tool-result guard, which persists the result to a file and leaves
// the one fact the caller wanted (did the note land?) out of the preview. The
// cost scales with the ticket's existing size, so the long-running investigation
// tickets that get annotated most are precisely the ones that cost most to
// annotate. #227 fixed this class for priority and tags and never reached text.
//
// On an APPEND the echo is doubly redundant: the new body is the old body plus
// the exact string the caller just passed in. What they cannot compute is the
// size, so that is what this reports.
func describeTextChange(oldText, newText string, appended bool) string {
	oldLen, newLen := utf8.RuneCountInString(oldText), utf8.RuneCountInString(newText)
	if appended {
		return fmt.Sprintf("text: appended %d chars (now %d)", newLen-oldLen, newLen)
	}
	if len(oldText)+len(newText) <= editSummaryTextBudget {
		return fmt.Sprintf("text: %s → %s", oldText, newText)
	}
	return fmt.Sprintf("text: replaced %d chars with %d chars", oldLen, newLen)
}

func todoRemove(store *memory.TodoStore, agentID string, id int64, ids []int64) (ToolResult, error) {
	resolved, err := resolveIDs(id, ids)
	if err != nil {
		return ToolResult{}, err
	}
	var results []string
	for _, rid := range resolved {
		if err := store.Remove(agentID, rid); err != nil {
			results = append(results, fmt.Sprintf("#%d: error: %v", rid, err))
		} else {
			results = append(results, fmt.Sprintf("#%d: removed", rid))
		}
	}
	return TextResult(strings.Join(results, "\n")), nil
}

// formatTodoAge returns a concise age string for a todo item (no parens/formatting).
func formatTodoAge(item memory.TodoItem) string {
	if (item.Status == "done" || item.Status == "dropped") && item.CompletedAt != nil {
		return item.Status + " " + display.RelativeTime(*item.CompletedAt)
	}
	if !item.UpdatedAt.IsZero() && !item.CreatedAt.IsZero() && !item.UpdatedAt.Equal(item.CreatedAt) {
		return "updated " + display.RelativeTime(item.UpdatedAt)
	}
	return display.RelativeTime(item.CreatedAt)
}

func resolveIDs(id int64, ids []int64) ([]int64, error) {
	if id != 0 && len(ids) > 0 {
		return nil, fmt.Errorf("use id or ids, not both")
	}
	if id != 0 {
		return []int64{id}, nil
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("id is required")
	}
	return ids, nil
}

// splitTags splits a comma-separated tag list, trimming and dropping empties.
func splitTags(s string) []string {
	var out []string
	for _, t := range strings.Split(s, ",") {
		if t = strings.TrimSpace(t); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// applyTagDelta returns the comma-separated tag set current (comma-separated)
// with remove taken out and add appended, preserving current's order and
// never duplicating a tag (#2198).
func applyTagDelta(current string, add, remove []string) string {
	var out []string
	for _, t := range append(splitTags(current), add...) {
		if !slices.Contains(remove, t) && !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	return strings.Join(out, ",")
}

// removedTags returns the tags in before (comma-separated) that are not in
// after, in before's order.
func removedTags(before, after string) []string {
	kept := map[string]bool{}
	for _, t := range strings.Split(after, ",") {
		if t = strings.TrimSpace(t); t != "" {
			kept[t] = true
		}
	}
	var removed []string
	for _, t := range strings.Split(before, ",") {
		if t = strings.TrimSpace(t); t != "" && !kept[t] {
			removed = append(removed, t)
		}
	}
	return removed
}
