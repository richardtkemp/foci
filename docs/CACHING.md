# Cache Architecture

> **TL;DR** — Anthropic caches the **prefix** of each request. Foci uses two strategies to exploit this:
>
> 1. **Stable system prompt**: character files, config, and skills are assembled in a fixed order at the start of every request. This prefix rarely changes, so it's served from cache at ~90% discount on every turn.
> 2. **Append-only conversation**: new messages are only ever added at the end. Nothing is inserted in the middle, so the cached prefix (system prompt + prior conversation) is never invalidated.
>
> **Benefits**: Cache reads cost 90% less than regular input for all models. A well-cached session uses ~5x less rate limit quota per turn. Branch sessions and forks share the parent's cache automatically.

Foci is designed around Anthropic's prompt cache. Every architectural decision considers cache impact.

## How Anthropic's Cache Works

Anthropic caches the **prefix** of your prompt. If the first N tokens of a request match the first N tokens of a recent request, those tokens are served from cache at ~90% discount. The cache is:

- **Prefix-based**: sessions with identical prompt prefixes share the same cache
- **Prefix-matched**: only contiguous tokens from the start count
- **Time-limited**: 60 minutes TTL, refreshed on each hit
- **Minimum size**: 1,024 tokens (shorter prefixes aren't cached)

This means: **anything that changes the beginning of your prompt busts the entire cache.**

Cache pricing is expressed as multipliers of the model's base input price:

| Operation | Multiplier | vs Regular Input |
|-----------|-----------|-----------------|
| Regular input | 1x | — |
| Cache write (5-min TTL) | 1.25x | 25% surcharge |
| Cache write (1-hour TTL) | 2x | 100% surcharge |
| Cache read | 0.1x | **90% savings** |

These multipliers are the same across all models (Haiku, Sonnet, Opus). The savings on reads (90%) always dwarf the write surcharge — even with 1-hour TTL, a single cache read recoups the write cost.

Foci uses **1-hour TTL** by default (the `2x` write tier). This costs more upfront than the 5-min TTL but keeps the cache alive across idle periods, which matters for long-running agent sessions. A per-model `cache_ttl` override can be set in the model definition (e.g. `cache_ttl = "1h"` or `"5m"`) to tune the cache TTL for individual models.

## What Foci Caches

The system prompt is assembled in a stable order:

```
1. Environment block (agent config, paths, platform info)
2. Character files (SOUL.md, COHERENCE.md, CRAFT.md, USER.md, MEMORY.md)
3. Secrets list (available secret names)
4. Skills list (available skill names + descriptions)
5. ─── end of cached prefix ───
6. Conversation history (messages, tool calls, results)
```

Items 1–4 form the **cached prefix**. They change rarely (character edits, config changes, skill additions). The conversation history grows at the end, which doesn't affect the prefix cache.

## Cache Breakpoints

The number of cache breakpoints depends on the `cache_strategy` config option:

1. **System prompt** (always) — on the last system block. Caches the entire system prompt so it's not re-tokenized each turn. Applied by both strategies.

2. **Conversation history** (`"explicit"` only) — on the second-to-last message. Caches system prompt + all conversation history up to the previous turn. Applied only by the `"explicit"` strategy.

```toml
cache_strategy = "auto"        # default — mark only the last system block
# cache_strategy = "explicit"  # also mark the second-to-last message
```

Breakpoints are added **only to the API request payload**, never persisted to session storage.

## Cache Stability Invariant

**The conversation history sent to the API MUST be a strict append-only extension of the previous request.** New messages must only ever appear at the end — never inserted in the middle.

If any message shifts position (because something was inserted before it), all cached tokens after that point are invalidated.

**Per-session turn lock:** Turns on the same session are serialized — concurrent callers (Telegram messages, async notifications, scheduled wakes, HTTP sends) wait until the current turn completes. Each turn loads the full session history, processes, and saves — guaranteeing strict append-only ordering.

Different sessions run concurrently — the lock is per-session, not global. Branch sessions and parent sessions have different keys and do not block each other.

## Design Decisions That Preserve Cache

### Message metadata injection
Time, cost, token breakdown — all injected into each user message, not the system prompt. Dynamic values go on messages because they're past the cache breakpoint.

### Message transforms
Regex transforms on inbound messages happen inside user messages, not by modifying the system prompt.

### Compaction
When conversation history is compressed, only the conversation portion changes. The system prompt prefix is untouched — the cache survives compaction.

### Character file stability
Character files are loaded into memory at startup and rebuilt from disk only on compaction or restart. Editing a character file doesn't immediately bust the cache — changes take effect at the next natural reload point.

On a Claude Code session, a restart is not a reload point. foci rebuilds the prompt at each start and sends it, but CC keeps the prompt it recorded on the conversation's first request and reuses that record on every resume until a compaction (probed on CC 2.1.314, #2908). So a resumed session gets changed character files, skills, the environment block or the daily digest at its next compaction, and a new session gets them at once. This protects the cache across a restart and is the wanted behaviour (Dick, 2026-11-07).

### Session branching (cache sharing)
Branch sessions copy the parent's system prompt + message history at a point in time. Because the prefix is byte-identical, the API hits cache (read pricing) instead of re-tokenizing (write pricing).

For a delegated backend fork, "the parent's system prompt" means the prompt the parent's CC **process** launched with, not one rebuilt from disk: CC's transcript holds only messages, so foci must hand the fork its prompt, and every other session start rebuilds it (#828). `ForkBackendBranch` therefore calls `DelegatedManager.InheritParentPrompt`, and the branch's launch uses the parent process's `managedBackend.systemPrompt` byte for byte. Without that, any prompt input edited after the parent launched (a reflection rewriting one skill description was enough) left the fork sharing nothing past the tools block, and each hourly keepalive fork rewrote the whole conversation — measured at −$124 over 3 days for clutch (#2051; `clutch/tools/keepalive-roi` measures it). With no live parent process there is nothing to inherit and the fork rebuilds, which matches what the parent's own next turn will do.

The cache is also per model. A chat therefore keeps the exact model it ran on across a restart, and a fork takes its parent's, although the configured name (`opus`) may mean a newer model by then: a chat of 142,466 tokens that resumed on the newer model rewrote all of them ($1.09, 2026-12-22). It moves at its next compaction, which rewrites the history anyway (#3508, WIRING.md "Conversation model").

A fork only ever **refreshes** the cache entry the parent's last turn wrote — it writes none a later fork or the parent can reuse — so everything a fork adds after the parent's history must stay within the API's ~20-content-block look-back. `forkTranscript` closes every background agent and background shell still open in the parent with a synthetic `[fork boundary]` task-notification block, and puts all of them in ONE user message: with one message per task, 21+ open tasks put the parent's entry out of reach and every fork missed (#2051, #2086). It must also count a task as resolved when CC stored the completion as a `queued_command` attachment (its mid-turn form), or a busy session accumulates one closure per delegate ever dispatched (55 in one clutch session, #2051).

Because a fork cannot re-create the parent's entry, a fork that MISSES it (first cache read below the parent's last call's read) does not count as warming the parent (`recordCacheEvidence`, #2929): the parent's `last_cache_touch` keeps its old value, so keepalive stops forking it once that ages past the TTL, instead of paying a full-context write every interval for nothing. On 2026-11-07 three roots (two clutch, one polaris) lost their entries inside the 1h TTL (their loss windows overlap only at 09:07–09:15) although the forks' prefixes were byte-identical to the parents' (same CC `shapeHash`, same message-blob hashes, same foci prompt hash); clutch's main conversation then paid about $3 a fork every hour until a real turn.

### Per-platform prompt variance
The environment block's `## Platform` and `## Visibility` sections are keyed to the session's messaging platform, so sessions of the same agent on *different* platforms (e.g. main chat on Telegram, a conversation on the app) have different system prompts and therefore separate cache prefixes — each pays its own cache write. This is a deliberate trade-off for platform-correct guidance. Within one platform, prompts stay shared: the platform is resolved from the durable chat claim (`SessionIndex.PlatformForSession` → `PlatformForChat`), not from live connection routing, so a branch key (which carries the parent's chat ID) always resolves to the parent's platform and the branch/facet sharing described above is preserved. Chat-less named sessions have no `## Platform` section at all.

### Facet forking
Forked sessions share the parent's system prompt prefix. Since the prefix is identical, the fork benefits from the existing cache immediately.

### Tool result guard
Oversized tool results are truncated *before* entering the conversation. Keeping conversations smaller means more of the total prompt benefits from caching.

### Keepalive
When idle, a lightweight branch session fires to keep the cache prefix warm — just ensures the cache TTL doesn't expire during quiet periods.

## What Busts the Cache

| Action | Impact | Cost |
|--------|--------|------|
| Model switch | Full rebuild | ~$2.50 eq |
| Service restart | New session, new cache | ~$2.50 eq |
| Character file edit | No immediate impact; applies at next compaction (a restart does not refresh a resumed Claude Code session) | Deferred |
| Adding/removing skills | System prompt changes at next compaction (same) | Deferred |

### Cache bust alerts

The ledger cache watch (`internal/delegator/accounting/cachewatch.go`, #2933) checks every booked model call, API and delegated backends alike. When a call reads less of the prompt cache than its request should have, foci posts an alert to the session's chat, else to the nearest visible chat up the session's family tree, else to the agent's default chat. It names the tokens read, expected and rewritten, the rewrite's cost and the likely cause. This is a plain notification, not an agent turn — zero tokens spent. A cache that expired after its time-to-live is logged, not alerted.

```toml
[notify]
cache_bust_notify = true           # default; set false to stop the chat alerts (hot-applied)
```

The older `[debug] cache_bust_detect` (an API-loop-only check) was removed in #3110.

## Monitoring

Check cache efficiency:

```
/cache          — last 5 API calls with cache breakdown
/cost           — cumulative cost
```

The `prev_tokens` in message metadata shows: `in` (new input), `out` (output), `cR` (cache read — the good number), `cW` (cache write — first-time cost).

High `cR` relative to `in` means the cache is working. A sudden spike in `cW` with low `cR` means something busted the cache.

**Verify in `api.jsonl`:** `cache_read > 0` on the second message in a session means caching is working.

## Rate Limit Implications

Cache efficiency directly affects rate limit quota. Cached tokens cost ~10% of uncached tokens against the rate limit. A well-cached session uses ~5x less quota per turn than an uncached one. This is why cache preservation isn't just about cost — it's about how long the agent can exist and work before hitting rate limits.
