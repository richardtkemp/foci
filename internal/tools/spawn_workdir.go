package tools

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// A spawn's working directory (#3349). Dick 2026-12-13: a spawn may be given a
// directory (a repo) to work in. Claude Code loads CLAUDE.md only from its
// launch cwd, and starting the spawn there was rejected (character prompts and
// ./skills paths are workspace-relative; transcripts are keyed by workdir,
// #3326). So the session starts as today, and its task opens with an
// instruction to cd to the directory, then the text of the directory's agent
// instruction files, marked as already provided, then the task as written.

// spawnWorkDirDoc is the work_dir parameter's doc.
const spawnWorkDirDoc = "An absolute path to a directory (e.g. a repo) the spawn works in. The spawn still starts in your workspace with its normal prompt; its task opens with an instruction to cd to this directory, then the text of the directory's agent instruction files (CLAUDE.md, .claude/CLAUDE.md, CLAUDE.local.md, AGENTS.md, AGENTS.override.md, in this directory and its parents up to the repo root, with their @imports inside the repo), so it need not read them. Not for raw mode."

// workDirFileNames are the instruction files looked for in each directory,
// in the order they are given: Claude Code's project memory (CLAUDE.md,
// .claude/CLAUDE.md, CLAUDE.local.md), then the AGENTS.md convention codex
// and opencode read (codex's AGENTS.override.md too). A name matches in any
// case (claude.md is CLAUDE.md).
var workDirFileNames = []string{"CLAUDE.md", ".claude/CLAUDE.md", "CLAUDE.local.md", "AGENTS.md", "AGENTS.override.md"}

const (
	// workDirFileMax caps the text given of one file; the rest is cut with a
	// note naming the file, which the spawn can read itself.
	workDirFileMax = 64 << 10
	// workDirTotalMax caps the text given of all files: a file past it is
	// named, not inlined.
	workDirTotalMax = 256 << 10
	// workDirImportDepth is how many hops of @imports are followed: Claude
	// Code's own limit.
	workDirImportDepth = 5
	// workDirMaxAncestors bounds the walk up to the repo root.
	workDirMaxAncestors = 64
)

// workDirImportRe finds an @import: an @ at the start of a line or after
// space or an opening bracket, followed by a path. A token that names no
// existing file (an @mention, an email's domain) is ignored.
var workDirImportRe = regexp.MustCompile(`(?:^|[\s(\[])@([^\s)\]]+)`)

// checkSpawnWorkDir validates a work_dir parameter and returns it cleaned.
// The exec bridge does not carry the caller's cwd, so the path must be
// absolute.
func checkSpawnWorkDir(raw string) (string, error) {
	dir := strings.TrimSpace(raw)
	if dir == "" {
		return "", nil
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("work_dir must be an absolute path, not %q", dir)
	}
	dir = filepath.Clean(dir)
	info, err := os.Stat(dir)
	if err != nil {
		return "", fmt.Errorf("work_dir %s: %w", dir, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("work_dir %s is not a directory", dir)
	}
	return dir, nil
}

// workDirFile is one instruction file given to the spawn.
type workDirFile struct {
	path       string
	importedBy string // the file whose @import named it; "" for a file found by name
	text       string
	cut        bool // text was cut at workDirFileMax
}

// workDirFiles is what collectWorkDirFiles found.
type workDirFiles struct {
	files     []workDirFile
	notInline []string // files named but not inlined, each with why
}

// collectWorkDirFiles finds dir's instruction files: in each directory from
// the repo root (the nearest ancestor holding .git; dir alone outside a repo)
// down to dir, the workDirFileNames that exist, each followed by its
// @imports. A file reached twice (a symlink, a repeated import) is given once.
func collectWorkDirFiles(dir string) workDirFiles {
	root := repoRootOf(dir)
	c := &workDirCollector{root: root}
	for _, d := range dirsFromRoot(root, dir) {
		for _, name := range workDirFileNames {
			p, ok := findCaseInsensitive(d, name)
			if !ok {
				continue
			}
			c.add(p, "", 0)
		}
	}
	return c.out
}

type workDirCollector struct {
	root  string
	seen  []os.FileInfo
	total int
	out   workDirFiles
}

func (c *workDirCollector) isSeen(info os.FileInfo) bool {
	for _, s := range c.seen {
		if os.SameFile(s, info) {
			return true
		}
	}
	return false
}

// add gives file p (and, below the depth limit, its @imports).
func (c *workDirCollector) add(p, importedBy string, depth int) {
	info, err := os.Stat(p)
	if err != nil || !info.Mode().IsRegular() || c.isSeen(info) {
		return
	}
	c.seen = append(c.seen, info)
	data, err := os.ReadFile(p)
	if err != nil {
		c.out.notInline = append(c.out.notInline, fmt.Sprintf("%s (could not be read: %v)", p, err))
		return
	}
	text := string(data)
	if strings.TrimSpace(text) == "" {
		return
	}
	if c.total >= workDirTotalMax {
		c.out.notInline = append(c.out.notInline, p+" (left out: the files above already fill the size limit; read it yourself if needed)")
		return
	}
	f := workDirFile{path: p, importedBy: importedBy, text: text}
	if limit := min(workDirFileMax, workDirTotalMax-c.total); len(f.text) > limit {
		f.text, f.cut = strings.ToValidUTF8(f.text[:limit], ""), true
	}
	c.total += len(f.text)
	c.out.files = append(c.out.files, f)
	if depth >= workDirImportDepth {
		return
	}
	for _, imp := range workDirImports(text) {
		ip := resolveWorkDirImport(imp, filepath.Dir(p))
		if ip == "" {
			continue
		}
		if st, err := os.Stat(ip); err != nil || !st.Mode().IsRegular() {
			continue // no such file: an @mention, not an import
		}
		// Only a file inside the repo is read: foci reads it, not the spawn,
		// so a file outside it would bypass the spawn's own permission rules.
		if !pathWithin(c.root, ip) {
			c.out.notInline = append(c.out.notInline, fmt.Sprintf("%s (imported by %s; outside %s, so not inlined: read it yourself if needed)", ip, p, c.root))
			continue
		}
		c.add(ip, p, depth+1)
	}
}

// workDirImports returns the @import paths in text, outside fenced code
// blocks and inline code spans (Claude Code ignores those too).
func workDirImports(text string) []string {
	var out []string
	fenced := false
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			fenced = !fenced
			continue
		}
		if fenced {
			continue
		}
		for _, m := range workDirImportRe.FindAllStringSubmatch(stripCodeSpans(line), -1) {
			out = append(out, strings.TrimRight(m[1], ".,;:"))
		}
	}
	return out
}

// stripCodeSpans blanks out `inline code` in line.
func stripCodeSpans(line string) string {
	var b strings.Builder
	in := false
	for _, r := range line {
		if r == '`' {
			in = !in
			b.WriteRune(' ')
			continue
		}
		if in {
			b.WriteRune(' ')
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// resolveWorkDirImport resolves an @import path as Claude Code does: ~/ from
// the home directory, an absolute path as is, anything else from the
// importing file's directory.
func resolveWorkDirImport(imp, base string) string {
	switch {
	case imp == "":
		return ""
	case strings.HasPrefix(imp, "~/"):
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		return filepath.Join(home, imp[2:])
	case filepath.IsAbs(imp):
		return filepath.Clean(imp)
	default:
		return filepath.Join(base, imp)
	}
}

// pathWithin reports whether p, with symlinks resolved, is inside root.
func pathWithin(root, p string) bool {
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		p = r
	}
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// repoRootOf returns the nearest ancestor of dir (dir included) holding a
// .git entry, or dir itself when there is none.
func repoRootOf(dir string) string {
	d := dir
	for range workDirMaxAncestors {
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			return d
		}
		parent := filepath.Dir(d)
		if parent == d {
			break
		}
		d = parent
	}
	return dir
}

// dirsFromRoot returns root, then each directory down to dir (dir is root or
// below it).
func dirsFromRoot(root, dir string) []string {
	var dirs []string
	for d := dir; ; d = filepath.Dir(d) {
		dirs = append([]string{d}, dirs...)
		if d == root || filepath.Dir(d) == d || len(dirs) > workDirMaxAncestors {
			break
		}
	}
	return dirs
}

// findCaseInsensitive returns the path of name (which may hold one
// subdirectory, as .claude/CLAUDE.md does) under dir, matching each part in
// any case. An exact match is preferred.
func findCaseInsensitive(dir, name string) (string, bool) {
	cur := dir
	for _, part := range strings.Split(name, "/") {
		next, ok := matchEntry(cur, part)
		if !ok {
			return "", false
		}
		cur = next
	}
	return cur, true
}

func matchEntry(dir, part string) (string, bool) {
	if _, err := os.Lstat(filepath.Join(dir, part)); err == nil {
		return filepath.Join(dir, part), true
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			spawnLog.Debugf("work_dir: read %s: %v", dir, err)
		}
		return "", false
	}
	for _, e := range entries {
		if strings.EqualFold(e.Name(), part) {
			return filepath.Join(dir, e.Name()), true
		}
	}
	return "", false
}

// withSpawnWorkDir returns the task a spawn given work_dir dir receives: the
// cd instruction, dir's instruction files marked as already provided, then
// the task as the parent wrote it (Dick 2026-12-13, #3349). dir "" returns
// the task unchanged.
func withSpawnWorkDir(dir, task string) string {
	if dir == "" {
		return task
	}
	found := collectWorkDirFiles(dir)
	var b strings.Builder
	fmt.Fprintf(&b, "Your working directory for this task is %s. cd there before you start, and run commands and resolve relative paths from it (if your shell does not keep its directory between calls, cd there in each command).\n\n", dir)
	if len(found.files) == 0 {
		fmt.Fprintf(&b, "No agent instruction file (CLAUDE.md, AGENTS.md or a variant) was found in %s.\n", dir)
	} else {
		b.WriteString("The agent instruction files of that directory are below. They are already provided here: you do not need to read them again.\n")
		for _, f := range found.files {
			attrs := fmt.Sprintf("path=%q", f.path)
			if f.importedBy != "" {
				attrs += fmt.Sprintf(" imported-by=%q", f.importedBy)
			}
			fmt.Fprintf(&b, "\n<instruction-file %s>\n%s", attrs, strings.TrimRight(f.text, "\n"))
			if f.cut {
				fmt.Fprintf(&b, "\n[cut at %d bytes: read the rest of %s yourself]", workDirFileMax, f.path)
			}
			b.WriteString("\n</instruction-file>\n")
		}
	}
	if len(found.notInline) > 0 {
		b.WriteString("\nNot included here:\n")
		for _, n := range found.notInline {
			b.WriteString("- " + n + "\n")
		}
	}
	b.WriteString("\nYour task:\n\n")
	b.WriteString(task)
	return b.String()
}
