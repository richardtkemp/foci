package autoapprove

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"foci/internal/execguard"
	"foci/internal/secrets"
	"mvdan.cc/sh/v3/syntax"
)

// Rule is a parsed permission auto-approve rule.
type Rule struct {
	ToolName string // e.g. "Bash", "Read", "Edit"
	Pattern  string // e.g. "git *", "/home/foci/**" — empty means match any input
	// readonlyGit marks ReadonlyGitRule: the rule matches a git command
	// only when readonlyGitSegmentSafe accepts it, never by pattern (#2734).
	readonlyGit bool
}

// CommonReadonlyRules is the built-in list of safe, read-only tools and
// commands that are auto-approved when auto_approve_common_readonly is true.
// Format matches user-facing rules: "ToolName" or "ToolName:pattern".
var CommonReadonlyRules = []string{
	// Read-only tools — blanket access everywhere.
	"Search",
	"Glob",
	"Grep",
	"Read",
	"WebSearch",
	"WebFetch",
	// Basic shell commands — read-only, safe to auto-approve.
	"Bash:ls",
	"Bash:echo",
	"Bash:cat",
	"Bash:head",
	"Bash:tail",
	"Bash:wc",
	"Bash:sort",
	"Bash:cut",
	"Bash:tr",
	"Bash:diff",
	"Bash:stat",
	"Bash:file",
	"Bash:which",
	"Bash:date",
	"Bash:pwd",
	"Bash:id",
	"Bash:uname",
	"Bash:ps",
	"Bash:ss",
	"Bash:du",
	"Bash:df",
	// Search/filter tools.
	"Bash:grep",
	"Bash:rg",
	"Bash:ack",
	"Bash:sed",
	"Bash:find",
	// Shell test expressions — purely conditional, no side effects.
	"Bash:test",
	"Bash:[",
	"Bash:[[",
	// Compressed file inspection.
	"Bash:zcat",
	"Bash:zgrep",
	// Encoding/decoding — read stdin/file, write stdout, no side effects.
	"Bash:base64",
	// Environment and system inspection.
	"Bash:env",
	"Bash:crontab -l",
	"Bash:npm list",
	// System logs.
	"Bash:journalctl",
	// Go read-only subcommands.
	"Bash:go env",
	"Bash:go version",
	"Bash:go doc",
	"Bash:go help",
	"Bash:go list",
	"Bash:go vet",
	// Data tools.
	"Bash:jq",
	"Bash:yq",
	"Bash:mds",
	"Bash:mdq",
	// sqlite3 needs BOTH -readonly and -safe (#3064): -readonly guards the
	// database file only, and the CLI's writefile() writes any file under
	// it; -safe refuses that and every function or dot-command that reaches
	// the filesystem or a shell. Either order.
	"Bash:sqlite3 -readonly -safe",
	"Bash:sqlite3 -safe -readonly",
	"Bash:/usr/bin/sqlite3 -readonly -safe",
	"Bash:/usr/bin/sqlite3 -safe -readonly",
	// git: read-only subcommands only, judged word by word (#2734). See
	// ReadonlyGitRule for what it refuses and for the configuration-driven
	// programs it cannot.
	ReadonlyGitRule,
}

// Compile parses rule strings into compiled Rules.
func Compile(rules []string) []Rule { return parseAutoApproveRules(rules) }

// MatchWithEnv evaluates an auto-approval request using the exact environment
// inherited by the delegated backend. This is required for shell-interceptor
// variable expansion: the gateway process environment may differ from the
// backend's environment after per-agent overrides and BASH_ENV are applied.
// The second return is a human-readable reason present ONLY when the request
// was denied by the substitutability veto despite matching a rule (#1906).
// Empty otherwise, including for an ordinary no-rule-matched denial.
func MatchWithEnv(rules []Rule, toolName string, input json.RawMessage, env map[string]string) (bool, string) {
	return matchAutoApproveWithEnv(rules, toolName, input, env)
}

// FociShellRulesFor returns auto-approve rules for foci shell functions
// (foci_todo, foci_send_to_chat, foci_remind, etc.) derived from the tools
// registry's ExportedNames. These are always auto-approved — they're foci's
// own wrappers around platform/storage primitives, executed in-process with
// constrained schemas, and have the same risk profile across the set.
//
// Source-of-truth is the registry: any tool registered with ExecExport:true
// gets a rule automatically, and removing one removes its rule. No hand-list
// to drift.
func FociShellRulesFor(execNames []string) []string {
	rules := make([]string, 0, len(execNames))
	for _, name := range execNames {
		rules = append(rules, "Bash:"+name)
	}
	return rules
}

// CommonSafeWriteRules is the built-in list of commands that have side effects
// (network fetches or filesystem writes) but are considered low-risk in a
// workspace-scoped agent. Enabled via auto_approve_common_safe_write (default
// off). Kept distinct from CommonReadonlyRules so operators can opt into
// write/network access separately.
var CommonSafeWriteRules = []string{
	// Network fetches.
	"Bash:curl",
	"Bash:wget",
	// Filesystem scaffolding.
	"Bash:mkdir",
	"Bash:touch",
	// Safe deletion — moves to trash, recoverable.
	"Bash:trash",
	// Go development workflow.
	"Bash:go build",
	"Bash:go test",
	"Bash:go install",
	"Bash:go get",
	"Bash:go mod tidy",
	"Bash:go mod download",
	"Bash:go mod edit",
	"Bash:go clean",
	"Bash:go run",
}

// parseAutoApproveRule splits a rule string into tool name and optional pattern.
// Format: "ToolName" (match any input) or "ToolName:pattern" (match input).
func parseAutoApproveRule(rule string) Rule {
	if idx := strings.IndexByte(rule, ':'); idx >= 0 {
		r := Rule{
			ToolName: rule[:idx],
			Pattern:  rule[idx+1:],
		}
		if pathTypedTools[r.ToolName] {
			r.Pattern = canonicalPathPattern(r.Pattern)
		}
		r.readonlyGit = r.ToolName == "Bash" && r.Pattern == readonlyGitPattern
		return r
	}
	return Rule{ToolName: rule}
}

// canonicalPathPattern puts an absolute path-typed rule pattern into the same
// canonical space as the candidate path, which matchToolAutoApprove resolves
// through secrets.CanonicalPath. Only the literal directory prefix (everything
// before the first glob metacharacter's path element) is resolved; the glob
// tail is kept as written. Without this, a rule naming a symlinked directory
// can never match: on macOS /tmp -> /private/tmp and /home ->
// /System/Volumes/Data/home, so "Edit:/tmp/x/*" would never approve anything.
// Relative and non-path patterns are returned unchanged.
func canonicalPathPattern(pattern string) string {
	if !filepath.IsAbs(pattern) {
		return pattern
	}
	cut := strings.IndexAny(pattern, "*?[")
	if cut < 0 {
		return secrets.CanonicalPath(pattern)
	}
	slash := strings.LastIndexByte(pattern[:cut], '/')
	if slash <= 0 {
		return pattern // glob in the first element: nothing literal to resolve
	}
	return secrets.CanonicalPath(pattern[:slash]) + pattern[slash:]
}

// parseAutoApproveRules parses a slice of rule strings into compiled rules.
func parseAutoApproveRules(rules []string) []Rule {
	parsed := make([]Rule, len(rules))
	for i, r := range rules {
		parsed[i] = parseAutoApproveRule(r)
	}
	return parsed
}

func matchAutoApproveWithEnv(rules []Rule, toolName string, input json.RawMessage, env map[string]string) (bool, string) {
	if toolName == "Bash" {
		return matchBashAutoApprove(rules, input, env)
	}
	return matchToolAutoApprove(rules, toolName, input), ""
}

// EnvironmentFromList converts an exec.Cmd-style environment into the
// effective key/value snapshot used by shell expansion. Later entries for a
// key override earlier entries, matching the environment passed to a child.
func EnvironmentFromList(entries []string) map[string]string {
	env := make(map[string]string, len(entries))
	for _, entry := range entries {
		key, value, ok := strings.Cut(entry, "=")
		if ok && key != "" {
			env[key] = value
		}
	}
	return env
}

// pathTypedTools are tools whose match key is a filesystem path. Their candidate
// path is canonicalized (absolute, symlink-resolved, ".." removed) before glob
// matching so a path-scoped rule such as Write:<workspace>/* cannot be bypassed
// by a traversal like <workspace>/../../../etc/cron.d/x — the trailing "*" would
// otherwise swallow the "../" segments (P1-6). Kept in sync with toolMatchKeys
// by TestPathTypedToolsMatchToolMatchKeys.
var pathTypedTools = map[string]bool{
	"Read":         true,
	"Edit":         true,
	"Write":        true,
	"NotebookEdit": true,
}

// matchToolAutoApprove handles non-Bash tools: any single rule match suffices.
func matchToolAutoApprove(rules []Rule, toolName string, input json.RawMessage) bool {
	matchStr := extractMatchString(toolName, input)
	// Canonicalize path-typed candidates once before matching. Comparing in the
	// same canonical space the workspace rule is built in (see
	// buildAutoApproveRules) closes the ".." traversal and symlink-escape
	// bypasses (P1-6) while preserving legitimate nested-path matches.
	if pathTypedTools[toolName] && filepath.IsAbs(matchStr) {
		matchStr = secrets.CanonicalPath(matchStr)
	}
	for _, r := range rules {
		if r.matchesToolStr(toolName, matchStr) {
			return true
		}
	}
	return false
}

// ---------- AST-based Bash command validation ----------

// wrapperCommands are commands that execute their arguments as a subprocess.
// When these appear as the first word of a simple command with additional
// arguments, the command is rejected (prompted to user) because the wrapper
// could be used to execute any arbitrary command.
//
// Bare invocations (e.g. "env" alone to show environment) are not affected —
// only wrapper + arguments triggers rejection. command, exec, builtin and
// xargs are not here: they are unwrapped instead (runnerWrappers, #2241).
var wrapperCommands = map[string]bool{
	"env":     true,
	"nice":    true,
	"timeout": true,
	"nohup":   true,
	"flock":   true,
	"script":  true,
	"setsid":  true,
	"taskset": true,
	"ionice":  true,
	"strace":  true,
	"watch":   true,
	// Other exec wrappers (#2241): each runs its arguments as a command.
	"stdbuf":      true,
	"busybox":     true,
	"chroot":      true,
	"unshare":     true,
	"nsenter":     true,
	"prlimit":     true,
	"chrt":        true,
	"setpriv":     true,
	"runuser":     true,
	"su":          true,
	"sudo":        true,
	"doas":        true,
	"systemd-run": true,
	"unbuffer":    true,
	"parallel":    true,
	"ltrace":      true,
	"valgrind":    true,
	"firejail":    true,
}

// varSettingCommands are commands that can set shell variables opaquely —
// their effects are invisible to AST analysis. They are always rejected
// (even if a rule matches) because they could set a variable that later
// appears in a bash -c argument, creating an uninspectable code path.
var varSettingCommands = map[string]bool{
	"eval":      true, // executes a string as shell code
	"source":    true, // executes a script file
	".":         true, // POSIX alias for source
	"mapfile":   true, // reads lines into an array variable
	"readarray": true, // alias for mapfile
	"read":      true, // reads input into a variable
	"unset":     true, // removes a previously tracked variable
	"getopts":   true, // writes option state to named variables
}

// matchBashAutoApprove parses a Bash command into an AST and validates every
// command and structural element against the auto-approve rules.
//
// Structural safety checks (AST-level):
//   - Output redirects (>, >>, >|, &>, &>>) are rejected
//   - Process substitution <() is rejected
//   - Command substitution $() and backticks are recursively validated (and
//     an argument of a flag-checked command is rejected outright, #2216)
//   - Brace expansion {a,b} is rejected at the literal level outside
//     flag-checked commands; on flag-checked commands the scanner's brace
//     rule applies in every quoting shape, so braces bash would not expand
//     (double-quoted, separator-free) keep approval (#2216)
//   - Function declarations and coprocesses are rejected
//   - Command wrappers (env, nice, timeout, sudo, etc.) with arguments are
//     rejected; command, exec, builtin and xargs are unwrapped and their
//     inner command checked as if typed (#2241)
//   - Shell interceptors (bash -c, sh -c, etc.) are unwrapped: the inner
//     script is extracted, statically resolved (literals, inline variable
//     assignments, and environment variables), and validated recursively
//     against the same rules. Common options before or after -c are
//     accepted; every other interceptor form is rejected (#2241)
//
// Command-level checks (reusing existing infrastructure):
//   - Each simple command must match at least one Bash auto-approve rule
//   - Commands with known unsafe flags (sed -i, find -exec, sort -o, etc.) are rejected
//   - sed script arguments are scanned for dangerous commands (w, e)
//   - Commands that set variables opaquely (eval, source, read, etc.) are rejected
//   - A command with any environment-variable prefix (X=v cmd) is rejected,
//     and so is a request that changes an exported variable before a later
//     command runs (exportedChangeBeforeCommand) — #2326
//   - A git subcommand that runs a program named in its arguments
//     (rebase --exec, bisect run, …) is rejected (gitRunsNamedProgram) — #2326
func matchBashAutoApprove(rules []Rule, input json.RawMessage, env map[string]string) (bool, string) {
	command := extractMatchString("Bash", input)
	if command == "" {
		return false, ""
	}

	stmts, ok := parseShellScript(command)
	if !ok {
		return false, "" // unparseable → fail safe (prompt user)
	}

	vc := newVarCtx(env)
	if validateParsedCommand(rules, stmts, 0, vc) {
		return true, ""
	}
	return false, vc.denialReason()
}

// parseShellScript parses a command string as bash and returns the top-level
// statements. Returns nil, false if the command is unparseable.
func parseShellScript(command string) ([]*syntax.Stmt, bool) {
	p := syntax.NewParser(syntax.KeepComments(false), syntax.Variant(syntax.LangBash))
	f, err := p.Parse(strings.NewReader(command), "")
	if err != nil {
		return nil, false
	}
	return f.Stmts, true
}

// shellInterceptors are shell interpreters that execute a script passed via -c.
// When such a command is encountered in a form extractShellScript understands
// (-c with common options before or after it, #2241), the script word is
// extracted, statically resolved (literals, inline assignments and the
// environment snapshot), and validated recursively against the same rules.
// This allows safe commands wrapped in e.g. "bash -c 'ls'" to be
// auto-approved, while dangerous inner commands (bash -c 'rm file') are still
// rejected. Every other interceptor form is rejected (prompts user), and so
// is a script word that cannot be resolved statically (a command
// substitution, an unset variable).
var shellInterceptors = map[string]bool{
	"bash": true,
	"sh":   true,
	"dash": true,
	"zsh":  true,
	"ksh":  true,
	"ash":  true,
}

// maxCmdSubstDepth limits recursive validation of nested command substitutions.
const maxCmdSubstDepth = 3

// validateParsedCommand walks a list of statements checking structural safety
// and validating each simple command against rules. depth tracks CmdSubst
// nesting to prevent infinite recursion. vc provides variable resolution
// context for shell interceptor (-c) argument resolution.
func validateParsedCommand(rules []Rule, stmts []*syntax.Stmt, depth int, vc *varCtx) bool {
	// A change to an exported variable reaches every later command's
	// environment, exactly like a prefix assignment (#2326). Checked per
	// statement list so a -c script, parsed from a string, is covered by
	// its own recursive call.
	if exportedChangeBeforeCommand(stmts, vc.environment) {
		return false
	}
	for _, stmt := range stmts {
		// A compound statement can change variables in ways that are not
		// statically modelled (notably loop iterator variables). Do not use
		// the surrounding symbol table for variables it mutates.
		stmtVC := vc.clone()
		markComplexAssignments(stmt, stmtVC)
		if !validateParsedStmt(rules, stmt, depth, stmtVC) {
			return false
		}
		updateVarCtx(stmt, vc)
	}
	return true
}

// validateParsedStmt validates one statement using the variable context that
// applies at that point in the script. Callers advance the context only after
// a complete top-level statement has been validated.
func validateParsedStmt(rules []Rule, stmt *syntax.Stmt, depth int, vc *varCtx) bool {
	// Walk the AST checking structural safety and collecting simple commands.
	// Brace-expansion literals are NOT checked here: since #2216 a
	// flag-checked command's words are judged by the scanner's brace rule,
	// which is exact about quoting, so the historical one-Lit-at-a-time
	// refusal moved to its own pass (stmtHasBraceLiteral) that exempts
	// those commands.
	var commands []*syntax.CallExpr
	var cmdSubsts []*syntax.CmdSubst
	hasContent := false
	safe := true
	// One printer for every word this function prints: the -c script and
	// declaration words checked during the walk, and the brace-literal and
	// command segments checked after it.
	pr := syntax.NewPrinter()

	syntax.Walk(stmt, func(node syntax.Node) bool {
		if !safe {
			return false
		}
		// An arithmetic context or subscript that names a variable
		// evaluates that variable's text as an expression, and a
		// substitution hidden in it runs (#3064). Never approve one.
		if arithNodeUnsafe(node) {
			safe = false
			return false
		}
		switch n := node.(type) {
		case *syntax.Redirect:
			if isOutputRedirect(n.Op) && !isDevNullRedirect(n) {
				safe = false
			}
		case *syntax.ProcSubst:
			safe = false
		case *syntax.CmdSubst:
			// Collect for recursive validation instead of rejecting.
			cmdSubsts = append(cmdSubsts, n)
			return false // don't descend — we'll validate separately
		case *syntax.CallExpr:
			// A command-prefix assignment (X=v cmd) changes the
			// environment of the program it runs, and many programs read
			// a variable that names a program to run or a config file to
			// load (GOFLAGS=-toolexec=…, RIPGREP_CONFIG_PATH, HOME), while
			// the rule only ever matches the prefix-stripped command
			// (callExprCmdString). So EVERY prefix asks, whatever the name
			// or value (#2326, Dick's ruling 2026-10-13). This runs before
			// the interceptor unwrap so `X=1 bash -c …` asks too.
			if len(n.Assigns) > 0 && len(n.Args) > 0 {
				safe = false
				return false
			}
			// A bare assignment (LD_PRELOAD=x) is CallExpr.Assigns — not a
			// DeclClause — so it bypasses declHasDangerousVar. Scan it here
			// (P1-7). An assignment to an exported name before a later
			// command is exportedChangeBeforeCommand's business.
			for _, a := range n.Assigns {
				if a.Name != nil && isDangerousVarName(a.Name.Value) {
					safe = false
				}
			}
			// Shell interceptors (bash -c, sh -c, etc.): extract the
			// inner script, statically resolve it, and validate
			// recursively. The interceptor CallExpr itself is not added
			// to commands — its inner commands are validated instead.
			// Every interceptor form extractShellScript does not unwrap
			// (a startup-file option, a script from stdin or a file, an
			// unknown option) refuses (#2241).
			if interceptorWord(n) {
				scriptWord, ok := extractShellScript(n)
				if !ok {
					// `bash <file> …`: say why, so the agent (or Dick
					// reading the prompt) learns the form that does
					// match (#3346). Other refused forms get no hint.
					if len(n.Args) > 1 {
						if first, lit := literalWordText(n.Args[1]); lit && first != "" && first[0] != '-' && first[0] != '+' {
							vc.noteHint(callExprCmdString(pr, n), "a script file run by a shell (`bash <file>`) is never "+
								"auto-approved, because its contents cannot be checked. "+
								"Make the script executable and run it by its path")
						}
					}
					safe = false
					return false
				}
				if scriptWordUnsafe(scriptWord, vc) {
					safe = false
					return false
				}
				if printedWordHasLiveBrace(pr, scriptWord) {
					// bash brace-expands the -c script word itself, so
					// one of the expanded scripts is a command the agent
					// did not type (#2228). resolveStaticWord ignores
					// braces and would validate the unexpanded text —
					// refuse before it does.
					safe = false
					return false
				}
				script, resolved := resolveStaticWord(scriptWord, vc)
				switch {
				case !resolved:
					safe = false // non-static constructs in -c arg
				case script == "":
					hasContent = true // empty script — harmless
				default:
					innerStmts, parsed := parseShellScript(script)
					if !parsed || !validateParsedCommand(rules, innerStmts, depth+1, vc.clone()) {
						safe = false
					} else {
						hasContent = true
					}
				}
				return false // handled; don't descend into children
			}
			// The name-policy gate on the TYPED name: var-setting
			// commands (eval, source, read…) whose effects are
			// invisible to the symbol table, and wrappers carrying
			// arguments that hide the real command
			// (commandNameUnsafe). commandBaseName yields a name only
			// for a wholly-literal command word, quotes removed
			// (`"eval"` is eval, #2241); every other word
			// (`bash$X -c …`, `$C`) falls through to
			// matchBashSegment, whose #2228 resolution applies the
			// same gate to the name it resolves to. Runner wrappers
			// (command, exec, builtin, xargs) pass here and are
			// unwrapped by matchBashSegment (wrappedCommandUnsafe).
			if commandNameUnsafe(commandBaseName(n), len(n.Args) > 1, true) {
				safe = false
				return false
			}
			commands = append(commands, n)
			hasContent = true
		case *syntax.TestClause:
			hasContent = true // [[ ]] — safe, no side effects
		case *syntax.DeclClause:
			// bash brace-expands a declaration's argument words (but not
			// plain or command-prefix assignments), so a live brace there
			// can hand a later command a variable value nobody checked
			// (#2228).
			if declHasDangerousVar(n) || declHasLiveBraceArg(pr, n) {
				safe = false
			}
			hasContent = true
		case *syntax.ArithmCmd:
			hasContent = true // (( )) of literals only — arithNodeUnsafe judged it
		case *syntax.LetClause:
			hasContent = true // let of literals only — arithNodeUnsafe judged it
		case *syntax.FuncDecl:
			safe = false // function declarations not allowed
		case *syntax.CoprocClause:
			safe = false // coprocesses not allowed
		default:
			_ = n // other node types — recurse normally
		}
		return safe
	})

	if !safe || !hasContent {
		return false
	}

	// Recursively validate command substitutions.
	if depth >= maxCmdSubstDepth {
		return false // too deeply nested — fail safe
	}
	for _, cs := range cmdSubsts {
		if !validateParsedCommand(rules, cs.Stmts, depth+1, vc.clone()) {
			return false
		}
	}

	// Brace-expansion literals outside flag-checked commands' words.
	if stmtHasBraceLiteral(pr, stmt) {
		return false
	}

	// Validate each simple command against rules. The name-policy gate
	// (var-setting, wrapper-with-arguments) already ran during the walk,
	// before collection.
	for _, cmd := range commands {
		cmdStr := callExprCmdString(pr, cmd)
		if cmdStr == "" {
			continue // pure assignment, no command — safe
		}

		if !matchBashSegment(rules, cmdStr, cmd, vc) {
			return false
		}
	}
	return true
}

// isDevNullRedirect returns true if the redirect target is /dev/null.
// Redirecting to /dev/null discards output — it cannot exfiltrate data,
// so it is safe to allow even when other output redirects are rejected.
func isDevNullRedirect(r *syntax.Redirect) bool {
	if r.Word == nil {
		return false
	}
	// Word.Parts should be a single Lit with value "/dev/null".
	if len(r.Word.Parts) != 1 {
		return false
	}
	lit, ok := r.Word.Parts[0].(*syntax.Lit)
	return ok && lit.Value == "/dev/null"
}

// isOutputRedirect returns true if the redirect operator writes output to a
// file. Input redirects (<, <<, <<<) and FD duplication (>&N, <&N) are not
// considered output redirects.
func isOutputRedirect(op syntax.RedirOperator) bool {
	switch op {
	case syntax.RdrOut, // >
		syntax.AppOut,  // >>
		syntax.RdrClob, // >|
		syntax.RdrAll,  // &>
		syntax.AppAll:  // &>>
		return true
	}
	return false
}

// litContainsBraceExpansion checks whether an unquoted literal contains bash
// brace expansion syntax: {a,b,c} (alternatives) or {1..10} (sequences).
// The sh/syntax parser keeps these as Lit text; syntax.SplitBraces can
// convert them to BraceExp nodes, but Walk doesn't support BraceExp, so
// we detect the pattern in the literal value instead.
func litContainsBraceExpansion(s string) bool {
	start := strings.IndexByte(s, '{')
	if start < 0 {
		return false
	}
	end := strings.IndexByte(s[start:], '}')
	if end < 0 {
		return false
	}
	inner := s[start : start+end+1]
	return strings.Contains(inner, ",") || strings.Contains(inner, "..")
}

// stmtHasBraceLiteral reports whether the statement contains a
// brace-expansion literal the historical one-Lit-at-a-time scan above
// refuses. Flag-checked commands are exempt (#2216): their words are
// printed, scanned and judged by the scanner's brace rule
// (containsUnsafeFlagWords → braceArgUnsafe), which tracks quoting across
// the whole word, so what the literal scan refused only by accident now
// follows bash — `rg foo {--pre=./x.sh,}` still refuses (the braces are
// live) while `rg "{a,b}" f` approves (double quotes suppress the
// expansion, yet the parser keeps the content as a Lit inside the
// DblQuoted node, indistinguishable from the live form one Lit at a time).
// The exemption covers the CallExpr's argument and assignment words — an
// argument word's braces are the scanner's to judge, and bash never
// brace-expands an assignment word. Everything else keeps the literal-level
// refusal: commands without unsafe-flag machinery (`cat {a,b}`), redirect
// words (they hang off the Stmt, not the CallExpr, and a brace group there
// is at worst an "ambiguous redirect" error), and non-command words such as
// a for-loop word list (`rg foo; for x in {a,b}; do true; done`).
// Shell-interceptor and command-substitution bodies are skipped: they are
// validated recursively, this pass included.
func stmtHasBraceLiteral(pr *syntax.Printer, stmt *syntax.Stmt) bool {
	found := false
	syntax.Walk(stmt, func(node syntax.Node) bool {
		if found {
			return false
		}
		switch n := node.(type) {
		case *syntax.CallExpr:
			if interceptorWord(n) {
				return false // the -c script is validated recursively (other forms were refused)
			}
			return !callExprFlagChecked(pr, n) // the scanner owns a flag-checked command's words
		case *syntax.CmdSubst:
			return false // inner statements are validated recursively, this pass included
		case *syntax.Lit:
			if litContainsBraceExpansion(n.Value) {
				found = true
			}
		}
		return true
	})
	return found
}

// callExprFlagChecked reports whether the command's shell-visible PRINTED
// name has unsafe-argument machinery. It composes the same
// printer→scanner→gate chain as containsUnsafeFlagWords, so the literal
// scan's exemption and the scanner's #2216 rules always agree on which
// commands they cover. The gate cannot see a command name assembled from a
// variable — matchBashSegment's #2228 command-word resolution covers those,
// judging the arguments under the resolved name.
func callExprFlagChecked(pr *syntax.Printer, ce *syntax.CallExpr) bool {
	cmdStr := callExprCmdString(pr, ce)
	if cmdStr == "" {
		return false
	}
	return flagCheckedCommand(visibleCmdBase(scanShellWords(cmdStr)))
}

// dangerousVars lists environment variables whose modification can lead to
// arbitrary code execution or security bypass. A declaration
// (export/declare/readonly/typeset) or a bare assignment to one of these is
// rejected by the auto-approve walker even with no later command. A
// command-prefix assignment no longer needs this list: since #2326 every
// prefix asks, and so does any exported change before a later command
// (exportedChangeBeforeCommand) — this list is what still refuses the
// change on its own.
var dangerousVars = map[string]bool{
	"PATH":            true, // redirects command lookups
	"LD_PRELOAD":      true, // injects shared library into every process
	"LD_LIBRARY_PATH": true, // redirects shared library resolution
	"PROMPT_COMMAND":  true, // executed by bash before every prompt
	"BASH_ENV":        true, // executed on non-interactive bash startup
	"ENV":             true, // executed on sh/dash startup
	"HISTFILE":        true, // controls command history location
}

// isDangerousVarName reports whether assigning to the named variable can lead to
// arbitrary code execution or a security bypass. Shared by the export/declare
// path (declHasDangerousVar) and the bare-assignment path (CallExpr.Assigns
// with no command). Exported-function names (BASH_FUNC_*, ShellShock style)
// are matched by prefix.
func isDangerousVarName(name string) bool {
	return dangerousVars[name] || strings.HasPrefix(name, "BASH_FUNC_")
}

// declHasDangerousVar checks whether a DeclClause (export, declare, etc.)
// assigns to any security-sensitive variable. Also rejects nameref
// declarations since they can alias dangerous variables indirectly.
func declHasDangerousVar(d *syntax.DeclClause) bool {
	// nameref can alias any variable — always require approval.
	if d.Variant != nil && d.Variant.Value == "nameref" {
		return true
	}
	// declare -n / typeset -n also creates namerefs.
	for _, arg := range d.Args {
		if arg.Naked && arg.Name == nil && arg.Value != nil {
			// Naked args are flags (e.g. -n, -gn). Check for nameref flag.
			var buf strings.Builder
			// Print errors only on broken Writers; strings.Builder never fails.
			_ = syntax.NewPrinter().Print(&buf, arg.Value)
			flag := buf.String()
			if strings.HasPrefix(flag, "-") && strings.ContainsRune(flag, 'n') {
				return true
			}
		}
	}
	for _, arg := range d.Args {
		if arg.Name != nil && isDangerousVarName(arg.Name.Value) {
			return true
		}
	}
	return false
}

// printedWordHasLiveBrace reports whether the word's printed text carries a
// brace group the shell would expand — the scanner's hasLiveBrace, via the
// same scanShellWords every other brace rule uses, so quoting is judged the
// same way in every shape (#2228). It is the printed-word detector for the
// two positions where expansion changes WHAT runs rather than an argument:
// a shell interceptor's -c script word and a declaration word.
func printedWordHasLiveBrace(pr *syntax.Printer, w *syntax.Word) bool {
	var buf strings.Builder
	// Print errors only on broken Writers; strings.Builder never fails.
	_ = pr.Print(&buf, w)
	for _, word := range scanShellWords(buf.String()) {
		if word.hasLiveBrace {
			return true
		}
	}
	return false
}

// declHasLiveBraceArg reports whether any argument word of a declaration
// clause carries a live brace group. bash brace-expands the arguments of
// export, declare, local, readonly and typeset — every DeclClause — so
// `export P={"",--pre=./x.sh}` sets P to `--pre=./x.sh`, handing a later
// command a flag value no check saw (#2228). Plain and command-prefix
// assignments are not declaration words and are not checked here: bash does
// not brace-expand them. Array-literal values (arg.Value == nil) keep the
// one-Lit AST scan's coverage.
func declHasLiveBraceArg(pr *syntax.Printer, d *syntax.DeclClause) bool {
	for _, arg := range d.Args {
		if arg.Value == nil {
			continue
		}
		if printedWordHasLiveBrace(pr, arg.Value) {
			return true
		}
	}
	return false
}

// callExprCmdString returns the command string from a CallExpr, excluding
// any variable assignments. Returns "" for pure assignments with no command.
func callExprCmdString(pr *syntax.Printer, ce *syntax.CallExpr) string {
	if len(ce.Args) == 0 {
		return ""
	}
	var buf strings.Builder
	for i, arg := range ce.Args {
		if i > 0 {
			buf.WriteByte(' ')
		}
		// Print errors only on broken Writers; strings.Builder never fails.
		_ = pr.Print(&buf, arg)
	}
	return buf.String()
}

// commandBaseName extracts the base name of the command from a CallExpr, but
// only when the whole command word is literal text (wordIsLiteralText). The
// name is the word's shell-visible text (literalWordText), so "env",
// "/usr/bin/env", `"env"`, `'env'` and `e"nv"` all return "env" — a quoted
// name is the same command as the unquoted one (#2241). Any other command
// word yields "": the word does not name, on its own, the command bash will
// run (`bash$X` is not bash — its value word-splits into words that can even
// become a -c script), so the walker's name-based paths (interceptor
// unwrapping, the commandNameUnsafe gate) must let it fall through to
// matchBashSegment, whose #2228 commandWordUnsafe resolves it and judges the
// resolved name.
func commandBaseName(ce *syntax.CallExpr) string {
	if len(ce.Args) == 0 {
		return ""
	}
	text, ok := literalWordText(ce.Args[0])
	if !ok {
		return ""
	}
	return filepath.Base(text)
}

// Shell interceptor unwrapping (extractShellScript) lives in wrappers.go.

// resolveStaticWord attempts to statically resolve a shell Word to its
// string value — the shell-visible text of the word with variables
// substituted, which is both the script text an interceptor's child shell
// would parse and the value an assignment stores. Literal parts (unquoted,
// single-quoted, double-quoted literals) are always resolvable; unquoted
// literals have their backslash escapes stripped (litUnescaped). Variable
// references ($VAR) are resolved via the varCtx when vc is non-nil — from
// prior inline assignments in the current shell scope. When vc is nil, only
// literals resolve.
//
// Anything that cannot be statically resolved — command substitutions $(),
// arithmetic $(()), process substitution <(), special parameters ($?, $@),
// complex expansions (${VAR:-default}) — returns ("", false). The caller must
// reject (fail closed) in that case.
func resolveStaticWord(w *syntax.Word, vc *varCtx) (string, bool) {
	var sb strings.Builder
	for _, part := range w.Parts {
		s, ok := resolveWordPart(part, vc, false)
		if !ok {
			return "", false
		}
		sb.WriteString(s)
	}
	return sb.String(), true
}

// resolveWordPart resolves a single word part to its shell-visible text.
// inDblQuotes reports whether the part sits inside double quotes, where a
// backslash is literal text except before $ ` " \ and newline — those few are
// kept too, matching the scanner (addQuoted of the raw content): the
// character an inner escape yields can never begin a flag, so the exactness
// gap is conservative.
func resolveWordPart(part syntax.WordPart, vc *varCtx, inDblQuotes bool) (string, bool) {
	switch p := part.(type) {
	case *syntax.Lit:
		if inDblQuotes {
			return p.Value, true
		}
		return litUnescaped(p.Value), true
	case *syntax.SglQuoted:
		if p.Dollar {
			// ANSI-C quoting ($'…'): the value is the escape-decoded text.
			// Undecodable content fails closed like every other non-static
			// construct (#2216).
			return decodeAnsiC(p.Value)
		}
		return p.Value, true
	case *syntax.DblQuoted:
		if len(p.Parts) == 0 {
			return "", true // empty double-quoted string
		}
		var sb strings.Builder
		for _, inner := range p.Parts {
			s, ok := resolveWordPart(inner, vc, true)
			if !ok {
				return "", false
			}
			sb.WriteString(s)
		}
		return sb.String(), true
	case *syntax.ParamExp:
		if vc == nil {
			return "", false // no resolution context during pre-scan
		}
		return vc.resolveParamExp(p)
	default:
		// CmdSubst, ProcSubst, ArithmExp, ExtGlob, etc.
		return "", false
	}
}

// litUnescaped returns the shell-visible text of an unquoted literal. The
// parser keeps backslash escapes in Lit.Value (it strips them separately,
// for heredocs), but the shell removes them while building the word: `\x`
// contributes the literal x, and a trailing lone backslash contributes
// itself, as bash does at end of input. This is the value-side twin of
// wordFacts.addLit, which applies the same rule with liveness facts.
func litUnescaped(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var sb strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
		}
		sb.WriteByte(s[i])
	}
	return sb.String()
}

// ---------- Variable resolution context ----------

// vetoNote records the FIRST substitutability veto of an evaluation, so the
// caller can explain a denial instead of returning a bare false. It is held
// behind a pointer and shared by clone() ON PURPOSE: clones are made for
// subshells and compound statements, and a veto raised inside one of those is
// exactly as much a reason for the denial as one raised at the top level.
// Copying it by value would silently drop those.
type vetoNote struct {
	segment string
	path    string
	reason  string
}

// varCtx holds statically known shell variables at one precise point in a
// script. Variables not assigned in the command fall through to the process
// environment (os.LookupEnv), which the gateway and delegated shell share.
type varCtx struct {
	symbolTable map[string]string // known literal assignments: name → value
	unknown     map[string]bool   // assignments whose value/scope is not modelled
	environment map[string]string // exact environment inherited by the shell
	veto        *vetoNote         // shared across clones; see vetoNote
}

func newVarCtx(environment map[string]string) *varCtx {
	return &varCtx{symbolTable: make(map[string]string), unknown: make(map[string]bool), environment: environment, veto: &vetoNote{}}
}

// noteVeto records the first veto only. A command with several offending
// segments denies on the first one the walker reaches, and reporting that one
// is both stable and the one to fix first.
func (vc *varCtx) noteVeto(segment, path, reason string) {
	if vc.veto != nil && vc.veto.reason == "" {
		vc.veto.segment, vc.veto.path, vc.veto.reason = segment, path, reason
	}
}

// noteHint records a denial explanation that is not a substitutability veto
// (no file is at fault): it shares the first-wins slot with noteVeto, and
// renders without a path.
func (vc *varCtx) noteHint(segment, reason string) {
	vc.noteVeto(segment, "", reason)
}

// DenialReason renders the recorded veto for a human, or "" if none was raised.
func (vc *varCtx) denialReason() string {
	if vc.veto == nil || vc.veto.reason == "" {
		return ""
	}
	if vc.veto.path == "" {
		return fmt.Sprintf("not auto-approved: %s. Approving here runs it anyway.", vc.veto.reason)
	}
	return fmt.Sprintf("not auto-approved despite matching a rule: %s — %s. Approving here runs it anyway.",
		vc.veto.path, vc.veto.reason)
}

func (vc *varCtx) clone() *varCtx {
	copy := newVarCtx(vc.environment)
	copy.veto = vc.veto // SHARED, not copied — see vetoNote
	for name, value := range vc.symbolTable {
		copy.symbolTable[name] = value
	}
	for name := range vc.unknown {
		copy.unknown[name] = true
	}
	return copy
}

// markComplexAssignments marks variables that may be mutated inside a
// compound statement. The walker does not represent a for iterator as a
// CallExpr assignment, so it is explicitly included here.
func markComplexAssignments(stmt *syntax.Stmt, vc *varCtx) {
	switch stmt.Cmd.(type) {
	case *syntax.CallExpr, *syntax.DeclClause:
		return // direct statements are handled by updateVarCtx after validation
	}
	syntax.Walk(stmt, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.CallExpr:
			for _, a := range n.Assigns {
				if a.Name != nil {
					vc.unknown[a.Name.Value] = true
				}
			}
		case *syntax.DeclClause:
			for _, arg := range n.Args {
				if arg.Name != nil {
					vc.unknown[arg.Name.Value] = true
				}
			}
		case *syntax.ForClause:
			if loop, ok := n.Loop.(*syntax.WordIter); ok && loop.Name != nil {
				vc.unknown[loop.Name.Value] = true
			}
		}
		return true
	})
}

// updateVarCtx advances the symbol table after a direct top-level assignment.
// Command-prefix assignments (X=value command) do not persist in the parent
// shell and are intentionally not recorded.
func updateVarCtx(stmt *syntax.Stmt, vc *varCtx) {
	switch cmd := stmt.Cmd.(type) {
	case *syntax.CallExpr:
		if len(cmd.Args) != 0 {
			return
		}
		for _, a := range cmd.Assigns {
			updateAssign(a, vc)
		}
	case *syntax.DeclClause:
		for _, arg := range cmd.Args {
			if arg.Name == nil {
				continue
			}
			name := arg.Name.Value
			if arg.Value == nil {
				vc.unknown[name] = true
				delete(vc.symbolTable, name)
				continue
			}
			if value, ok := resolveStaticWord(arg.Value, vc); ok {
				vc.symbolTable[name] = value
				delete(vc.unknown, name)
			} else {
				vc.unknown[name] = true
				delete(vc.symbolTable, name)
			}
		}
	}
}

func updateAssign(assign *syntax.Assign, vc *varCtx) {
	if assign.Name == nil {
		return
	}
	name := assign.Name.Value
	if assign.Value == nil || assign.Index != nil {
		vc.unknown[name] = true
		delete(vc.symbolTable, name)
		return
	}
	if value, ok := resolveStaticWord(assign.Value, vc); ok {
		vc.symbolTable[name] = value
		delete(vc.unknown, name)
	} else {
		vc.unknown[name] = true
		delete(vc.symbolTable, name)
	}
}

// resolveParamExp resolves a simple variable reference ($VAR) using the
// pre-scanned context. Returns ("", false) for anything that cannot be
// statically determined.
func (vc *varCtx) resolveParamExp(p *syntax.ParamExp) (string, bool) {
	if p.Param == nil {
		return "", false
	}
	name := p.Param.Value
	// Reject special and positional parameters — their values are
	// runtime-determined, not in the environment.
	if isSpecialParam(name) {
		return "", false
	}
	// Only simple variable reference ($name or ${name}) — no index, slice,
	// replacement, expansion, indirect, length, or other complex forms.
	if p.Excl || p.Length || p.Width || p.IsSet ||
		p.NestedParam != nil || p.Index != nil ||
		len(p.Modifiers) > 0 || p.Slice != nil ||
		p.Repl != nil || p.Names != 0 || p.Exp != nil {
		return "", false
	}
	if vc.unknown[name] {
		return "", false
	}
	// A literal assignment that has already executed in this shell scope.
	if val, ok := vc.symbolTable[name]; ok {
		return val, true
	}
	// Not assigned anywhere in the command — fall through to the exact
	// environment snapshot supplied by the backend.
	val, ok := vc.environment[name]
	return val, ok
}

// isSpecialParam reports whether name is a shell special parameter whose
// value is determined at runtime, not from the environment.
func isSpecialParam(name string) bool {
	switch name {
	case "?", "$", "!", "#", "@", "*", "-":
		return true
	}
	// Positional parameters $0–$9.
	if len(name) == 1 && name[0] >= '0' && name[0] <= '9' {
		return true
	}
	return false
}

// ---------- Expansion resolution (#2216) ----------

// wordHasParamExp reports whether a word references a variable: a top-level
// ParamExp, or one inside double quotes. Words without one were already
// checked as literal text; resolution only engages for these.
func wordHasParamExp(w *syntax.Word) bool {
	for _, part := range w.Parts {
		switch p := part.(type) {
		case *syntax.ParamExp:
			return true
		case *syntax.DblQuoted:
			for _, inner := range p.Parts {
				if _, ok := inner.(*syntax.ParamExp); ok {
					return true
				}
			}
		}
	}
	return false
}

// resolveArgWord resolves one word of a command — an argument of a
// flag-checked command, and since #2228 a command word — into the effective
// word(s) the shell would pass: variable references are resolved through the
// existing resolver (varCtx.resolveParamExp via resolveWordPart — the same
// symbol table and environment snapshot, and the same fail-closed rules for
// substitutions, special parameters and complex expansions, that the
// shell-interceptor path uses), and the results are fed to the shared
// quoting model (wordFacts) with their true liveness:
//
//   - unquoted values are LIVE: their glob and brace characters are active
//     (`X='*'; rg foo $X` globs) and their whitespace word-splits
//     (`X='-i x'; sed $X …` becomes two arguments);
//   - quoted values ("$X", '$X', $'…', $"…") are inert text, checked as
//     quoted;
//   - unquoted literal text in the same word keeps the shell's escape rule
//     (wordFacts.addLit): the parser leaves backslash escapes in Lit.Value,
//     but `\x` contributes the inert literal x — so `$X\--pre=./x.sh` with X
//     empty is checked as `--pre=./x.sh`, the argument bash passes.
//
// It returns false when any part cannot be resolved exactly — an
// unresolvable variable, a substitution (blocked earlier by substArgUnsafe,
// kept here as a fail-closed backstop), an undecodable ANSI-C string — so
// the caller prompts instead of checking approximate text.
func resolveArgWord(w *syntax.Word, vc *varCtx) ([]shellWord, bool) {
	var f wordFacts
	anyQuoted := false
	for _, part := range w.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			f.addLit(p.Value)
		case *syntax.ParamExp:
			val, ok := vc.resolveParamExp(p)
			if !ok {
				return nil, false
			}
			f.addLive(val)
		case *syntax.SglQuoted:
			anyQuoted = true
			if p.Dollar {
				decoded, ok := decodeAnsiC(p.Value)
				if !ok {
					return nil, false
				}
				f.addQuoted(decoded)
			} else {
				f.addQuoted(p.Value)
			}
		case *syntax.DblQuoted:
			anyQuoted = true
			s, ok := resolveWordPart(p, vc, false)
			if !ok {
				return nil, false
			}
			f.addQuoted(s)
		default:
			return nil, false // CmdSubst, ArithmExp, … — never approve blindly
		}
	}
	words := f.take()
	if len(words) == 0 && anyQuoted {
		// A quoted word keeps its argument slot even when it resolves empty.
		words = append(words, shellWord{})
	}
	return words, true
}

// expandedArgsUnsafe resolves variable references in the arguments of a
// command whose PRINTED name has unsafe-argument machinery and re-checks the
// effective argument vector exactly as if it had been typed (#2216) — through
// resolvedArgsUnsafe, the shared resolve-and-check core, so the flag tables,
// the #2213 glob rule and the brace rule all apply to resolved values. The
// command word itself is not an argument and is not resolved here: a
// non-literal command word is resolved (or refused) by commandWordUnsafe
// (#2228), which judges the arguments under the resolved name. Commands
// without unsafe-flag machinery keep their previous behaviour (variables pass
// through unresolved), and a variable that cannot be resolved fails closed:
// the printed segment keeps `$X` unexpanded, so approving it would mean
// approving an unknown value.
func expandedArgsUnsafe(ce *syntax.CallExpr, segment string, vc *varCtx) bool {
	anyParam := false
	for _, w := range ce.Args[1:] {
		if wordHasParamExp(w) {
			anyParam = true
			break
		}
	}
	if !anyParam {
		return false // literal words — already checked by containsUnsafeFlags
	}
	words := scanShellWords(segment)
	if len(words) == 0 || !flagCheckedCommand(visibleCmdBase(words)) {
		return false
	}
	// The scanner's words must correspond one-to-one with the AST's argument
	// words for resolution to be meaningful; they do for anything the printer
	// produces. Any divergence fails closed.
	if len(ce.Args) != len(words) {
		return true
	}
	return resolvedArgsUnsafe(words[0], ce, vc)
}

// ---------- Command-word resolution (#2228) ----------

// wordIsLiteralText reports whether a word is made only of literal material:
// unquoted literal text (backslash escapes live inside the Lit), '…' and
// $'…', and "…"/$"…" holding only literal text. Anything else — a parameter
// or command substitution, arithmetic, an array — is not, and bash's command
// name comes from text this package must resolve instead of print.
func wordIsLiteralText(w *syntax.Word) bool {
	for _, part := range w.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
		case *syntax.SglQuoted:
		case *syntax.DblQuoted:
			for _, inner := range p.Parts {
				if _, ok := inner.(*syntax.Lit); !ok {
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}

// commandWordUnsafe refuses a command word that does not name, on its own,
// the command bash will run (#2228). The word is resolved with the existing
// resolver (resolveArgWord — the same symbol table, environment snapshot and
// fail-closed rules as every other resolution), then:
//
//   - a word that fails to resolve, or resolves to nothing, refuses: an
//     unset, array, complex or substituted name is an unknown command;
//   - a resolved word with a live glob or live brace refuses: bash picks the
//     command by expansion, and a literal word carrying either is in the
//     same position (`{"sed",-i}` runs `sed -i`);
//   - a NON-literal word must resolve to exactly one non-empty word — an
//     empty unquoted reference vanishes (`E=; $E sed …` runs sed) and an
//     unquoted value with whitespace word-splits (`C='sed -i'; $C …` runs
//     two commands);
//   - and that resolved name is then judged exactly as if it had been typed
//     (resolvedNameUnsafe).
//
// A literal word with no live glob or brace returns false, and the segment
// keeps today's behaviour byte for byte — the printed-text checks in
// matchBashSegment judge it.
func commandWordUnsafe(ce *syntax.CallExpr, segment string, vc *varCtx) bool {
	if len(ce.Args) == 0 {
		return false // pure assignment — the caller skips it anyway
	}
	words, ok := resolveArgWord(ce.Args[0], vc)
	if !ok || len(words) == 0 {
		return true
	}
	if wordIsLiteralText(ce.Args[0]) {
		return words[0].hasLiveGlobExact || words[0].hasLiveBrace
	}
	name := words[0]
	if len(words) != 1 || name.visible == "" || name.hasLiveGlobExact || name.hasLiveBrace {
		return true
	}
	return resolvedNameUnsafe(name, ce, segment, vc)
}

// commandNameUnsafe is the one name-policy gate, shared by the two places a
// command's name is known: the walker, reading the typed name of a
// wholly-literal command word (commandBaseName), and #2228 command-word
// resolution, reading the name a variable word resolved to
// (resolvedNameUnsafe). A var-setting command never auto-approves — its
// effects are invisible to the symbol table — and a wrapper refuses when it
// carries arguments, because they hide the real command. Shell interceptors
// and runner wrappers (command, exec, builtin, xargs) are the caller's
// business when unwrapsHandled is set: for a TYPED name the walker unwraps
// the interceptor forms it understands and refuses the rest
// (extractShellScript), and matchBashSegment unwraps the runner wrapper
// (wrappedCommandUnsafe). A RESOLVED name (#2228) or a command already inside
// a runner wrapper (#2241) passes unwrapsHandled=false: an interceptor
// refuses outright and a runner wrapper refuses when it carries arguments —
// fail-closed rather than re-unwrapping a command that arrived through a
// variable or a second wrapper.
func commandNameUnsafe(base string, hasArgs bool, unwrapsHandled bool) bool {
	if varSettingCommands[base] {
		return true
	}
	if !unwrapsHandled && (shellInterceptors[base] || runnerWrappers[base] && hasArgs) {
		return true
	}
	return wrapperCommands[base] && hasArgs
}

// resolvedNameUnsafe judges a command segment under a RESOLVED command name,
// exactly as if that name had been typed: the shared name-policy gate
// refuses var-setting commands, shell interceptors (fail-closed rather than
// re-unwrapping a -c script that arrived through a variable) and wrappers —
// runner wrappers included (`C=command; $C sed -i …`, #2241) — carrying
// arguments, the flag/argument battery runs on the resolved name
// plus the arguments, and the substitutability veto judges the resolved name
// and records its reason on the printed segment — what the user is asked
// about.
func resolvedNameUnsafe(name shellWord, ce *syntax.CallExpr, segment string, vc *varCtx) bool {
	if commandNameUnsafe(filepath.Base(name.visible), len(ce.Args) > 1, false) {
		return true
	}
	if resolvedArgsUnsafe(name, ce, vc) {
		return true
	}
	if sub, path, reason := execguard.Substitutable(name.visible, guardEnv()); sub {
		vc.noteVeto(segment, path, reason)
		return true
	}
	return false
}

// resolvedArgsUnsafe is the single resolve-and-check core for arguments:
// gated on the command name having unsafe-argument machinery (the printed
// name for a typed command, the resolved name for a #2228 command word — a
// resolved name without machinery keeps pre-#2216 argument behaviour, exactly
// like the typed form), it resolves each argument word with resolveArgWord —
// any failure refuses — and runs containsUnsafeFlagWords on the effective
// vector, so every argument rule applies to resolved values.
func resolvedArgsUnsafe(cmdWord shellWord, ce *syntax.CallExpr, vc *varCtx) bool {
	if !flagCheckedCommand(filepath.Base(cmdWord.visible)) {
		return false
	}
	effective := []shellWord{cmdWord} // the command word is not an argument
	for _, w := range ce.Args[1:] {
		resolved, ok := resolveArgWord(w, vc)
		if !ok {
			return true
		}
		effective = append(effective, resolved...)
	}
	return containsUnsafeFlagWords(effective)
}

// ---------- Command segment validation ----------

// guardEnv supplies the filesystem/PATH view for the substitutability check
// below. It is package-level rather than a parameter because it would otherwise
// have to thread through three backends' call sites, and tests swap it.
//
// IT IS A FUNCTION, AND THAT IS THE WHOLE POINT (#1900). It used to be
// `var guardEnv = execguard.Live()` — a value — whose comment claimed PATH did
// not need re-reading because CanWrite/IsExecutable hit the filesystem on every
// check. That premise was wrong twice over. Go evaluates package-level
// initialisers before main(), and cmd/foci-gw/main.go calls shellenv.Apply()
// from inside main(), so the value captured the PATH the daemon was EXECd with
// and never the one shellenv installed from the operator's dotfiles — which is
// the PATH every tool shell actually uses. Re-reading PATH is exactly what
// matters: which directories are searched decides WHICH FILE gets judged, and a
// root-owned /usr/bin/git passing tells you nothing when an agent-writable
// ~/scripts/git is what runs. Calling Live() per check means there is one PATH,
// whatever shellenv last installed, with no list to keep in sync.
var guardEnv = execguard.Live

// commandIsSubstitutable reports whether the foci process could swap out the
// executable this segment will run. Vetoing here — at match time — is what
// makes the check a control rather than a report: a startup verdict is stale
// the moment a file changes, and foci runs continuously long after startup.
//
// The veto is deliberately independent of WHICH rule matched, including the
// built-in read-only group. The question "can this binary be swapped" does not
// depend on the provenance of the rule that allowed it.
// The path and reason are returned so the caller can SAY why it declined. A
// veto is otherwise invisible: the command simply falls through to an ordinary
// approval prompt, and the user is asked about a command that is on the
// allowlist with nothing anywhere explaining the discrepancy (#1906).
func commandIsSubstitutable(segment string) (bool, string, string) {
	tokens := tokenizeCommand(segment)
	if len(tokens) == 0 {
		return false, "", ""
	}
	return execguard.Substitutable(tokens[0], guardEnv())
}

// matchBashSegment checks whether a single command string matches at least one
// Bash rule. The match is rejected regardless of which rule matched when the
// segment contains flags or arguments known to make an otherwise safe command
// unsafe — compared on shell-visible text, so quoting cannot hide them —
// when any argument is an unquoted glob whose expansion could begin with '-'
// (#2213), when an argument of a flag-checked command carries a live brace
// group or substitution or a variable that resolves to unsafe or unresolvable
// text (#2216), or when the segment's executable could be substituted by this
// process. A command word that is not plain literal text is resolved with the
// same resolver and the segment judged on the resolved name — or refused
// outright (#2228); rule patterns still match the printed segment, so
// resolution can only take an approval away, never add one. A runner wrapper
// (command, exec, builtin, xargs) is unwrapped and its inner command checked
// the same way (wrappedCommandUnsafe, #2241); a wholly-literal command word
// is vetoed on its visible text, quotes removed (commandWordSubstitutable).
// ce is the CallExpr the segment was printed from, for the variable
// resolution.
func matchBashSegment(rules []Rule, segment string, ce *syntax.CallExpr, vc *varCtx) bool {
	if commandWordUnsafe(ce, segment, vc) {
		return false
	}
	if containsUnsafeFlags(segment) {
		noteSQLiteSafeHint(segment, vc)
		return false
	}
	if testCommandUnsafe(ce, vc) {
		return false
	}
	if expandedArgsUnsafe(ce, segment, vc) {
		return false
	}
	if wrappedCommandUnsafe(ce, segment, vc) {
		return false
	}
	if sub, path, reason := commandWordSubstitutable(ce, segment); sub {
		vc.noteVeto(segment, path, reason)
		return false
	}
	for _, r := range rules {
		if r.ToolName != "Bash" {
			continue
		}
		if r.readonlyGit {
			if readonlyGitSegmentSafe(segment, ce) {
				return true
			}
			continue
		}
		if r.Pattern == "" {
			return true // tool-name-only Bash rule: matches any command
		}
		if matchPattern(r.Pattern, segment) {
			return true
		}
	}
	return false
}

// matchesToolStr checks whether this rule matches the given non-Bash tool
// invocation, against a match string already extracted (and canonicalized, for
// path-typed tools) by matchToolAutoApprove.
func (r Rule) matchesToolStr(toolName, matchStr string) bool {
	if r.ToolName != toolName {
		return false
	}
	if r.Pattern == "" {
		return true // tool-name-only rule: match any invocation
	}
	if matchStr == "" {
		return false
	}
	return matchPattern(r.Pattern, matchStr)
}

// ---------- Unsafe flag and argument detection ----------

// unsafeCmdFlags describes flags and argument patterns that make an otherwise
// safe command unsafe for auto-approval.
type unsafeCmdFlags struct {
	shortFlags string   // unsafe single-letter flags, e.g. "i" for -i
	wordFlags  []string // unsafe single-dash word flags, e.g. "-exec", "-delete"
	longFlags  []string // unsafe long flags, e.g. "--in-place" — matched as longFlagMatches accepts them
	// abbrevLongFlags: the command's option parser accepts abbreviated long
	// options — GNU getopt_long matches any unambiguous prefix of a long
	// option name — so a prefix of a longFlags entry IS that flag (--in for
	// --in-place, --out for --output). Set for sed and sort only: ripgrep,
	// yq (mikefarah v4) and git's TOP-LEVEL options were verified to REJECT
	// abbreviations, so their entries match exact spellings only (git's
	// SUBCOMMAND options — parse-options, e.g. git grep's pager flag — do
	// accept them; gitGrepPagerUnsafe models that separately). A prefix the
	// program itself would reject as ambiguous still refuses: fail closed.
	abbrevLongFlags bool
	argCheck        func(string) bool // optional: check non-flag arguments for dangerous content
	// argLongFlags: long flags whose VALUE is an argument argCheck must
	// judge even when it rides on the flag token itself — sed's --expression,
	// whose script is the text after '=' (--expression=script) or the next
	// word when there is none. Matched by the same rule as longFlags.
	argLongFlags []string
	// argShortFlag: a short option letter whose ATTACHED value — the rest of
	// the token after the letter, as getopt hands it to the option (-e…,
	// -ne…) — is an argument argCheck must judge; a letter that ends the
	// token takes the next word as its value instead. The letters before it
	// are still shortFlags-scanned; the text after it is the option's
	// argument, not more flags.
	argShortFlag byte // 0 = none
}

// unsafeFlags maps command base names to their unsafe flag/argument specs.
// Only commands listed here are checked — all other commands pass through.
// The set of keys (plus sqlite3, which has its own whole-vector check in
// containsUnsafeFlagWords) also defines which commands the #2213 glob rule
// and the #2216 brace, substitution and variable rules apply to; see
// flagCheckedCommand.
var unsafeFlags = map[string]unsafeCmdFlags{
	"sed": {
		shortFlags: "if",
		longFlags:  []string{"--in-place", "--file"},
		// GNU getopt_long parses sed's options.
		abbrevLongFlags: true,
		argLongFlags:    []string{"--expression"},
		argShortFlag:    'e',
		argCheck:        sedArgUnsafe,
	},
	"find": {
		wordFlags: []string{"-exec", "-execdir", "-ok", "-okdir", "-delete", "-fprint", "-fprint0", "-fls", "-fprintf"},
	},
	"sort": {
		shortFlags: "o",
		longFlags:  []string{"--output", "--compress-program"},
		// GNU getopt_long parses sort's options, like sed's.
		abbrevLongFlags: true,
	},
	"rg": {
		// --hostname-bin runs the named program to learn the host name
		// (verified with ripgrep 14.1.0, even without --hyperlink-format).
		longFlags: []string{"--pre", "--hostname-bin"},
	},
	// go: the flags that run a program or write state (-toolexec, -vettool,
	// env -w, …) are judged by goRunsProgram (#2736), which knows go's flag
	// spellings and subcommands. The entry stays so go remains flag-checked
	// (the #2213 glob and #2216 brace/substitution/variable rules).
	"go": {},
	// uniq has a positional output file, checked as a whole argument vector.
	"uniq": {},
	// yq -s / --split-exp / --split-exp-file write one file per result
	// (yq v4.52.4 help).
	"yq": {
		shortFlags: "is",
		longFlags:  []string{"--inplace", "--split-exp", "--split-exp-file"},
	},
	// ss -D / --diag writes raw diagnostics to a file; -K / --kill closes
	// sockets. GNU getopt_long accepts abbreviated long options (--di).
	"ss": {
		shortFlags:      "DK",
		longFlags:       []string{"--diag", "--kill"},
		abbrevLongFlags: true,
	},
	// file -C / --compile writes a compiled magic file (magic.mgc). GNU
	// getopt_long, so --comp is --compile. Being flag-checked also makes
	// `file *` ask: a planted file named -C would arrive as the flag.
	"file": {
		shortFlags:      "C",
		longFlags:       []string{"--compile"},
		abbrevLongFlags: true,
	},
	// git -c sets an arbitrary config value for one command (core.sshCommand,
	// core.pager, alias.*) — a direct arbitrary-exec vector; --config-env is the
	// env-backed form; the `config` subcommand writes those same values. -C
	// (run-in-dir) is deliberately NOT flagged: it is not itself an exec vector
	// and is a very common safe pattern. (P2-8.) A subcommand that runs a
	// program named in its arguments (rebase --exec, bisect run, submodule
	// foreach, fetch --upload-pack, …) is refused by gitRunsNamedProgram
	// (#2326), and git grep's pager flag by gitGrepPagerUnsafe.
	"git": {
		shortFlags: "c",
		longFlags:  []string{"--config-env"},
		argCheck:   gitArgUnsafe,
	},
	// printf -v writes formatted output to a shell variable, enabling
	// opaque variable assignment that bypasses symbol-table tracking.
	"printf": {
		shortFlags: "v",
	},
}

// gitArgUnsafe flags the git `config` subcommand, which can persist arbitrary
// exec hooks (core.sshCommand / core.pager) and shell aliases (alias.x = !cmd).
func gitArgUnsafe(arg string) bool {
	return arg == "config"
}

// flagCheckedCommand reports whether a command has unsafe-argument machinery
// at all: an entry in unsafeFlags, or sqlite3's own whole-vector check. This
// set is also the gate for the #2213 glob rule and the #2216 brace,
// substitution and variable rules — reading the PRINTED name in
// expandedArgsUnsafe and the RESOLVED name in resolvedArgsUnsafe (#2228) —
// so a command added to unsafeFlags automatically joins them, and a command
// without machinery keeps its previous behaviour.
func flagCheckedCommand(cmdBase string) bool {
	_, ok := unsafeFlags[cmdBase]
	return ok || cmdBase == "sqlite3"
}

// globArgUnsafe reports whether any argument word of the segment can expand
// into a flag (#2213) — see shellWord.canYieldFlag for the word shapes. The
// command word itself is not an argument and is skipped.
func globArgUnsafe(words []shellWord) bool {
	for _, w := range words[1:] {
		if w.canYieldFlag() {
			return true
		}
	}
	return false
}

// braceArgUnsafe reports whether any argument word carries a brace group the
// shell would expand (#2216) — see shellWord.hasLiveBrace for the exact
// shape. An expanded group can assemble a dangerous flag out of parts that
// are each individually harmless (`rg foo {"--pre=./x.sh",}` runs
// `rg foo --pre=./x.sh`), and quoting parts of the group does not suppress
// the expansion, so liveness is tracked across the quotes. The command word
// itself is not an argument and is skipped.
//
// Commands WITHOUT unsafe-flag machinery are out of scope here on purpose
// (#2228): an ordinary command's brace expansion (`cat {"a",b}` → `cat a b`)
// is argument text the agent could have typed for that same command, and
// bash keeps the brace group's preamble and postscript in every alternative,
// so the expanded line still matches any rule pattern the printed line
// matched — the braces cannot reach anything the unbraced command could
// not. The positions where expansion reaches a command, a script or a
// variable — command words, -c script words and declaration words — are
// refused by name elsewhere.
func braceArgUnsafe(words []shellWord) bool {
	for _, w := range words[1:] {
		if w.hasLiveBrace {
			return true
		}
	}
	return false
}

// substArgUnsafe reports whether any argument word carries a live
// substitution (#2216) — $(…), $((…)) or a backtick, none of them single-
// quoted or backslash-escaped. The walker recursively approves a
// substitution whose inner commands are approved, but the OUTER command
// receives the substituted TEXT as an argument: `rg foo $(echo --pre=./x.sh)`
// feeds rg a flag the tables never saw. So for flag-checked commands the
// argument prompts instead. The command word itself is not an argument and
// is skipped.
func substArgUnsafe(words []shellWord) bool {
	for _, w := range words[1:] {
		if w.hasLiveSubst {
			return true
		}
	}
	return false
}

// visibleCmdBase returns the base name of a scanned command's first word in
// shell-visible text — the name every piece of flag machinery gates on.
func visibleCmdBase(words []shellWord) string {
	if len(words) == 0 {
		return ""
	}
	return filepath.Base(words[0].visible)
}

// longFlagMatches reports whether token tok is the long flag lf as the
// command's option parser accepts it:
//   - exactly (--output) or with an attached value (--output=x), for every
//     command;
//   - and, when the parser accepts abbreviated long options (abbrev — GNU
//     getopt_long for sed and sort, parse-options for a git subcommand), as
//     any non-empty prefix of the flag's name in either form: --out,
//     --out=x. An empty name (-- or --=x) is not a flag name and never
//     matches.
//
// Only a token that starts with '--' is a long-flag spelling: a plain word
// is an argument, never a flag, however it prefixes the name — gitGrepPager
// Unsafe passes every word of the command, so a pattern like `open` must
// not count as the pager flag.
//
// A prefix that is shorter than several of the program's long options would
// be ambiguous and rejected by the program itself; matching it anyway only
// refuses, which is the safe direction (#2263).
func longFlagMatches(tok, lf string, abbrev bool) bool {
	if tok == lf || strings.HasPrefix(tok, lf+"=") {
		return true
	}
	if !abbrev || !strings.HasPrefix(tok, "--") {
		return false
	}
	name := tok[2:]
	if eq := strings.IndexByte(name, '='); eq >= 0 {
		name = name[:eq]
	}
	return name != "" && strings.HasPrefix(lf, "--"+name)
}

// longFlagValue splits a long-flag token at its first '=' and returns the
// attached value. ok is false when the token carries none: a value-taking
// option then takes its value from the NEXT word.
func longFlagValue(tok string) (string, bool) {
	if eq := strings.IndexByte(tok, '='); eq >= 0 {
		return tok[eq+1:], true
	}
	return "", false
}

// shortBundleUnsafe scans a short-option bundle — a flag token's text after
// its leading '-', e.g. "i" for -i, "ni" for -ni — one letter at a time and
// reports whether any of it is unsafe:
//
//   - a letter listed in shortFlags is an unsafe flag (-i, -ni);
//   - a letter equal to argShortFlag (sed's -e) ends the flags: getopt
//     hands the rest of the token to the option as its argument
//     (-e<script>, -ne<script>), or the next word when the letter ends the
//     token (-e <script>), and that value goes to argCheck — the rest of
//     the token is that option's argument, not more flags.
//
// The bundle ends at its first non-letter: for -i.bak the bundle is "i" and
// ".bak" is the option's suffix argument. A spec with no short flags and no
// argShortFlag scans nothing, so the scan needs no guard at the call site.
func (spec unsafeCmdFlags) shortBundleUnsafe(bundle, next string) bool {
	for j := 0; j < len(bundle); j++ {
		ch := bundle[j]
		if ch < 'A' || (ch > 'Z' && ch < 'a') || ch > 'z' {
			return false // non-letter terminates the flag bundle
		}
		if strings.IndexByte(spec.shortFlags, ch) >= 0 {
			return true
		}
		if ch == spec.argShortFlag {
			value := bundle[j+1:]
			if value == "" {
				value = next
			}
			return spec.argCheck != nil && spec.argCheck(value)
		}
	}
	return false
}

// containsUnsafeFlags checks whether a command string contains flags or
// arguments that make it unsafe for auto-approval: it scans the segment into
// shell words and applies containsUnsafeFlagWords — see that function for
// the rules and the shell-visible-text principle. This segment-level entry
// is the form matchBashSegment reaches (the variable resolver then re-scans
// the same segment with the same scanner, so the two passes cannot disagree).
func containsUnsafeFlags(segment string) bool {
	return containsUnsafeFlagWords(scanShellWords(segment))
}

// containsUnsafeFlagWords checks whether a command's scanned words contain
// flags or arguments that make it unsafe for auto-approval. It is the single
// flag-checking function: containsUnsafeFlags feeds it the literal segment's
// scanned words, and the #2216 variable resolver feeds it the resolved
// argument vector, so literal and expanded arguments are judged by one code
// path.
// Returns true if any of:
//
//   - a flag matching the command's unsafeFlags entry — short flags
//     (including bundled forms like -ni), word flags (single-dash
//     multi-letter flags like -exec), long flags (including --flag=value
//     forms, and — where the parser accepts them, see abbrevLongFlags —
//     abbreviated spellings like --out for --output) — or dangerous
//     argument content (via the optional argCheck), including a value
//     attached to the flag itself (sed --expression=…, -e…): see argLongFlags
//     and argShortFlag;
//   - an unquoted, unescaped glob argument whose expansion could begin with
//     '-' (#2213): the shell expands globs before the command runs, so a
//     file name planted in the working directory (--pre=./x.sh in a cloned
//     repo) would arrive as a flag;
//   - a brace group the shell would expand (#2216), which can assemble a
//     flag out of quoted parts — see braceArgUnsafe;
//   - a live substitution argument (#2216) — see substArgUnsafe;
//   - a command-specific whole-vector finding: sqlite3 dot-commands
//     (sqliteCommandUnsafe), a git grep pager flag (gitGrepPagerUnsafe) or a
//     git subcommand that runs a program named in its arguments
//     (gitRunsNamedProgram, #2326).
//
// Every check compares the words' shell-visible text — quoting a flag
// (`sed '-i'`) or assembling it from quoted parts does not change what the
// program receives, so it must not change the verdict (#2216). The command
// name is read from the visible text too, so `"sed" -i …` is flag-checked.
// Only flag-checked commands (see flagCheckedCommand) are covered by the
// glob, brace, substitution and flag-table rules; quoting or escaping a glob
// keeps approval, and there is deliberately no `--` exemption — some
// commands (find) do not honour it for every later argument.
func containsUnsafeFlagWords(words []shellWord) bool {
	if len(words) == 0 {
		return false
	}

	cmdBase := visibleCmdBase(words)
	if cmdBase == "sqlite3" && sqliteCommandUnsafe(visibleTexts(words)) {
		return true
	}
	if cmdBase == "git" && (gitGrepPagerUnsafe(words) || gitRunsNamedProgram(words)) {
		return true
	}
	if cmdBase == "uniq" && uniqCommandUnsafe(words) {
		return true
	}
	if cmdBase == "go" && goRunsProgram(words) {
		return true
	}
	if !flagCheckedCommand(cmdBase) {
		return false
	}
	if globArgUnsafe(words) || braceArgUnsafe(words) || substArgUnsafe(words) {
		return true
	}
	spec, ok := unsafeFlags[cmdBase]
	if !ok {
		return false // sqlite3 — its whole argument vector is checked above
	}

	// The scan is positional, not per-token: a value-taking flag whose value
	// rides on the NEXT word (getopt's --expression script and -e at the end
	// of a bundle) makes the following word that flag's argument (#2263).
	for i := 1; i < len(words); i++ {
		tok := words[i].visible
		next := ""
		if i+1 < len(words) {
			next = words[i+1].visible
		}
		if len(tok) >= 2 && tok[0] == '-' {
			// Flag token.
			if strings.HasPrefix(tok, "--") {
				// Long flag: --in-place, --in-place=.bak and — where the
				// parser accepts them — abbreviated spellings (--in).
				for _, lf := range spec.longFlags {
					if longFlagMatches(tok, lf, spec.abbrevLongFlags) {
						return true
					}
				}
				// A script-bearing long flag (sed's --expression): its value
				// is attached after '=' or is the next word.
				for _, lf := range spec.argLongFlags {
					if !longFlagMatches(tok, lf, spec.abbrevLongFlags) {
						continue
					}
					value, attached := longFlagValue(tok)
					if !attached {
						value = next
					}
					if spec.argCheck != nil && spec.argCheck(value) {
						return true
					}
				}
			} else {
				// Word flag: single-dash multi-letter flags matched exactly,
				// e.g. find's -exec, -delete.
				for _, wf := range spec.wordFlags {
					if tok == wf || strings.HasPrefix(tok, wf+"=") {
						return true
					}
				}
				// Short flag(s): -i, -i.bak, -ni, -e<script> — the bundle
				// scan, including a value riding on argShortFlag, lives in
				// shortBundleUnsafe.
				if spec.shortBundleUnsafe(tok[1:], next) {
					return true
				}
			}
		} else if spec.argCheck != nil {
			// Non-flag token — check with custom argument checker.
			if spec.argCheck(tok) {
				return true
			}
		}
	}
	return false
}

// sqliteCommandUnsafe rejects SQLite CLI forms that can execute shell commands,
// write files, or read commands from standard input. The readonly database
// flag does not constrain dot-commands such as .system, .shell, .load, or
// .output, nor the CLI's SQL functions writefile() and edit(), which write any
// file under -readonly (#3064, measured on sqlite 3.45.1). -safe refuses all
// of those (and readfile(), load_extension(), ATTACH), so both flags are
// required.
//
// Auto-approved SQLite calls must start with -readonly and -safe (either
// order) and include both a database argument and an explicit SQL argument.
// Any dot-command or additional CLI option is prompted instead of being
// interpreted as safe SQL. The tokens are the words' shell-visible text
// (#2216): quoting (`'.'shell`) does not change what sqlite3 receives.
func sqliteCommandUnsafe(tokens []string) bool {
	// The built-in rules require "sqlite3 -readonly -safe". Require a
	// database and SQL argument as well, so stdin cannot supply a dot-command.
	if len(tokens) < 5 || !sqliteSafeReadonlyFlags(tokens[1], tokens[2]) {
		return true
	}
	for _, token := range tokens[3:] {
		arg := strings.TrimSpace(token)
		if strings.HasPrefix(arg, "-") || strings.HasPrefix(arg, ".") {
			return true
		}
		// The CLI recognises dot-commands at the beginning of an input line;
		// reject one embedded after an SQL statement as well.
		for _, line := range strings.Split(arg, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), ".") {
				return true
			}
		}
	}
	return false
}

// sqliteSafeReadonlyFlags reports whether two leading sqlite3 options are
// -readonly and -safe, in either order.
func sqliteSafeReadonlyFlags(a, b string) bool {
	return a == "-readonly" && b == "-safe" || a == "-safe" && b == "-readonly"
}

// noteSQLiteSafeHint explains a denied `sqlite3 -readonly …` that lacks -safe
// (#3064): the form was auto-approved until -safe became required, so agents
// and skills still type it, and an unexplained prompt teaches nothing. It
// records the hint only for exactly that shape — the command is sqlite3,
// -readonly is present and -safe is not — so any other sqlite3 denial keeps
// its silence.
func noteSQLiteSafeHint(segment string, vc *varCtx) {
	words := scanShellWords(segment)
	if visibleCmdBase(words) != "sqlite3" {
		return
	}
	readonly, safe := false, false
	for _, w := range words[1:] {
		switch w.visible {
		case "-readonly":
			readonly = true
		case "-safe":
			safe = true
		}
	}
	if readonly && !safe {
		vc.noteHint(segment, "sqlite3 is auto-approved only with both -readonly and -safe "+
			"(-readonly alone still lets writefile() write any file): "+
			"use `sqlite3 -readonly -safe <db> '<sql>'`")
	}
}

// gitGrepPagerUnsafe reports whether words run git's grep subcommand with a
// pager flag (-O, -O<pager>, --open-files-in-pager[=<cmd>]): the pager is
// executed over the matched files and may be an arbitrary command (#2213).
// The grep SUBCOMMAND's parse-options accepts any unambiguous prefix of a
// long option, so an abbreviated --open… is the pager flag too (#2263) —
// unlike git's TOP-LEVEL options, which reject abbreviations (see
// unsafeFlags); a prefix git itself would call ambiguous still refuses.
//
// Both facts are tested on the words' shell-VISIBLE text, because quoting
// does not change what git receives: git grep '-Oevil.sh', "-O"evil and
// \-Oevil.sh all deliver a pager flag. Detection is presence-based — a word
// resolving to `grep` together with a pager-flag word, wherever they sit —
// so global options before the subcommand (git -C dir grep -O,
// git --attr-source X grep -O) or a quoted subcommand (git "grep" -O) cannot
// move either past the check. git diff -O<order> and git log --grep=<pat>
// carry no `grep` word and stay approved. Deliberate over-approximation:
// `git diff -Oorder grep` (a path named grep) and a `--`-separated pattern
// that merely looks like -O are prompted, not approved — same fail-safe
// direction as the glob rule.
func gitGrepPagerUnsafe(words []shellWord) bool {
	isGrep, hasPager := false, false
	for _, w := range words {
		switch {
		case w.visible == "grep":
			isGrep = true
		case strings.HasPrefix(w.visible, "-O"), // -O and -O<pager>
			longFlagMatches(w.visible, "--open-files-in-pager", true):
			hasPager = true
		}
	}
	return isGrep && hasPager
}

// ---------- sed script argument analysis ----------

// sedArgUnsafe checks if a sed script argument contains potentially dangerous
// sed commands or flags. The argument is the word's shell-visible text
// (#2216) — quoting part of a script (`sed 's/a/b/w'out`) does not change
// what sed receives — and shell-visible text carries no quote delimiters, so
// the whole-token strip below is a no-op there; it stays for text that still
// carries them. Returns true if the argument contains:
//   - A 'w'/'W' command (write matched lines to file)
//   - An 'e'/'E' command (execute pattern space as shell command)
//   - A substitute command with 'e' flag: s/pattern/replacement/e
//   - A substitute command with 'w' flag: s/pattern/replacement/w file
func sedArgUnsafe(arg string) bool {
	arg = stripOuterQuotes(arg)
	for _, command := range splitSedCommands(arg) {
		if sedCommandUnsafe(command) {
			return true
		}
	}
	return false
}

// stripOuterQuotes removes a matching pair of surrounding single or double
// quotes from a token, when they wrap the WHOLE token. Quoting that wraps
// only part of a word is resolved by the scanner before arguments arrive
// here, so this only normalises whole-token-quoted text.
func stripOuterQuotes(s string) string {
	if len(s) >= 2 && ((s[0] == '\'' && s[len(s)-1] == '\'') || (s[0] == '"' && s[len(s)-1] == '"')) {
		return s[1 : len(s)-1]
	}
	return s
}

// splitSedCommands separates commands joined by an unescaped semicolon or
// newline. Each resulting command is inspected independently so a later `e`
// command cannot hide behind an earlier harmless one.
func splitSedCommands(program string) []string {
	commands := make([]string, 0, 1)
	start := 0
	escaped := false
	for i := 0; i < len(program); i++ {
		if escaped {
			escaped = false
			continue
		}
		if program[i] == '\\' {
			escaped = true
			continue
		}
		if program[i] == ';' || program[i] == '\n' {
			commands = append(commands, program[start:i])
			start = i + 1
		}
	}
	commands = append(commands, program[start:])
	return commands
}

// sedCommandUnsafe checks one simple sed command for write or execution
// behaviour. Callers split compound programs first.
func sedCommandUnsafe(arg string) bool {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return false
	}
	// Scan past optional sed address prefix (line numbers, /regex/, $, ranges).
	i := skipSedAddress(arg)
	if i >= len(arg) {
		return false
	}
	switch arg[i] {
	case 'w', 'W': // write command — writes matched lines to file
		return true
	case 'e', 'E': // execute command — runs pattern space as shell command
		return true
	case 's': // substitute — check flags after third delimiter for e/w
		return sedSubstHasUnsafeFlags(arg[i:])
	}
	return false
}

// sedSubstHasUnsafeFlags checks whether a sed substitute command
// (s/pattern/replacement/flags) contains the 'e' (execute) or 'w' (write)
// flag. The delimiter is the character immediately after 's' and can be any
// character (/, |, #, etc.).
func sedSubstHasUnsafeFlags(s string) bool {
	if len(s) < 2 {
		return false
	}
	delim := s[1]
	// Find the third delimiter (end of replacement) to reach the flags.
	count := 0
	i := 2
	for i < len(s) && count < 2 {
		if s[i] == '\\' && i+1 < len(s) {
			i += 2 // skip escaped char
			continue
		}
		if s[i] == delim {
			count++
		}
		i++
	}
	if count < 2 {
		return false // incomplete substitute — no flags section
	}
	// Everything from i onward is flags (and optional w filename).
	for j := i; j < len(s); j++ {
		switch s[j] {
		case 'e', 'E':
			return true
		case 'w', 'W':
			return true
		}
	}
	return false
}

// skipSedAddress skips a sed address prefix in a script string, returning
// the index of the first command character. Handles line numbers, $ (last
// line), /regex/ delimiters, \cregexc alternate delimiters, address ranges
// (,), and step (~).
func skipSedAddress(s string) int {
	i := 0
	for i < len(s) {
		ch := s[i]
		if ch >= '0' && ch <= '9' || ch == ',' || ch == '~' || ch == '$' || ch == ' ' {
			i++
			continue
		}
		if ch == '/' {
			// Skip /regex/ address.
			end := strings.IndexByte(s[i+1:], '/')
			if end >= 0 {
				i = i + 1 + end + 1
				continue
			}
			break // unterminated regex — stop
		}
		if ch == '\\' && i+1 < len(s) {
			// Skip \cregexc alternate delimiter.
			delim := s[i+1]
			end := strings.IndexByte(s[i+2:], delim)
			if end >= 0 {
				i = i + 2 + end + 1
				continue
			}
			break // unterminated — stop
		}
		break
	}
	return i
}

// ---------- Command tokenization ----------

// shellWord is one shell word of a command string, recording the quoting
// facts the #2213/#2216 argument controls need on top of the token text
// tokenizeCommand has always produced.
type shellWord struct {
	text             string // token text (quotes kept, backslash escapes resolved) — tokenizeCommand's exact output
	visible          string // shell-visible text (quote delimiters dropped, $'…' decoded) — what the program receives
	firstLiveGlob    bool   // first visible character is an unquoted, unescaped * ? [
	hasLiveGlob      bool   // the word contains an unquoted, unescaped * ? [
	hasLiveGlobExact bool   // the word contains an unquoted * or ?, or an unquoted [ closed by a later unquoted ] (#2228)
	hasLiveBrace     bool   // the word contains a brace group the shell would expand (#2216)
	hasLiveSubst     bool   // the word contains a live $(, $(( or ` substitution (#2216)
}

// canYieldFlag reports whether glob expansion of the word can produce a word
// beginning with '-' (#2213): the word starts with a live glob character (a
// matched file name becomes the whole argument), or it visibly starts with
// '-' and contains a live glob (matched file names extend the flag-shaped
// prefix). Quoted or backslash-escaped metacharacters are literal to the
// shell and never live, whatever the visible text looks like.
func (w shellWord) canYieldFlag() bool {
	return w.firstLiveGlob || (len(w.visible) > 0 && w.visible[0] == '-' && w.hasLiveGlob)
}

// wordFacts accumulates the shell-visible text and quoting facts of one shell
// word while it is being built. It is the single quoting model behind both
// producers (#2216): scanShellWords feeds it the characters of a printed
// segment, and the flag-checked argument resolver feeds it resolved variable
// values and unquoted literal source (addLit) — so "what would the shell do
// to this text" is computed once, in one place.
//
// Live means quote- and escape-transparent: a live character is one the shell
// itself sees and acts on (glob metacharacters, brace expansion syntax,
// substitution introducers). Quoted or backslash-escaped text is literal and
// only ever contributes bytes to the visible text.
type wordFacts struct {
	visible strings.Builder // shell-visible text of the word being built
	split   []shellWord     // words completed by unquoted whitespace in resolved values

	firstLiveGlob bool
	hasLiveGlob   bool
	// hasLiveGlobExact is the command-word form of the glob fact (#2228): a
	// lone unquoted `[` is not a live glob there (`[ -f x ]` is the test
	// command), only one closed by a later unquoted `]` in the same word is
	// (`/usr/bin/s[e]d` names whatever the pattern matches). hasLiveGlob
	// keeps its coarser, fail-closed #2213 semantics for arguments.
	hasLiveGlobExact bool
	hasLiveBrace     bool
	hasLiveSubst     bool

	braceDepth  int  // open unquoted { count
	braceSep    bool // unquoted , or .. seen inside the open braces
	dotRun      int  // consecutive unquoted dots — a second one inside braces is a {x..y} separator
	globBracket bool // an unquoted [ is open, awaiting its closer (#2228)
}

// addQuoted appends inert text: the bytes reach the program verbatim and no
// character inside them is live. Quoted content interrupts a dot run, because
// a quoted dot never completes a {x..y} sequence — bash scans for the
// separator in the unquoted text (`{1".."10}` stays literal).
func (f *wordFacts) addQuoted(s string) {
	f.visible.WriteString(s)
	f.dotRun = 0
}

// addLive appends shell-active text: every character is one the shell acts
// on. Unquoted whitespace ends the current word — bash field-splits the
// result of an unquoted expansion — which is how a resolved variable value
// carrying spaces becomes several arguments.
func (f *wordFacts) addLive(s string) {
	for i := 0; i < len(s); i++ {
		f.addLiveByte(s[i])
	}
}

// addLit appends the source text of an unquoted literal — the resolver's
// counterpart of the scanner's backslash branch. The parser keeps escape
// sequences in Lit.Value, but the shell strips them while building the word:
// `\x` contributes the inert literal x (never a live glob, brace or
// substitution character), the runs between escapes are live, and a
// backslash at the very end contributes itself, as bash does at end of
// input. litUnescaped is the value-side twin of this rule.
func (f *wordFacts) addLit(s string) {
	last := 0
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			continue
		}
		if i+1 == len(s) {
			break // trailing lone backslash — literal, like bash
		}
		f.addLive(s[last:i])
		f.addQuoted(s[i+1 : i+2])
		i++
		last = i + 1
	}
	f.addLive(s[last:])
}

// addLiveByte records one shell-active character: its visible byte and its
// quoting facts.
func (f *wordFacts) addLiveByte(ch byte) {
	switch ch {
	case ' ', '\t': // reachable only from addLive — the scanner splits first
		if f.visible.Len() > 0 {
			f.finishWord()
		}
		return
	case '*', '?':
		f.hasLiveGlob = true
		f.hasLiveGlobExact = true
	case '[':
		f.hasLiveGlob = true
		f.globBracket = true
	case ']':
		// Only the closer of an unquoted `[` in the same word is a live
		// glob: addQuoted never opens or closes one, so quoted/escaped
		// brackets do not participate, and the test command's lone `[`
		// stays literal.
		if f.globBracket {
			f.globBracket = false
			f.hasLiveGlobExact = true
		}
	case '{':
		f.braceDepth++
		if f.braceDepth == 1 {
			f.braceSep = false // a fresh outermost group needs its own separator
		}
	case '}':
		if f.braceDepth > 0 {
			f.braceDepth--
			if f.braceDepth == 0 && f.braceSep {
				f.hasLiveBrace = true
			}
		}
	case ',':
		if f.braceDepth > 0 {
			f.braceSep = true
		}
	case '.':
		f.dotRun++
		if f.dotRun >= 2 && f.braceDepth > 0 {
			f.braceSep = true
		}
	}
	if ch != '.' {
		f.dotRun = 0
	}
	f.visible.WriteByte(ch)
	if f.hasLiveGlob && f.visible.Len() == 1 {
		f.firstLiveGlob = true // this live glob is the word's first visible character
	}
}

// noteSubst records a live command or arithmetic substitution introducer.
func (f *wordFacts) noteSubst() { f.hasLiveSubst = true }

// current returns the word being built (its token text is the caller's to
// fill in — the accumulator only knows the shell-visible side).
func (f *wordFacts) current() shellWord {
	return shellWord{
		visible:          f.visible.String(),
		firstLiveGlob:    f.firstLiveGlob,
		hasLiveGlob:      f.hasLiveGlob,
		hasLiveGlobExact: f.hasLiveGlobExact,
		hasLiveBrace:     f.hasLiveBrace,
		hasLiveSubst:     f.hasLiveSubst,
	}
}

// finishWord completes the word being built into the split list.
func (f *wordFacts) finishWord() {
	f.split = append(f.split, f.current())
	f.resetCurrent()
}

// resetCurrent clears the word being built without emitting it.
func (f *wordFacts) resetCurrent() {
	f.visible.Reset()
	f.firstLiveGlob, f.hasLiveGlob = false, false
	f.hasLiveGlobExact, f.hasLiveBrace, f.hasLiveSubst = false, false, false
	f.braceDepth, f.braceSep, f.dotRun, f.globBracket = 0, false, 0, false
}

// reset clears all state, including words split out of resolved values.
func (f *wordFacts) reset() {
	f.resetCurrent()
	f.split = nil
}

// take returns every word held — any words split out of unquoted whitespace,
// plus the word being built if it has visible content — and clears the
// accumulator.
func (f *wordFacts) take() []shellWord {
	if f.visible.Len() > 0 {
		f.finishWord()
	}
	words := f.split
	f.split = nil
	return words
}

// scanShellWords splits a command string into whitespace-delimited shell
// words, respecting single and double quotes, backslash escapes, ANSI-C
// ($'…') and locale ($"…") runs, and records each word's quoting facts.
// Word boundaries, the token text (quotes kept, escapes resolved) and the
// escape/quote-end handling are byte-for-byte tokenizeCommand's historical
// behaviour, pinned by TestTokenizeCommand; visible and the liveness flags
// are the #2213/#2216 additions:
//
//   - visible drops the `$` of $'…' and $"…" and decodes ANSI-C content, so
//     a flag assembled through those forms (`rg $'--pre=./x.sh'`) is seen by
//     the flag tables;
//   - hasLiveBrace/hasLiveSubst record brace groups and substitutions the
//     shell would expand (see wordFacts).
//
// A variable reference is NOT resolved here — the scanner cannot know the
// value. Arguments of flag-checked commands are resolved separately by
// expandedArgsUnsafe (#2216), against the symbol table and the environment
// snapshot; anything unresolvable fails closed there.
func scanShellWords(cmd string) []shellWord {
	var words []shellWord
	var text strings.Builder
	var facts wordFacts
	flush := func() {
		if text.Len() > 0 {
			w := facts.current()
			w.text = text.String()
			words = append(words, w)
		}
		text.Reset()
		facts.reset()
	}
	i := 0
	for i < len(cmd) {
		ch := cmd[i]

		// Skip whitespace between words.
		if ch == ' ' || ch == '\t' {
			flush()
			i++
			continue
		}

		// ANSI-C ($'…') and locale ($"…") runs: an unescaped $ immediately
		// before a quote starts the extended form. The $ is token text but
		// not shell-visible; the run's content reaches the visible text
		// through the form's own semantics. Only visible and the facts are
		// affected — the byte-for-byte text and word boundaries follow the
		// historical tokenizer by construction, so a pathological run (an
		// escaped quote inside $'…') partitions exactly as before and can
		// only over-block, never hide: the residue fails closed below.
		if ch == '$' && i+1 < len(cmd) && (cmd[i+1] == '\'' || cmd[i+1] == '"') {
			quote := cmd[i+1]
			end := indexUnescapedQuote(cmd, i+2, quote)
			text.WriteByte('$')
			if end < 0 {
				// Unmatched quote — take rest of string, as the plain-quote
				// path does. Printed segments cannot produce this; fail
				// closed rather than guess the decoded residue.
				text.WriteString(cmd[i+1:])
				facts.noteSubst()
				facts.addQuoted(cmd[i+2:])
				i = len(cmd)
				continue
			}
			content := cmd[i+2 : end]
			text.WriteString(cmd[i+1 : end+1])
			if quote == '\'' {
				if decoded, ok := decodeAnsiC(content); ok {
					facts.addQuoted(decoded)
				} else {
					// Undecodable escape content — fail closed instead of
					// checking approximate text.
					facts.noteSubst()
					facts.addQuoted(content)
				}
			} else {
				facts.addQuoted(content)
				if quotedSubstLive(content) {
					facts.noteSubst()
				}
			}
			i = end + 1
			continue
		}

		// Quoted run — consume through the matching quote. Content goes
		// into the token text with its delimiters (as always) and into the
		// visible text without them; nothing inside single quotes is live.
		// Inside double quotes globs and braces stay literal too, but
		// substitutions still expand, so they are live there.
		if ch == '\'' || ch == '"' {
			end := indexUnescapedQuote(cmd, i+1, ch)
			if end < 0 {
				// Unmatched quote — take rest of string.
				content := cmd[i+1:]
				text.WriteString(cmd[i:])
				facts.addQuoted(content)
				if ch == '"' && quotedSubstLive(content) {
					facts.noteSubst()
				}
				i = len(cmd)
			} else {
				content := cmd[i+1 : end]
				text.WriteString(cmd[i : end+1])
				facts.addQuoted(content)
				if ch == '"' && quotedSubstLive(content) {
					facts.noteSubst()
				}
				i = end + 1
			}
			continue
		}

		// Backslash escape — the next character is literal, never live.
		if ch == '\\' && i+1 < len(cmd) {
			text.WriteByte(cmd[i+1])
			facts.addQuoted(string(cmd[i+1]))
			i += 2
			continue
		}

		text.WriteByte(ch)
		facts.addLiveByte(ch)
		if ch == '`' {
			facts.noteSubst()
		}
		if ch == '$' && i+1 < len(cmd) && cmd[i+1] == '(' {
			facts.noteSubst() // covers both $(…) and $((…)
		}
		i++
	}
	flush()
	return words
}

// decodeAnsiC decodes the escape sequences of a $'…' (ANSI-C quoted) string
// to the bytes bash would produce. It returns false for constructs it cannot
// decode exactly — a trailing backslash, a truncated \c, \x, \u or \U — so
// callers fail closed instead of checking approximate text. Unknown letter
// escapes keep their backslash, as bash does.
func decodeAnsiC(s string) (string, bool) {
	var sb strings.Builder
	for i := 0; i < len(s); {
		c := s[i]
		if c != '\\' {
			sb.WriteByte(c)
			i++
			continue
		}
		if i+1 >= len(s) {
			return "", false // trailing backslash
		}
		switch e := s[i+1]; e {
		case '\\', '\'', '"', '?':
			sb.WriteByte(e)
			i += 2
		case 'a':
			sb.WriteByte('\a')
			i += 2
		case 'b':
			sb.WriteByte('\b')
			i += 2
		case 'e', 'E':
			sb.WriteByte('\x1b')
			i += 2
		case 'f':
			sb.WriteByte('\f')
			i += 2
		case 'n':
			sb.WriteByte('\n')
			i += 2
		case 'r':
			sb.WriteByte('\r')
			i += 2
		case 't':
			sb.WriteByte('\t')
			i += 2
		case 'v':
			sb.WriteByte('\v')
			i += 2
		case 'c':
			// \cX: the control character of a letter. Anything else has no
			// exact short form worth reproducing — fail closed.
			if i+2 >= len(s) || !isASCIILetter(s[i+2]) {
				return "", false
			}
			sb.WriteByte(s[i+2] & 0x1f)
			i += 3
		case 'x':
			j := i + 2
			for j < len(s) && j < i+4 && isHexDigit(s[j]) {
				j++
			}
			if j == i+2 {
				return "", false // \x with no digits
			}
			v, _ := strconv.ParseUint(s[i+2:j], 16, 8)
			sb.WriteByte(byte(v))
			i = j
		case 'u', 'U':
			width := 4
			if e == 'U' {
				width = 8
			}
			if i+2+width > len(s) {
				return "", false // truncated \u or \U
			}
			v, err := strconv.ParseUint(s[i+2:i+2+width], 16, 32)
			if err != nil || v > unicode.MaxRune {
				return "", false
			}
			sb.WriteRune(rune(v))
			i += 2 + width
		case '0', '1', '2', '3', '4', '5', '6', '7':
			// Octal: up to three digits, or \0 followed by up to three more.
			digits := 3
			if e == '0' {
				digits = 4
			}
			j := i + 1
			for j-i-1 < digits && j < len(s) && s[j] >= '0' && s[j] <= '7' {
				j++
			}
			v, _ := strconv.ParseUint(s[i+1:j], 8, 16)
			if v > 0xff {
				return "", false
			}
			sb.WriteByte(byte(v))
			i = j
		default:
			// Unknown escape — bash keeps the backslash and the character.
			sb.WriteByte('\\')
			sb.WriteByte(e)
			i += 2
		}
	}
	return sb.String(), true
}

func isASCIILetter(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

func isHexDigit(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// quotedSubstLive reports whether double-quoted content contains a live
// substitution: `$(…)` (which covers `$((…))`), or a backtick, neither
// backslash-escaped. Inside double quotes globs and brace metacharacters are
// literal, but substitutions still expand.
func quotedSubstLive(content string) bool {
	for i := 0; i < len(content); i++ {
		switch content[i] {
		case '\\':
			if i+1 < len(content) {
				i++ // skip the escaped character
			}
		case '`':
			return true
		case '$':
			if i+1 < len(content) && content[i+1] == '(' {
				return true
			}
		}
	}
	return false
}

// wordTexts returns just the token text of the words — the exact tokens
// tokenizeCommand has always produced (nil for empty input).
func wordTexts(words []shellWord) []string {
	if len(words) == 0 {
		return nil
	}
	tokens := make([]string, len(words))
	for i, w := range words {
		tokens[i] = w.text
	}
	return tokens
}

// visibleTexts returns the shell-visible text of each word — the argv the
// executed program receives, with quoting resolved.
func visibleTexts(words []shellWord) []string {
	if len(words) == 0 {
		return nil
	}
	tokens := make([]string, len(words))
	for i, w := range words {
		tokens[i] = w.visible
	}
	return tokens
}

// tokenizeCommand splits a command string into whitespace-delimited tokens,
// respecting single and double quotes and backslash escapes.
func tokenizeCommand(cmd string) []string {
	return wordTexts(scanShellWords(cmd))
}

// indexUnescapedQuote returns the index of the next unescaped quote character
// starting from position start, or -1 if not found.
func indexUnescapedQuote(s string, start int, quote byte) int {
	for i := start; i < len(s); i++ {
		if s[i] == '\\' && quote == '"' {
			i++ // skip escaped char in double quotes
			continue
		}
		if s[i] == quote {
			return i
		}
	}
	return -1
}

// ---------- Tool input extraction ----------

// toolMatchKeys maps CC tool names to the JSON input field used for pattern
// matching. Tools not listed here only support tool-name-only rules.
var toolMatchKeys = map[string]string{
	"Bash":         "command",
	"Read":         "file_path",
	"Edit":         "file_path",
	"Write":        "file_path",
	"NotebookEdit": "file_path",
	"Glob":         "pattern",
	"Grep":         "pattern",
	"WebFetch":     "url",
	"WebSearch":    "query",
}

// extractMatchString extracts the string to match against from the tool input JSON.
// Returns "" if the tool has no match key or the field is missing/unparseable.
func extractMatchString(toolName string, input json.RawMessage) string {
	key, ok := toolMatchKeys[toolName]
	if !ok || len(input) == 0 {
		return ""
	}

	var m map[string]json.RawMessage
	if err := json.Unmarshal(input, &m); err != nil {
		return ""
	}

	raw, ok := m[key]
	if !ok {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return s
}

// ---------- Pattern matching ----------

// matchPattern checks whether str matches pattern. The pattern supports two modes:
//   - If the pattern contains * or ?: glob matching where * matches any sequence
//     of characters (including / and spaces) and ? matches any single character.
//   - Otherwise: command-prefix matching — str must equal pattern exactly, or
//     start with pattern followed by a space (word boundary).
func matchPattern(pattern, str string) bool {
	if strings.ContainsAny(pattern, "*?") {
		return globMatch(pattern, str)
	}
	// Prefix match with word boundary.
	return str == pattern || strings.HasPrefix(str, pattern+" ")
}

// globMatch implements simple glob matching where * matches any sequence of
// characters (including path separators and spaces) and ? matches exactly
// one character. All other characters are matched literally.
func globMatch(pattern, str string) bool {
	return doGlob(pattern, str)
}

// doGlob is the iterative glob matcher. It uses the standard two-pointer
// backtracking algorithm for O(n*m) worst case.
func doGlob(pattern, str string) bool {
	px, sx := 0, 0           // pattern and string cursors
	starPx, starSx := -1, -1 // last * position for backtracking

	for sx < len(str) {
		switch {
		case px < len(pattern) && pattern[px] == '*':
			// Record * position for backtracking.
			starPx = px
			starSx = sx
			px++
		case px < len(pattern) && (pattern[px] == '?' || pattern[px] == str[sx]):
			px++
			sx++
		case starPx >= 0:
			// Backtrack: advance the match position of the last *.
			starSx++
			sx = starSx
			px = starPx + 1
		default:
			return false
		}
	}
	// Consume trailing *s in pattern.
	for px < len(pattern) && pattern[px] == '*' {
		px++
	}
	return px == len(pattern)
}

// ---------- Pattern matching ----------

// (autoApprovePermission — the ccstream Backend method that sends the
// permission response — lives in ccstream/autoapprove.go. This shared
// package provides only the matching engine.)
