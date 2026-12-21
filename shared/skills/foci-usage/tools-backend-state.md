<!-- GOLDEN: ships with foci (shared/skills/foci-usage/). Overwritten on restart — edit in the foci repo, not the deployed ~/shared/skills copy. -->

# Backend tools — todos, reminders, scheduled checks and memory search

Per-tool reference for the Claude Code (shell) backend. How `foci_*` shell functions work, and which ones you have, is in **tools-backend.md**. Every tool accepts `-h`/`--help`; read it before first use this session. The stores behind these tools are in **databases.md**.

### `foci_todo` — persistent todo list
- Subcommand-style: `add|list|list-all|search|get|complete|drop|reopen|start|edit|remove`. Aliases: `create` = `add`, `show` = `get`, `done` = `complete`, `update` = `edit`.
- `add --text T [--priority high|medium|low] [--tag TAGS]`. **`--tag` REPLACES the tags parsed from the text body**, it doesn't append.
- `list [--status open|started|done|dropped|active|all] [--tag T] [--priority P] [--sort F] [--reverse] [--limit N]`. **Defaults to `--limit 10`** — use `get <id>` or `--limit 100` to see the full backlog.
- `complete|drop <id>` accept `--reason`/`--note`/`--notes` (all map to the close reason); ID forms `<id>` positional, `--id N`, or `--ids 1,2,3`. `reopen <id>` and `start <id>` take no reason.
- `edit <id> --status done|dropped|open|started` runs the verb for that status (`complete`, `drop`, `reopen`, `start`). With `done`/`dropped`, `--reason`/`--note` is the close reason and is required; other edit flags given with it are applied first.
- **Piped output is JSONL:** piped or `$(...)`-captured `list`/`list-all`/`search`/`get` prints one JSON object per item (`id, status, priority, tags[], title, created_at, updated_at, body`; `get` = full body; closed items add `close_reason`/`closed_at`). A capped list ends `{"truncated":true,...}`; no match = empty. `--format jsonl|md` forces either; `--json` = `--format jsonl`.
- **`--truncate N`** (list/search) caps each item's text at N chars; a cut item ends `… [+K chars: get <id>]`. Default 300 unpiped, none when piped; `0` = none.

### `foci_remind` — defer a thought
- `--text T --when SPEC` (aliases: `--message` = `--text`, `--at` = `--when`). SPEC: duration (`2h`, `30m`, `7d`, `2w`), `tomorrow`, a date (`YYYY-MM-DD`), a local date and time (`2026-02-26 09:00` or `2026-02-26T09:00`, in foci's timezone), or an ISO timestamp with a zone.
- Passive (default): once due, the reminder is added as context to the next message to ANY of your root chats — not at an exact time, and maybe in another chat of yours.
- `--wake`: wakes THIS session at the given time with a message to yourself. Use it ONLY when (a) the reminder must come at a specific time rather than "later", or (b) it must come to this exact session rather than any of your chats.
- `--list`: each wake shows its state — `pending` until its timer fires, then `held` ("fired, held behind background work") while a running subagent or background command delays it, or `fired` ("waiting to run"). A wake in either fired state is NOT cancellable; it WILL run when the work ends.

### `foci_check` — scheduled model-free checks (#3504)
For "confirm this later" work, use a check, not a dated todo or a wake: it costs no model turn when everything is fine.
- `foci_check add --title T --due SPEC --why W --commands CMDS [--script PATH] [--todo N] [--timeout 10m]`. `--due` (aliases `--at`, `--when`): a duration (`2h`, `3d`), a local date and time (`2026-12-22 09:00`), a date, or an ISO timestamp. `--why`: the PR, ruling or reason the check confirms. `--commands` (alias `--command`): one bash command per line; for several, `--commands "$(cat <<'EOF' … EOF)"`. Each command gets `--timeout` (default 10m, at most 1h).
- **One check per issue.** Put every test of the issue in one check: every command runs and is reported, whatever the others exit with. Use `--script PATH` (executable, with a `#!` line) only when a few commands are not enough; it should report every failed test, not only the first. Its content is pinned by hash at creation: if it changes, it is NOT run and the check fails.
- **Green** (every command exits 0): the check closes silently, with one log line. With `--todo N`, foci closes that todo, with the commands' output as the close reason.
- **Red** (a command exited non-zero) or **failed** (an error, a timeout, a refusal): foci opens a NEW chat for the check on every app device (`🔴 check: <title> #id` / `⚠️ check failed: <title> #id`). Its first message (`via=check`) is the check, why it exists, its commands and their output (long output: a summary and the saved file). Investigate there and tell the user; they can talk to you there.
- **Permissions:** commands run as you, in your workspace, under your own permission rules. A command a deny rule refuses refuses the whole check. A command no rule allows is put to the user NOW, in this chat; the check runs only once approved (the approval covers exactly that command list). A denied check is removed and you are told. The request never expires: unanswered for 24 h, it moves to your default chat, and again every 24 h. In a depth leaf, `foci_depth_report` is refused while your check's request is in the leaf's chat.
- `foci_check list` shows each check's state (armed / waiting for approval / reporting); `foci_check cancel <id>` removes one that has not run. A check due while foci was down runs at the next start.

### `foci_memory_search` — full-text search of memory + conversation history
- Positional `query`, stemmed FTS. Memory files rank above chat history.
- `--sort relevance|newest|oldest`, `--date-from`/`--date-to YYYY-MM-DD`, `--lines N` (context window).
- Direct lookup: `--query "session#rowID"` (e.g. `agent/c123#42`) pulls surrounding messages.
- This reaches **conversation history that grep can't** — prefer it over grepping the memory dir.
