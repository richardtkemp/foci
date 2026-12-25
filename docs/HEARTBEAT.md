# Keepalive & Background Work

The runner tick loop invokes six timer-driven operations, each on a single goroutine per agent with ~30-second ticks:

## Overview

| Operation | Purpose | Trigger | Cost |
|-----------|---------|---------|------|
| **Keepalive** | Cache keepalive | Cache not warmed within interval | Minimal (1 API call) |
| **Background work** | Task execution | User idle + open tasks + `can_run_background` allows | Variable (full agent turn) |
| **Reflection** | Memory capture | Interval elapsed or session end | Variable (agent turn on a branch) |
| **Consolidation** | Curate MEMORY.md from daily files | Configured time of day | Variable (agent turn) |
| **Scheduled reset** | Reset session on a schedule | Configured reset time | Minimal |
| **Ephemeral cleanup** | Reap expired ephemeral sessions | TTL elapsed | Minimal |

Reflection, consolidation, scheduled reset, and ephemeral cleanup are covered in their own sections. Neither keepalive nor background work fires during active conversation.

## Session Index Timestamps

The session index tracks multiple granular timestamps (not a single "last interaction"):

| Timestamp | What bumps it | What it gates |
|-----------|--------------|---------------|
| `last_cache_touch` | Every turn AND mid-turn rounds (NOT memory triggers) | Keepalive interval |
| `last_activity_at` | Turns and mid-turn rounds (NOT memory triggers) | Background `if_active`/`if_inactive` gating |
| `last_user_activity_at` | Interactive turns only — a human message via any platform (Telegram/Discord/app/HTTP). NOT bumped by background/reflection/memory. | Background work trigger, `if_user_active`/`if_user_inactive` webhook gating |
| `last_reflection` | When a reflection ran | Reflection interval |
| `lastBackgroundEnded` (runner, not DB) | Background branch completion | Cooldown before the next background branch can fire |

## Keepalive

The keepalive keeps the prompt cache warm. For Anthropic, the cache TTL is ~1 hour and the default interval is 55 minutes. For OpenAI and DeepSeek models, keepalive is auto-detected by developer name and fires at 95% of the model's prompt cache TTL: 30 minutes for OpenAI GPT-5.6 and later (every ~28m30s), 5 minutes for earlier OpenAI models and DeepSeek (every ~4m45s).

When the keepalive fires, it creates a branch session from the agent's default session. The branch shares the parent's cache prefix, so the API call warms the cache for the next real interaction. The branch runs with `no_compact` (returns immediately if context limit is hit) and does no real work.

**Which session is warmed.** Keepalive is per-agent (one scheduler per agent) and warms exactly **one** session — the agent's resolved default, via `route.Resolver` → `SessionIndex.DefaultSessionKeyForAgentOn`. First match wins:

1. `default_platform`'s `is_default` chat
2. `default_platform`'s most-recently-active registered chat
3. any `is_default` chat (ordered by activity)
4. the most-recently-active **root** session

Every candidate is filtered to `is_root = 1`, so branches, children, facets, and inactive sessions are never targeted. An agent active across many chats therefore only keeps **one** chat's cache warm (the default / most-active); other idle chats' caches expire naturally on the provider's TTL.

**Warming the app's open chats.** Set `[keepalive] warm_open_app_chats = true` (default false, global or per-agent) to instead warm **every chat the Android app currently has open** (its pager tabs). The app reports its open-set to the server via a `conversation.openSet` frame on change (there was also an `open` flag on each `hello` resume point; it only ever seeded a per-connection set nothing read (#1742) and was dropped from the wire in #1737 — the PERSISTED set `conversation.openSet` maintains is what `OpenSessionsForAgent` resolves against, and it is correct while the app is backgrounded, which the live view was not), and keepalive fires one warming branch per open session (deduped, in-flight-filtered). When no chats are open it falls back to the default session. It also warms **every open depth leaf**, whether or not its root chat is open (#3529): a leaf is viewed inside its root, so it is never on the open-chat list, and it went cold an hour after each call. Only a leaf that has not reported counts (`DepthManager.OpenLeaves`). `max_user_idle` limits a leaf too, counted from the later of the user's last message in it and its fan-out, because a task leaf works without the user writing in it. Cost scales with the number of open chats and leaves (N warming calls per interval), so it is opt-in. The flag hot-reloads (#2641): keepalive reads it from the live settings each tick, so a config edit changes which sessions the next tick warms, with no restart.

**When it fires:**
```
if keepalive.enabled
   AND caching available (Anthropic model, or per-model cachingOverride)
   AND the session's endpoint does not set keepalive.enabled = false (#3020)
   AND time_since(last_cache_warm) >= keepalive.interval
   AND no keepalive already running
   AND a default session exists
   AND no turn is in flight on that session
```

**What warms the cache:**
- Any API call on the main session (user message -> response)
- Keepalive branch starting
- Background branch starting

### When keepalive stops: pre-cold compaction

Keepalive stops warming a session in three cases: keepalive is off for the agent, the session's model runs on an endpoint with `keepalive.enabled = false` (#3020), or `max_user_idle` has run out (no human touched the session within that window). The session's cache then goes cold, and the next turn pays a cache write of the whole prefix. The opt-in `[sessions] compaction_precold` (default off) compacts such a session shortly before its cache expires, so that write is smaller. See [CONFIG.md](CONFIG.md#compaction--sessions) for its settings.

It fires only when keepalive will **not** warm the session again before the cache expires. The runner answers that question with keepalive's own per-session rules (`keepaliveWillRewarm`, sharing its helpers with `keepaliveTargets`): keepalive enabled with caching available, the session's endpoint not turning keepalive off, the session among the sessions keepalive warms (the default session, or the open app chats and open depth leaves with `warm_open_app_chats`), and the `max_user_idle` gate still open at the next moment keepalive could fire (`last_cache_touch + interval`, or now if that has passed) and before the cache expires. So:

- keepalive off (for the agent, or by the session's endpoint): pre-cold compaction can fire;
- keepalive on with `max_user_idle = 0` (no limit): it never fires for a session keepalive warms, and config load warns if both are set;
- keepalive on with a limit: it fires only in the last cache lifetime after the limit runs out;
- a session keepalive does not warm (an open app chat while `warm_open_app_chats` is off) can be pre-cold compacted whatever `max_user_idle` is.

Keepalive yields while a pre-cold pass runs, as it does for a quiet-hours compaction.

## Background Work

Background work executes tasks from the todo list while the user is away, gated by the `can_run_background` check so an operator can decide when it's worth spending.

**When it fires:**
```
if background.enabled
   AND time_since(last_user_activity_at) >= background.interval
   AND no background work already running
   AND open todos tagged "background" exist
   AND can_run_background allows (exit 0, or unset)
   AND no active tmux watches (HasActiveWork gate)
```

**`HasActiveWork` gate.** Background work is suppressed when active tmux watches exist. The runner checks `HasActiveWork` before dispatching — if any tmux watch is outstanding (e.g. an autopilot session or a long-running coding agent under observation), background work is skipped for that tick so it doesn't interfere with work already in progress.

**Self-chaining prevention.** Background completion does NOT reset `last_user_activity_at` (a test explicitly asserts this). Instead, the runner tracks a separate `lastBackgroundEnded` timestamp that enforces a cooldown before the next background branch can fire. This prevents background work from self-chaining: after a task completes, the `lastBackgroundEnded` cooldown must elapse (in addition to `background.interval` since `last_user_activity_at`) before the next task can fire.

**Interaction** (`last_user_activity_at`) — bumped only by interactive turns: a human message via any platform (Telegram/Discord/app/HTTP). Background work, reflection, and memory triggers do NOT bump it.

## The `can_run_background` gate

Whether background work should fire is delegated to a user-provided executable, configured as `can_run_background` under `[background]` (global) and `[agents.background]` (per-agent). This lets an operator plug in their own affordability policy — quota checks, time-of-day windows, load checks, whatever.

### How it works

Before each background operation, foci runs the configured executable:

- **Exit 0** → background work is allowed this tick.
- **Any non-zero exit** → skip this tick.
- **Empty/unset** → always allowed.
- **Fails to execute** (missing/not executable) → treated as allowed and logged as a warning, so a broken script never wedges all background work.

The script runs via `procx.Spawn` (the `foci-secrets` group is stripped) with a 10-second timeout, and receives environment variables:

- `FOCI_SESSION_KEY`
- `FOCI_AGENT_ID`
- `FOCI_ENDPOINT`

The real-429 `RateLimitGate` (queue + replay on an API rate-limit response) still gates background work first and is independent of `can_run_background`.

**Continuous re-evaluation:** Once `background.interval` has elapsed, the `can_run_background` check runs every tick (~30s). If it says no at the interval boundary but yes on the next tick, background work fires immediately. We don't wait another full interval.

## Todo Tags

Background work uses the todo system's tag feature. Add tags when creating todos:

```
todo add "Check email" --tag background
todo add "Run linter" --tag background,daily
todo list --tag background
todo list --tag background --status open
```

Tags are stored as comma-separated strings. Filtering uses whole-word matching to prevent partial matches (e.g., "back" won't match "background").

The background work trigger checks: `SELECT COUNT(*) FROM todos WHERE agent_id = ? AND status = 'open' AND (',' || tags || ',' LIKE '%,' || ? || ',%')` — comma-delimited whole-word matching prevents partial matches.

## Config

```toml
[keepalive]
enabled = true
interval = "55m"                    # time since cache last warmed
prompt = "prompts/keepalive.md"     # path to prompt file
warm_open_app_chats = false         # warm every open app chat, not just default
max_user_idle = "96h"               # stop warming sessions idle longer than this
force_in_session = false            # force warming within an existing session

[background]
enabled = true
interval = "5m"                     # time since last user activity
prompt = "prompts/background.md"    # path to prompt file
can_run_background = "check.sh"     # optional gate executable (exit 0 = allowed)
```

### Validation

- **Warning:** `background.interval > keepalive.interval` -- keepalive resets the cache timer before background interval elapses, so background work may never trigger.
- **Warning:** `keepalive.interval > 1h` -- Anthropic cache TTL is ~1 hour; longer interval means cache expires between keepalives, defeating the purpose.
- **Warning:** `compaction_precold = true` with keepalive enabled and `max_user_idle = 0` -- keepalive never lets a session it warms go cold, so pre-cold compaction cannot fire for those sessions.

## Branch Behavior

### Keepalive branches

- **Prompt:** Minimal cache keepalive.
- **Flags:** `no_compact`, `no_reset_hook`
- **Trigger context:** `"keepalive"`
- **Telegram delivery:** None (silent).

### Background branches

- **Prompt:** Tells the agent to check background todos and work on one.
- **Flags:** `no_reset_hook`, `no_compact`
- **Trigger context:** `"background"`
- **Telegram delivery:** None (silent).
- **Cost:** Variable. The `can_run_background` gate can prevent overspend.

### Gating against outstanding background work (#1068/#1070, spec §4)

Reflection, keepalive, and memory passes are **system injects**: for a delegated (CC) agent they route through `EnqueueInjectWait` into the main session's inbox worker, which holds them until no delivering work is active *or pending*. "Pending" covers the whole background-work window — from the moment a turn backgrounds a subagent or `run_in_background` Bash until the resulting autonomous run completes — reported by the backend's `AwaitingAutonomousRun()`. Running an inject during that window would rebind the shared session sink and swallow the autonomous run's output, so the inject waits.

Two exemptions (#2233): **background work never holds a keepalive** — its whole purpose is keeping the prompt cache warm, so a two-hour hold defeats it. At the inbox, `injectHeld` lets only an adopted delivering run park it (never pending work alone, and never by queueing it behind a sibling that pending work holds — it runs past such a sibling the moment it arrives or its own hold clears); at the backend, `Inject.PendingWorkExempt` lets its turn begin while work is pending, though an active turn and the post-run grace still refuse it, and a keepalive so refused is skipped rather than retried (the cache is already warm; a retry would hold the session worker for the whole turn). A skipped keepalive leaves no trace of a turn: no `last_cache_touch` or warmth push, no `lastMessageTime`, no turn-end hooks (#2446; WIRING "Turn entry writes: arrived vs ran"). Its session therefore stays due, so the next tick may try again; a running turn's own round heartbeats move `last_cache_touch` meanwhile. A keepalive never counts as activity either way (`countsAsActivity`) — and an inject that runs **on a branch** is never held, structurally: the branch machinery runs the pass's turn on the branch's own key (`handleDelegatedBranch`'s real-fork and independent arms; the API branch path), so it never enters the parent session's inbox at all — only the in-place paths (RunInPlace and the fork-unavailable fallback) inject on the parent and keep the hold. Everything else (reflection, memory passes in place, foci sends, wakes, webhooks) keeps the hold.

Since #2233 a held inject **parks** on the session inbox's held list instead of blocking the worker: user messages and ask answers on the same session keep running as normal turns while the inject waits. The gate watcher runs one wait per parked inject — each on that inject's OWN hold — and signals on the first completion, so a keepalive parked behind an adopted run (or behind a sibling held by pending work) runs the moment its own hold clears, even while other background work is still outstanding; the release walk runs any entry whose hold has cleared, so same-reason injects keep their arrival order while a keepalive passes a still-held sibling.

Consequence for the schedulers: these fires use the process-lifetime context, not a per-fire timeout, so a fire can block for as long as background work is outstanding. This does **not** wedge the runner — each branch type has its own in-flight flag (`keepaliveRunning`, `reflectionRunning`, …) that simply skips re-firing that type while one is parked, and the other timers keep ticking. The worst case (a completion notification that never arrives) is bounded by the tracker's max-age prune (`[cc_backend].background_task_max_age`, default 2h): once the stale entry is pruned the gate opens and the held inject runs. A manual `/compact` is a user-initiated slash command, not a system inject, so it is never held by this gate.

## Shutdown

Keepalive runners are stopped first during graceful shutdown, before the HTTP server is closed. This prevents new timer-triggered branches from starting while in-flight agent turns complete.

## Package

The implementation lives in `periodic/keepalive.go`:

- `Runner` — manages timer state and tick loop
- `BranchFunc` — callback type; receives branch type, parent session key, prompt, and returns success bool
- `RunnerConfig` — dependency injection struct

`buildBranchFunc()` in `cmd/foci-gw/agent_sessions.go` creates the bridge between the periodic package and main's agent/session infrastructure.

Tests in `keepalive/keepalive_test.go` cover the tick loop and gating behaviour.
