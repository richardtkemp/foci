package main

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"foci/internal/config"
	"foci/internal/memory"
)

// Live [[memory.sources]] edits (#3337). Dick, 2026-11-11: "anytime we touch
// a config value, we convert it to hot-reloaded". A source edit (global
// [[memory.sources]] or an agent's [[agents.memory.sources]]: add, remove, or
// any key of an entry) re-sources each affected index in place: the index
// indexes the new set, drops the docs of a removed source, and only then
// swaps the set it searches. Memory search and JIT memory read the agent's
// sources through memorySystem.sourcesFor, so they follow the swap.

// liveApplyMemorySourcesAddrs are the addresses a source edit applies at:
// the global section (the app editor's whole-section edit and the CLI's
// memory.sources path give the same address) and the per-agent one
// (KeyPath.LiveApplyAddress drops an element selector and its sub-key).
var liveApplyMemorySourcesAddrs = []string{"memory.sources", "agent.memory.sources"}

// memorySourcesLiveNote is LiveNote's text for a source edit: the applier
// returns at once and each index re-sources in the background.
const memorySourcesLiveNote = "each agent's memory index re-indexes in the background; the log line " +
	"\"memory sources applied live\" (or \"memory sources not applied\") marks each agent"

// registerMemorySourcesLiveApplier wires the source applier to mem.
func registerMemorySourcesLiveApplier(la *liveApply, mem *memorySystem) {
	la.register(liveApplyMemorySourcesAddrs, mem.applySourcesLive)
}

// globalMemorySources is cfg's [[memory.sources]] as the indices name them.
func globalMemorySources(cfg *config.Config) map[string]memory.SourceConfig {
	out := make(map[string]memory.SourceConfig, len(cfg.Memory.Sources))
	for _, src := range cfg.Memory.Sources {
		out[src.Name] = memory.SourceConfig{Dir: src.Dir, Weight: src.Weight, Kind: src.Kind}
	}
	return out
}

// sourcesFor is the set of sources agentID's memory search covers now: its
// own index's (per-agent mode) or the shared one's. nil when it has none.
// The map is never mutated after it is published; callers must not mutate it.
func (m *memorySystem) sourcesFor(agentID string) map[string]memory.SourceConfig {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.perAgent {
		return m.agentSources[agentID]
	}
	return m.globalSources
}

// sourceChange is one index to re-source: the agent it belongs to ("" for
// the shared index) and the sources it gets.
type sourceChange struct {
	agentID string
	sources map[string]memory.SourceConfig
}

// applySourcesLive is the [[memory.sources]] applier. It re-sources the
// indices whose sources change in the background, one at a time (a
// whole-fleet reindex at once stacks every agent's peak memory, see
// reindexStaggerStep). It returns an error for a change the running process
// cannot make (the memory mode is fixed at boot); the changes it can make
// still go ahead.
func (m *memorySystem) applySourcesLive(fresh *config.Config) error {
	if !m.enabled {
		return errors.New("memory search is off in the running process: memory sources take effect after a restart")
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return errMemoryClosed
	}
	var problems []string
	if m.perAgent {
		global := globalMemorySources(fresh)
		for _, acfg := range fresh.Agents {
			_, running := m.agents[acfg.ID]
			_, indexed := m.agentSources[acfg.ID]
			if running && !indexed && len(buildAgentMemorySources(global, acfg.Memory.Sources)) > 0 {
				problems = append(problems, fmt.Sprintf("agent %s had no memory index at start, so its sources take effect after a restart", acfg.ID))
			}
		}
	} else if hasAgentMemoryOverrides(fresh.Agents) {
		problems = append(problems, "the running process uses one shared memory index, so per-agent memory sources take effect after a restart")
	}
	m.sourcesGen++
	gen := m.sourcesGen
	m.backfillWG.Add(1)
	m.mu.Unlock()

	go func() {
		defer m.backfillWG.Done()
		m.resource(gen, fresh)
	}()

	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// resource applies one source edit, unless a later edit has superseded it
// (that one carries the whole file, so it covers this one). Applies are
// serialised by sourcesMu, held for the whole run, and each compares
// against the sources the indices hold when it runs.
func (m *memorySystem) resource(gen uint64, fresh *config.Config) {
	m.sourcesMu.Lock()
	defer m.sourcesMu.Unlock()
	m.mu.RLock()
	stale, closed := gen != m.sourcesGen, m.closed
	m.mu.RUnlock()
	if stale || closed {
		return
	}
	global := globalMemorySources(fresh)
	for _, c := range m.sourceChanges(fresh, global) {
		m.resourceOne(c)
	}
	m.mu.Lock()
	m.globalSources = global // for an agent hot-added later
	m.mu.Unlock()
}

// sourceChanges lists the indices whose sources differ from fresh's: each
// running agent's own index (per-agent mode), or the shared one. An agent
// not running yet builds from the file when it starts.
func (m *memorySystem) sourceChanges(fresh *config.Config, global map[string]memory.SourceConfig) []sourceChange {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var changes []sourceChange
	if !m.perAgent {
		if !maps.Equal(m.globalSources, global) {
			changes = append(changes, sourceChange{sources: global})
		}
		return changes
	}
	for _, acfg := range fresh.Agents {
		cur, indexed := m.agentSources[acfg.ID]
		if !indexed {
			continue // applySourcesLive reported it
		}
		if want := buildAgentMemorySources(global, acfg.Memory.Sources); !maps.Equal(cur, want) {
			changes = append(changes, sourceChange{agentID: acfg.ID, sources: want})
		}
	}
	return changes
}

// resourceOne re-sources one index. On failure the index keeps its old
// sources, and the log says why.
func (m *memorySystem) resourceOne(c sourceChange) {
	who := "shared memory index"
	if c.agentID != "" {
		who = fmt.Sprintf("agent %q", c.agentID)
	}
	m.mu.RLock()
	var fts5Idx *memory.Index
	var bleveIdx *memory.BleveIndex
	var old map[string]memory.SourceConfig
	if c.agentID != "" {
		fts5Idx, bleveIdx, old = m.agentFTS5[c.agentID], m.agentBleve[c.agentID], m.agentSources[c.agentID]
	} else {
		fts5Idx, bleveIdx, old = m.sharedFTS5, m.sharedBleve, m.globalSources
	}
	m.mu.RUnlock()

	if fts5Idx != nil {
		if err := fts5Idx.SetSources(c.sources); err != nil {
			mainLog.Errorf("%s: memory sources not applied (FTS5), the old sources stay: %v", who, err)
			return
		}
	}
	if bleveIdx != nil {
		if err := bleveIdx.SetSources(c.sources); err != nil {
			mainLog.Errorf("%s: memory sources not applied (bleve), the old sources stay: %v", who, err)
			return
		}
	}

	m.mu.Lock()
	if c.agentID != "" {
		if _, ok := m.agentSources[c.agentID]; ok { // not removed meanwhile
			m.agentSources[c.agentID] = c.sources
		}
	}
	m.mu.Unlock()

	added, removed, changed := diffSources(old, c.sources)
	mainLog.Infof("%s: memory sources applied live: %d sources (added %s; removed %s; changed %s)",
		who, len(c.sources), listOrNone(added), listOrNone(removed), listOrNone(changed))
	for _, name := range added {
		mainLog.Infof("%s: memory source %q indexed live from %s", who, name, c.sources[name].Dir)
	}
}

// diffSources names the sources added, removed and changed from old to cur,
// each sorted.
func diffSources(old, cur map[string]memory.SourceConfig) (added, removed, changed []string) {
	for name, src := range cur {
		prev, ok := old[name]
		switch {
		case !ok:
			added = append(added, name)
		case prev != src:
			changed = append(changed, name)
		}
	}
	for name := range old {
		if _, ok := cur[name]; !ok {
			removed = append(removed, name)
		}
	}
	slices.Sort(added)
	slices.Sort(removed)
	slices.Sort(changed)
	return added, removed, changed
}

func listOrNone(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}
