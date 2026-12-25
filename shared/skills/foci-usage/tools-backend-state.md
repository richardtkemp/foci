<!-- GOLDEN: ships with foci (shared/skills/foci-usage/). Overwritten on restart — edit in the foci repo, not the deployed ~/shared/skills copy. -->

# Backend tools — todos, reminders and memory search

Per-tool reference for the Claude Code (shell) backend. How `foci_*` shell functions work, and which ones you have, is in **tools-backend.md**. Every tool accepts `-h`/`--help`; read it before first use this session. The stores behind these tools are in **databases.md**.

### `foci_todo` — persistent todo list
- Subcommand-style: `add|list|list-all|search|get|complete|drop|reopen|start|edit|remove`. Aliases: `create` = `add`, `show` = `get`, `done` = `complete`, `update` = `edit`.
- `add --text T [--priority high|medium|low] [--tag TAGS] [--check CMDS --check-due WHEN]`. **`--tag` REPLACES the tags parsed from the text body**, it doesn't append. The `--check*` flags give the todo a scheduled check (for "confirm this later" work; see **tools-backend-checks.md**).
- `list [--status open|started|done|dropped|active|checking|all] [--tag T] [--priority P] [--sort F] [--reverse] [--limit N]`. **Defaults to `--limit 10`** — use `get <id>` or `--limit 100` to see the full backlog.
- `complete|drop <id>` accept `--reason`/`--note`/`--notes` (all map to the close reason); ID forms `<id>` positional, `--id N`, or `--ids 1,2,3`. `reopen <id>` and `start <id>` take no reason.
- `edit <id> --status done|dropped|open|started` runs the verb for that status (`complete`, `drop`, `reopen`, `start`). With `done`/`dropped`, `--reason`/`--note` is the close reason and is required; other edit flags given with it are applied first.
- **Piped output is JSONL:** piped or `$(...)`-captured `list`/`list-all`/`search`/`get` prints one JSON object per item (`id, status, priority, tags[], title, created_at, updated_at, body`; `get` = full body; closed items add `close_reason`/`closed_at`). A capped list ends `{"truncated":true,...}`; no match = empty. `--format jsonl|md` forces either; `--json` = `--format jsonl`.
- **`--truncate N`** (list/search) caps each item's text at N chars; a cut item ends `… [+K chars: get <id>]`. Default 300 unpiped, none when piped; `0` = none.

### `foci_remind` — defer a thought
- `--text T --when SPEC` (aliases: `--message` = `--text`, `--at` = `--when`). SPEC: duration (`2h`, `30m`, `7d`, `2w`), `tomorrow`, a date (`YYYY-MM-DD`), a local date and time (`2026-02-26 09:00` or `2026-02-26T09:00`, in foci's timezone), or an ISO timestamp with a zone.
- A day with no time (`tomorrow`, `YYYY-MM-DD`) is due at 08:00 that day in foci's timezone, or at `tools.remind_default_time` if that is set (global or per agent). Today's date after that time is refused as past: give a time.
- Passive (default): once due, the reminder is added as context to the next message to ANY of your root chats — not at an exact time, and maybe in another chat of yours.
- `--wake`: wakes THIS session at the given time with a message to yourself. Use it ONLY when (a) the reminder must come at a specific time rather than "later", or (b) it must come to this exact session rather than any of your chats.
- `--list` covers the wakes of ALL your chats. Each names the chat it fires in: `this chat`, or another chat by name and session key (`--json`: `this_session`, `session_key`, `session_name`). `--cancel` also cancels another chat's wake. Closing a chat does not cancel its wakes: they still fire in it.
- Each wake in `--list` shows its state — `pending` until its timer fires, then `held` ("fired, held behind background work") while a running subagent or background command delays it, or `fired` ("waiting to run"). A wake in either fired state is NOT cancellable; it WILL run when the work ends.

### `foci_memory_search` — full-text search of memory + conversation history
- Positional `query`, stemmed FTS. Memory files rank above chat history.
- `--sort relevance|newest|oldest`, `--date-from`/`--date-to YYYY-MM-DD`, `--lines N` (context window).
- Direct lookup: `--query "session#rowID"` (e.g. `agent/c123#42`) pulls surrounding messages.
- This reaches **conversation history that grep can't** — prefer it over grepping the memory dir.
