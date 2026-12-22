<!-- GOLDEN: ships with foci (shared/skills/foci-usage/). Overwritten on restart — edit in the foci repo, not the deployed ~/shared/skills copy. -->

# Backend tools — todos (with their scheduled checks), reminders and memory search

Per-tool reference for the Claude Code (shell) backend. How `foci_*` shell functions work, and which ones you have, is in **tools-backend.md**. Every tool accepts `-h`/`--help`; read it before first use this session. The stores behind these tools are in **databases.md**.

### `foci_todo` — persistent todo list
- Subcommand-style: `add|list|list-all|search|get|complete|drop|reopen|start|edit|remove`. Aliases: `create` = `add`, `show` = `get`, `done` = `complete`, `update` = `edit`.
- `add --text T [--priority high|medium|low] [--tag TAGS] [--check CMDS --check-due WHEN]`. **`--tag` REPLACES the tags parsed from the text body**, it doesn't append. The `--check*` flags give the todo a scheduled check (see **Todo checks** below).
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
- `--list`: each wake shows its state — `pending` until its timer fires, then `held` ("fired, held behind background work") while a running subagent or background command delays it, or `fired` ("waiting to run"). A wake in either fired state is NOT cancellable; it WILL run when the work ends.

### Todo checks — "confirm this later" with no model (#3505)
A todo can carry a **scheduled check**: shell commands foci runs at a set time with no model. For "confirm this later" work, give the todo a check instead of leaving it dated or setting a wake: it costs no model turn when everything is fine.
- **Create:** `foci_todo add "<title>" --text "<why: the PR, ruling or reason>" --check CMDS --check-due WHEN [--check-script PATH] [--check-timeout 10m]`. On an existing todo: `foci_todo edit <id> --check CMDS --check-due WHEN`. `--check-due`: a duration (`2h`, `3d`), a local date and time (`2026-12-22 09:00`), a date, or an ISO timestamp. `--check`: one bash command per line; for several, `--check "$(cat <<'EOF' … EOF)"`. Each command gets `--check-timeout` (default 10m, at most 1h). The todo's text is the "why": the report quotes it.
- **One check per issue.** Put every test of the issue in one check: every command runs and is reported, whatever the others exit with. Use `--check-script PATH` (executable, with a `#!` line) only when a few commands are not enough; it should report every failed test, not only the first. Its content is pinned by hash when set: if it changes, it is NOT run and the check fails.
- **Until it runs, the todo is hidden** from `list` (active, open, started), the open count in `[state]`, and triage. `list --status checking` shows the hidden ones, soonest due first; `list-all`, `search` and `get` show them with a badge (`🩺 check due …`, or `awaiting the user's approval`). `get <id>` shows the whole check.
- **Green** (every command exits 0): the todo closes itself (done), with the commands' output as its close reason, and one log line. Nothing reaches the user. A todo made only to hold a check is thus self-closing.
- **Red** (a command exited non-zero) or **failed** (an error, a timeout, a refusal): the todo is back in your open list (badge `🔴 check red …` / `⚠️ check failed …`), and foci opens a NEW chat for it on every app device (`🔴 check: <title> #<id>` / `⚠️ check failed: <title> #<id>`). Its first message (`via=check`) is the todo, its commands and their output (long output: a summary and the saved file). Investigate there and tell the user; they can talk to you there. To run the same check again later: `foci_todo edit <id> --check-due WHEN`.
- **Permissions:** commands run as you, in your workspace, under your own permission rules. A command a deny rule refuses refuses the check (on add, the todo is not added). A command no rule allows is put to the user NOW, in this chat; the check runs only once approved. The approval covers exactly that command list and script content: changing `--check` or `--check-script` asks again; changing `--check-due`, `--check-timeout` or the todo's text, title, priority or tags does not. A denied check does not run, you are told, and the todo is back in your list. The request never expires: unanswered for 24 h, it moves to your default chat, and again every 24 h. In a depth leaf, `foci_depth_report` is refused while your check's request is in the leaf's chat.
- **Change or remove:** `edit <id>` with any of the check flags changes just that part. `edit <id> --check-cancel` removes the check (the todo shows again). Completing, dropping or removing the todo cancels a check that has not run. A check due while foci was down runs at the next start.

### `foci_memory_search` — full-text search of memory + conversation history
- Positional `query`, stemmed FTS. Memory files rank above chat history.
- `--sort relevance|newest|oldest`, `--date-from`/`--date-to YYYY-MM-DD`, `--lines N` (context window).
- Direct lookup: `--query "session#rowID"` (e.g. `agent/c123#42`) pulls surrounding messages.
- This reaches **conversation history that grep can't** — prefer it over grepping the memory dir.
