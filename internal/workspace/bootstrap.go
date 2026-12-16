package workspace

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	"foci/internal/log"
	"foci/internal/provider"
)

var (
	workspaceLog = log.NewComponentLogger("workspace")
)

// DefaultFileOrder is the default order for loading workspace files.
// Matches provision.DefaultSystemFiles so provisioned and non-provisioned
// agents use the same directory layout.
var DefaultFileOrder = []string{
	"character/SOUL.md",
	"character/COHERENCE.md",
	"character/CRAFT.md",
	"character/USER.md",
	"character/MEMORY.md",
}

// Bootstrap loads workspace markdown files as system prompt blocks.
// Blocks are cached in memory and only re-read on Reload().
type Bootstrap struct {
	dir           string
	fileOrder     []string
	secretNames   []string // available secret names for {{secret:NAME}} templates
	hasBitwarden  bool     // bitwarden integration is enabled
	cached        []provider.SystemBlock
	cachedNames   []string               // source filename for each cached block (parallel to cached)
	cachedWithSec []provider.SystemBlock // cached blocks with secrets injected
	mu            sync.RWMutex
}

// NewBootstrap creates a Bootstrap that reads files from dir in the given order.
// Performs the initial load from disk.
func NewBootstrap(dir string, fileOrder []string) *Bootstrap {
	if len(fileOrder) == 0 {
		fileOrder = DefaultFileOrder
	}
	b := &Bootstrap{dir: dir, fileOrder: fileOrder}
	b.cached, b.cachedNames = b.loadFromDisk()
	return b
}

// SetSecretNames sets the available secret names to be injected into system blocks.
// Names should be sorted alphabetically. When hasBitwarden is true, a note about
// bitwarden availability is appended to the secrets block.
func (b *Bootstrap) SetSecretNames(names []string, hasBitwarden bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.secretNames = names
	b.hasBitwarden = hasBitwarden
	b.cachedWithSec = nil // invalidate cache so it's regenerated with new secrets
}

// SystemBlocks returns the cached system prompt blocks for the API request,
// including injected secret names if available.
func (b *Bootstrap) SystemBlocks() []provider.SystemBlock {
	b.mu.RLock()
	defer b.mu.RUnlock()

	// Return cached version if we already built it
	if b.cachedWithSec != nil {
		return b.cachedWithSec
	}

	// Build blocks with secrets injected
	blocks := make([]provider.SystemBlock, len(b.cached))
	copy(blocks, b.cached)

	// Inject secrets block if we have secret names or bitwarden
	if len(b.secretNames) > 0 || b.hasBitwarden {
		secretsBlock := buildSecretsBlock(b.secretNames, b.hasBitwarden)
		blocks = append(blocks, secretsBlock)
	}

	return blocks
}

// buildSecretsBlock creates a system block listing available secrets
func buildSecretsBlock(names []string, hasBitwarden bool) provider.SystemBlock {
	var text string
	if len(names) > 0 {
		text = "Available secrets for {{secret:NAME}} templates in http_request headers/body: " + strings.Join(names, ", ")
	}
	if hasBitwarden {
		if text != "" {
			text += "\n\n"
		}
		text += "Bitwarden vault is available. Use bitwarden_search to find items, then bitwarden_unlock to unlock a specific item (requires administrator approval). Once unlocked, reference with {{secret:bw.ITEM_ID}} in http_request. Host validation uses the vault item's URI fields."
	}
	return provider.SystemBlock{
		Type: "text",
		Text: text,
	}
}

// SectionSize is a named system prompt section with its character count.
type SectionSize struct {
	Name  string
	Chars int
}

// SectionSizes returns the name and character count of each loaded workspace file block.
// Only includes files that were actually loaded (non-empty, existing files).
func (b *Bootstrap) SectionSizes() []SectionSize {
	b.mu.RLock()
	defer b.mu.RUnlock()

	sizes := make([]SectionSize, 0, len(b.cached))
	for i, block := range b.cached {
		name := "unknown"
		if i < len(b.cachedNames) {
			name = b.cachedNames[i]
		}
		sizes = append(sizes, SectionSize{Name: name, Chars: utf8.RuneCountInString(block.Text)})
	}
	return sizes
}

// FilePaths returns the absolute paths of the files the system prompt is
// built from, in order, whether or not each exists (#3175: JIT memory never
// offers the agent a note from one of them).
func (b *Bootstrap) FilePaths() []string {
	out := make([]string, 0, len(b.fileOrder))
	for _, name := range b.fileOrder {
		out = append(out, filepath.Join(b.dir, name))
	}
	return out
}

// CharacterText is the workspace files' text, in order and joined by blank
// lines: the system prompt's character files without the secrets block. A
// live voice call's model gets it (#3465 Q3: "All character files").
func (b *Bootstrap) CharacterText() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	parts := make([]string, 0, len(b.cached))
	for _, block := range b.cached {
		parts = append(parts, strings.TrimSpace(block.Text))
	}
	return strings.Join(parts, "\n\n")
}

// Reload re-reads workspace files from disk. Call after compaction or session reset.
func (b *Bootstrap) Reload() {
	blocks, names := b.loadFromDisk()
	b.mu.Lock()
	b.cached = blocks
	b.cachedNames = names
	b.cachedWithSec = nil // invalidate cached blocks with secrets
	b.mu.Unlock()
}

// CheckSizes reports per-file and total system prompt size warnings.
// Returns a list of warning strings (empty if all within thresholds).
// A zero threshold disables that check.
func (b *Bootstrap) CheckSizes(maxFileChars, maxTotalChars int) []string {
	b.mu.RLock()
	blocks := b.cached
	names := b.cachedNames
	b.mu.RUnlock()

	var warnings []string
	total := 0
	for i, block := range blocks {
		size := utf8.RuneCountInString(block.Text)
		total += size
		if maxFileChars > 0 && size > maxFileChars {
			name := "unknown"
			if i < len(names) {
				name = names[i]
			}
			warnings = append(warnings, fmt.Sprintf("system prompt file %s is %d chars (threshold: %d)", name, size, maxFileChars))
		}
	}
	if maxTotalChars > 0 && total > maxTotalChars {
		warnings = append(warnings, fmt.Sprintf("total system prompt is %d chars (threshold: %d)", total, maxTotalChars))
	}
	return warnings
}

// loadFromDisk reads workspace files and builds system blocks.
// Returns blocks alongside a parallel slice of source filenames so callers
// can label each block with the file it came from (missing/empty files are
// skipped in both slices, so indices stay aligned).
func (b *Bootstrap) loadFromDisk() ([]provider.SystemBlock, []string) {
	var blocks []provider.SystemBlock
	var names []string

	for _, name := range b.fileOrder {
		data, err := os.ReadFile(filepath.Join(b.dir, name))
		if err != nil {
			if !os.IsNotExist(err) {
				workspaceLog.Warnf("read %s: %v", name, err)
			}
			continue // skip missing files
		}
		content := string(data)
		if content == "" {
			continue
		}
		blocks = append(blocks, provider.SystemBlock{
			Type: "text",
			Text: content,
		})
		names = append(names, name)
	}

	return blocks, names
}
