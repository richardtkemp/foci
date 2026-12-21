<!-- GOLDEN: ships with foci (shared/skills/foci-usage/). Overwritten on restart — edit in the foci repo, not the deployed ~/shared/skills copy. -->

# Databases & persistent state

foci keeps state in SQLite. Your tools (`foci_todo`, `foci_remind`, `foci_memory_search`) are the front door; query the files directly only when a tool cannot do it.

## Two scopes

- **Global** (`~/data/` by default, configurable via `data_dir`): shared across all agents.
- **Per-agent** (`<workspace>/.data/`): one set per agent.

## Global (`~/data/`)

| Database | Table(s) | Contents |
|----------|----------|----------|
| `api.db` | `api_calls`, `call_tokens`, `turns`, `backend_reports`; views `call_costs`, `turn_costs`, `daily_costs`, `session_costs` | The cost ledger: every model API call, its token counts by class, and its turn. Read cost from the views (list-price equivalent, priced as of each call's billing time). The basis for "where did the mana go". |
| `state.db` | `session_index`, `agent_metadata`, `chat_metadata`, `session_metadata`, `system_state` | Unified runtime state: session lifecycle, per-agent/chat/session metadata. |
| `sessions/` | (JSONL files, not a DB) | Per-session conversation history: `~/data/sessions/<AGENT_ID>/<TYPE_ID>/root.jsonl` (`<TYPE_ID>` is `c<CHAT_ID>` or `i<name>`) — session keys are stable identities with no version-timestamp segment; compaction/reset archive the file in place (`root.<STAMP>.jsonl`) rather than minting a new path. |

## Per-agent (`<workspace>/.data/`)

| Database | Table(s) | Contents |
|----------|----------|----------|
| `conversation.db` | `messages` | Telegram/Discord send/receive log (NOT the session history — that's the JSONL store). |
| `todo.db` | `todos` | Todo items (`foci_todo`). One content column, `text` — there is NO title or body column. A todo's scheduled check lives in the same row, in the `check_*` columns (`check_state`: `approval`/`scheduled` hide the todo; `green`/`red`/`failed`/`denied`/`cancelled` after; `check_due_at`, `check_commands` JSON, `check_script` + `check_script_hash`, approval and report fields). |
| `tasklist.db` | `tasks` | Task-list items (the Task* tools). |
| `scratchpad.db` | `scratchpad` | Working notes. |
| `reminders.db` | `reminders` | Scheduled reminders (`foci_remind`). |
| `tool_details.db` | `tool_call_details` | Tool-call display data for inline buttons. |
| `memory.db` | `memory_fts`, `memory_meta` | FTS5 full-text index over your memory sources (powers `foci_memory_search`). |
| `search.bleve/` | — | Bleve search index (alternative search backend). |

**A tool's flag list is not its schema.** `foci_todo add` takes `--title` and `--body`, but neither
is a field: the shell function composes them into the single `text` column (`--title` is prepended
as a bold first line). So "change the title" means rewriting the first line of a text blob, not
updating a column. Check the table above before proposing or attempting any field-level edit.

## Memory: files are the source of truth

The databases above are indexes and logs; your **durable memory is files**:

- `character/MEMORY.md` — curated long-term memory, part of the system prompt.
- `memory/YYYY-MM-DD.md` — daily logs; raw session notes. Indexed into `memory.db` for `foci_memory_search`.
- Memory **sources** (which dirs are indexed, and their search weights) are set per-agent in config (`memory.sources`); a reflection pass writes to the daily file, and consolidation curates `MEMORY.md` from the dailies.

For deeper debugging — schemas, cost analysis, session tracing — see the `foci-debugging` skill.