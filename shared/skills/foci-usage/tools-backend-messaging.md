<!-- GOLDEN: ships with foci (shared/skills/foci-usage/). Overwritten on restart — edit in the foci repo, not the deployed ~/shared/skills copy. -->

# Backend tools — talking to users and sessions

Per-tool reference for the Claude Code (shell) backend. How `foci_*` shell functions work, and which ones you have, is in **tools-backend.md**. Every tool accepts `-h`/`--help`; read it before first use this session.

### `foci_ask` — ask the user selectable questions
- **Async.** Posts the question(s) and returns immediately; answers arrive later as a new inbound message. **End your turn after calling it** — do not wait.
- JSON-only input (questions object). No 4-question cap (unlike the backend's built-in AskUserQuestion — prefer `foci_ask`).
- Request IDs must be **colon-free** (button payloads are encoded as `<id>:<index>`).
- **Withdraw a posted ask:** `foci_ask --cancel <request_id>` (the id the ask call returned) when the question became moot (answered in chat, premise changed, superseded). It leaves the user's screen, answers already given are discarded, and the tool result is your confirmation (no separate message follows). Already answered, cancelled or expired: the result is `already_ended` with how it ended. Only this session's asks.
- **Multi-select:** `"multiSelect": true` on a question lets the user tick several options (plus typed text) in the foci app; the answer line lists every label. On Telegram/Discord the user can only pick one; the line then says it came from a single-pick client, and unpicked options are not a considered "no".
- **Quiz mode:** mark a question with `quiz` (`correct`: 0-based option indexes, or `answer` for no-options free recall; optional `explanation`) and the client hides the answer until the user reveals it; an option question's answer line ends with a ✅/❌ verdict. See the `quiz` skill.
- Optional grader: `--grader <abs-path>` (must be under a skill dir, your workspace, `/tmp` or `tools.file_allowed_paths`) runs an executable over `{request_id, questions, answers}` (JSON on stdin) and delivers *its* output to you instead of the raw answers. A grader that prints exactly `[[NO_RESPONSE]]` (whitespace ignored) delivers nothing and wakes you for no turn: use it for a grader that only logs. Any other output, empty output included, is delivered. `--grader-args <json-array>` appends argv after request_id; `--grader-timeout-seconds` (default 15); `--grader-on-error fallback|report`.

### `foci_send_to_chat` — send a rich message to your own chat
- Positional `text` (or stdin, or `--text`/`--description`/`--caption`). Markdown supported. With `--file PATH`, stdin is never read for the caption (#3336).
- `--file <path>` attaches a file; `--filename <name>` sets display name; `--send-as document|voice|video|photo|audio|animation`.
- It always sends to **your own** chat (no chat-targeting parameter — the destination derives from your session). To reach a different chat, use `foci_send_to_session`.
- **Don't use it to duplicate a plain reply** on a bot-attached session — your reply text is already delivered. Use it for attachments or piping command output (`… | foci_send_to_chat`).

### `foci_send_to_session` — message another session
- Positional `session_key`: full session key (`scout/c5970082313`, `scout/iresearch`), agent-qualified session name or chat alias (`scout/research`), or bare agent name (`scout` → its default session).
- `--message` (or stdin). `--reply-to caller|session` (default **caller** — the reply comes back to *you*, not the target's user chat; use `session` to surface it to their chat).
- If the target cannot process the message (usage hold, login wait, failed turn, or no activity for 30 minutes), the tool result or a later `[SESSION UNAVAILABLE]` message says so. A held message is still delivered.

### `foci_broadcast` — message every other open session at once
- `foci_broadcast --message "..."` (or stdin). Goes to every chat open in the app, of every agent, except yours. For news every session should act on: "I need the host quiet for 10 min", "done, go ahead", "is anyone handling this CI error?".
- **Arrives at once**, folded into a recipient's running turn. Spawns do not get it: if you receive one that concerns running work, relay it to your own spawns with `foci_spawn_send`.
- **No reply comes back.** The message names your session key; a recipient that needs to answer calls `foci_send_to_session` to you. Receiving one with nothing to do: `[[NO_RESPONSE]]`.

### `foci_close_session` — close this chat
- Closes the app chat you are running in, exactly as if the user closed it: the tab leaves every device, the history stays, and the user's next message in it reopens it.
- Call it only when the conversation is finished with nothing outstanding, or when the user asks. It is fine in the same turn as your final reply (the reply still lands, unread).
- `--mark-read` (flag, default off): also mark the chat read on every device once this turn ends, every message you send this turn included (also ones after the call, e.g. "Closed."), so none shows as unread.
- Only registered when the app platform is configured; on a non-app session it says there is nothing to close.
- Refused in a depth leaf (open or reported): the leaf's chat belongs to the tree. Finish with `foci_depth_report`; the user or the root chat closes it.

### `foci_set_session_alias` — name this conversation
- `--alias TEXT` (required). Sets a short descriptive name for the current chat session, shown in the chat list; keep it under 5 words. You do not need to name chats: foci names unnamed open app chats from the conversation itself (#2962). A name set with this tool stops that automatic naming for the chat.
- **Chat sessions only** — errors on a branch/independent session key.
- **Won't clobber a manual rename:** if the chat already has an alias that wasn't set by this tool, it replies with that name and does not overwrite it.
- `--force` overrides that guard. Use it **only when the user explicitly asks you to rename the chat**. The new name then counts as the user's own, so a later plain call skips it too.
- **Only registered when your backend doesn't auto-name sessions.** Codex generates thread names itself (`TurnResult.ThreadName`) and never gets this tool; Claude Code (ccstream), opencode, and API-loop agents all lack auto-naming and get it.
