package memory

import (
	"fmt"
	"os"
	"time"

	"github.com/fsnotify/fsnotify"
)

// SearchOptions contains optional parameters for memory search.
type SearchOptions struct {
	DateFrom    *time.Time // Only include results from this date onwards (inclusive)
	DateTo      *time.Time // Only include results before this date (exclusive upper bound; typically start of next day)
	ExcludePath string     // Exclude results whose path equals this value (used to filter out the current session's conversation entries)
	// Limit overrides how many results Search returns (0 = the backend's
	// configured limit, ReturnLimit). The shared search (internal/memsearch)
	// over-fetches with it when it filters hits after the search, so the
	// filtered list still fills the normal limit (#3185).
	Limit int
	// Scope, when set, keeps only the hits it names (#3335, JIT memory with
	// a wiki): conversation rows, every file of the Whole sources, and the
	// files of any other source whose path (relative to its source dir)
	// starts with one of PathPrefixes. Nil = every source.
	Scope *SearchScope
}

// SearchScope limits a search to some sources and files (SearchOptions.Scope).
type SearchScope struct {
	Whole        []string // source names searched whole
	PathPrefixes []string // path prefixes searched in every source
}

// Searcher is the interface that memory search backends implement.
// Both FTS5 (Index) and Bleve (BleveIndex) satisfy this interface.
type Searcher interface {
	// Search queries the index with the given query string.
	// sort controls result ordering: "relevance" (default), "newest", or "oldest".
	// opts provides optional filtering parameters (may be nil).
	Search(query, sort string, opts *SearchOptions) ([]Result, error)
}

// ReturnLimiter is a Searcher that reports how many results Search returns
// when SearchOptions.Limit is not set. Both backends implement it.
type ReturnLimiter interface {
	ReturnLimit() int
}

// isRelevanceSort reports whether sort selects relevance order ("" or
// "relevance") rather than a time order. The bleve backend gates its recency
// re-rank (#352) and its phrase boost (#2327) on it; the FTS5 backend
// (index.go) has its own inline copy of the same rule.
func isRelevanceSort(sort string) bool {
	return sort == "" || sort == "relevance"
}

// watchSources adds each existing source directory to the watcher, skipping
// directories that don't exist yet. On any other error the watcher is closed.
func watchSources(watcher *fsnotify.Watcher, sources map[string]SourceConfig) error {
	for _, cfg := range sources {
		if _, err := os.Stat(cfg.Dir); os.IsNotExist(err) {
			continue
		}
		if err := watcher.Add(cfg.Dir); err != nil {
			_ = watcher.Close()
			return fmt.Errorf("watch %s: %w", cfg.Dir, err)
		}
	}
	return nil
}

// addSourceWatches adds each existing source directory to a running watcher
// (a live source change, #3337). Unlike watchSources, a failed add is logged
// and the watcher stays open: the directories it already watches keep
// working. Adding a directory already watched is harmless.
func addSourceWatches(watcher *fsnotify.Watcher, sources map[string]SourceConfig, label string) {
	for name, cfg := range sources {
		if _, err := os.Stat(cfg.Dir); err != nil {
			continue
		}
		if err := watcher.Add(cfg.Dir); err != nil {
			memoryLog.Warnf("%s: watch source %q (%s): %v; its edits are indexed only by a later reindex", label, name, cfg.Dir, err)
		}
	}
}
