package resources

import (
	"regexp"
	"strings"
	"time"

	"foci/internal/procinfo"
)

// maxCommandRunes caps the command line in a kill message. A claude process
// carries whole prompts in its arguments.
const maxCommandRunes = 300

// describe says whose work a process is: its age, command line, working
// directory and the foci session it was started for. A part it cannot read is left out.
func (g *MemoryGuard) describe(pid int, procs []procinfo.Proc) string {
	var sb strings.Builder
	if age, err := procinfo.Age(pid); err == nil {
		sb.WriteString("; running for " + age.Round(time.Second).String())
	}
	if argv, err := procinfo.Cmdline(pid); err == nil && len(argv) > 0 {
		sb.WriteString("; command: " + g.cleanCommand(argv))
	}
	if cwd, err := procinfo.Cwd(pid); err == nil && cwd != "" {
		sb.WriteString("; directory: " + g.clean(cwd))
	}
	if s := sessionOf(pid, procs, procinfo.EnvValue); s != "" {
		sb.WriteString("; started for session: " + s)
	}
	return sb.String()
}

// sessionOf returns the FOCI_SESSION_KEY pid was started with, or that of its
// nearest ancestor that has one: a program may clear its children's
// environment, and macOS does not show that of its own programs.
func sessionOf(pid int, procs []procinfo.Proc, envValue func(int, string) (string, error)) string {
	parent := make(map[int]int, len(procs))
	for _, p := range procs {
		parent[p.PID] = p.PPID
	}
	for seen := map[int]bool{}; pid > 1 && !seen[pid]; pid = parent[pid] {
		seen[pid] = true
		if s, err := envValue(pid, "FOCI_SESSION_KEY"); err == nil && s != "" {
			return s
		}
	}
	return ""
}

const redacted = "[REDACTED]"

// secretName matches a name whose value is a credential, in any of the forms
// a command line has: --db-password, GITHUB_TOKEN, X-Api-Key.
const secretName = `[\w-]*(?:passw|passphrase|secret|token|api[-_]?key|access[-_]?key|private[-_]?key|credential|authorization|cookie)[\w-]*`

var (
	secretFlagRe          = regexp.MustCompile(`(?i)^--?` + secretName + `$`)
	secretAssignmentArgRe = regexp.MustCompile(`(?i)^` + secretName + `=`)
	secretFlagInRe        = regexp.MustCompile(`(?i)(--?` + secretName + `\s+)("[^"]*"|'[^']*'|[^\s"'-]\S*)`)
	secretAssignRe        = regexp.MustCompile(`(?i)(` + secretName + `=)("[^"]*"|'[^']*'|[^\s"']+)`)
	secretHeaderRe        = regexp.MustCompile(`(?i)(` + secretName + `["']?\s*:\s*["']?)[^"'\r\n]+`)
	urlUserinfoRe         = regexp.MustCompile(`(://)[^/\s@]+@`)
	basicAuthRe           = regexp.MustCompile(`((?:^|\s)(?:-u|--user)[\s=]+)[^\s:]+:\S+`)
)

// cleanCommand renders argv on one line without its secrets, capped.
func (g *MemoryGuard) cleanCommand(argv []string) string {
	out := make([]string, 0, len(argv))
	for i, a := range argv {
		prev := ""
		if i > 0 {
			prev = argv[i-1]
		}
		switch {
		case secretFlagRe.MatchString(prev) && !strings.HasPrefix(a, "-"),
			(prev == "-u" || prev == "--user") && strings.Contains(a, ":"):
			a = redacted
		case prev != "-c" && secretAssignmentArgRe.MatchString(a):
			// NAME=value or --name=value: the value runs to the end, spaces
			// included. After -c it is a script, which clean takes apart.
			a = a[:strings.IndexByte(a, '=')+1] + redacted
		default:
			a = g.clean(a)
		}
		out = append(out, a)
	}
	s := strings.Join(out, " ")
	if r := []rune(s); len(r) > maxCommandRunes {
		s = string(r[:maxCommandRunes]) + "…"
	}
	return s
}

// clean removes secrets from text and puts it on one line: the known values
// first, then what a credential's name or place gives away.
func (g *MemoryGuard) clean(s string) string {
	if g.redact != nil {
		s = g.redact(s)
	}
	s = urlUserinfoRe.ReplaceAllString(s, "${1}"+redacted+"@")
	s = basicAuthRe.ReplaceAllString(s, "${1}"+redacted)
	s = secretHeaderRe.ReplaceAllString(s, "${1}"+redacted)
	s = secretAssignRe.ReplaceAllString(s, "${1}"+redacted)
	s = secretFlagInRe.ReplaceAllString(s, "${1}"+redacted)
	return strings.Join(strings.Fields(s), " ")
}
