<!-- GOLDEN: ships with foci (shared/skills/foci-usage/). Overwritten on restart — edit in the foci repo, not the deployed ~/shared/skills copy. -->

# Backend tools — spawns

Per-tool reference for the Claude Code (shell) backend. How `foci_*` shell functions work is in **tools-backend.md**. Every tool accepts `-h`/`--help`; read it before first use this session.

### `foci_spawn` (CC's `Agent` tool is removed)
- No Claude Code session has the `Agent` (old name `Task`) tool (#2934): `foci_spawn` is the only way to start a sub-agent. For parallel work, start several `--background` spawns.
- `foci_spawn "<task>" --name <name>` runs a sub-call. `--name` is required, unique in this session (`all` is reserved; a run of spaces, a tab or a line break inside it is refused). The user sees the spawn by this name; `[SPAWN RESULT]` and `foci_spawn_status` show it, and the other spawn tools take it in place of the id.
- The default mode is `character`: your full system prompt, tools and permission rules, but not this conversation. The task text must carry all it needs (ticket id, paths, what done means).
- It returns its result directly. With `--background` it returns at once with a spawn id and you keep taking messages; its result arrives ONCE as a `[SPAWN RESULT]` message, and nothing else wakes you.
- A foreground spawn blocks you until it returns, so you cannot talk to the user meanwhile: use it only for a short task, or when you are yourself in the background.
- Nesting: a foreground spawn cannot start any spawn (#3081). A background spawn (character or clone) can start any mode, a clone included, up to `[tools] max_spawn_depth` (default 2: your spawn's spawn is the last level).
- `--context clone` forks this session (your whole conversation, far more expensive): use it only when the task needs more of it than a prompt could carry. `--context raw` (Claude Code only) is just your prompt; `--context explore` is read-only research.
- `--model` is passed to your backend as written. Spawns have no run-time limit or `--timeout` flag (model requests keep their idle limits).
- `--agent <id>` runs AS another agent: its character, tools, workspace, permission rules, backend and model. Its result comes to you, not to that agent's chats. It implies character mode (no `--context`); `--background` works. Its `send_to_chat` lands in YOUR chat; it cannot `send_to_session` or `remind`.
- Every spawn checks the plan allowance of its backend (the target's, with `--agent`): with less than `[tools] spawn_reserve_percent` (default 10%) left in the 5-hour or weekly window it is refused (the error names the window, what is left and the reset). `--use-reserve` overrides. A backend with no usage data runs unchecked.
- A clone's permission prompts reach the user headed `🐣 From spawn <id>: <name>`, never blocking your turn. A character spawn's are decided by the auto-approve rules; in auto mode nobody is asked. `/stop` stops your spawns too.
- In a depth leaf `foci_spawn` is the only way to start subagent or background work (#2625): Monitor, Workflow and background shells are refused (a timed-out foreground command is still backgrounded, not killed). A leaf may report while its spawns run: their results pass up the tree. To wait on a plain command, use `foci_shell_job`.

### `foci_shell_job --name <name> [--timeout 2h] '<command>'` (background spawns and depth leaves only)
- Runs a command in the background in foci, no model (#3286), e.g. watch CI, then merge. Timeout default 1h, max 4h. It takes no spawn slot.
- In a background spawn, use it for a command that must outlive you: a stop ends every process you started (your background shells included), not a shell job (#3401). A foreground spawn cannot use it (#3081). For a short command whose output you need now, run it in the foreground.
- Your auto-approve rules judge it: an allowed command starts at once, any other asks the user in the app (the call returns at once). Unanswered within `--timeout`, the request is withdrawn and the job ends as timed out, never run; once approved, the run gets the whole timeout again. A detaching command (`&`, `nohup`, `setsid --fork`, `disown`) or a deny-rule match is refused.
- Other tools treat it as a spawn: `foci_spawn_status` lists it (`shell`), `foci_spawn_stop` kills it, `foci_spawn_send` refuses it. Its `[SPAWN RESULT]` has the exit status and the output tail (the full output's file when long). It comes to you while you run; if your run has ended, it resumes you with it, and your new answer goes to your spawner; if you were stopped, it goes to your spawner; from a depth leaf that has reported, it passes up the tree. A foci restart ends it: reported lost, never re-run.
- Once your run ends or you are stopped, a job of yours that still runs passes to your spawner, as a depth leaf's spawns pass up (#3401): its `foci_spawn_status` lists it (`from your spawn <name>`), its `foci_spawn_stop` and `/stop` stop it, and the app shows it in its chat. It stays there if you are resumed. Where its result goes does not change.

### `foci_spawn_send --id <name|spawn-id> "<message>"`
- Tell a spawn more. A running spawn folds it into its current turn; a finished one resumes on its branch with its earlier context and reports a new `[SPAWN RESULT]`. A finished spawn is kept 1 h after it ends (at most 200 per session); after that, or once its cache is cold, start a new one; the error says which.
- The spawn sees your message, and its first prompt, after a first line foci adds: `[MESSAGE FROM YOUR PARENT AGENT: <your agent id>]` (#3357).

### `foci_spawn_status [<name|spawn-id>] [--last N]`
- With no id: the running and recently finished spawns of every mode, by name (direct ones while they run), and any the 1 h limit dropped. With a name or id: its state and its last N activity entries (what it was told, its text, its tool calls).

### `foci_send_to_spawner <message>` (or piped stdin)
- Inside a spawn: message the session that spawned you while you run. From a background spawn it arrives now; your spawner answers with `foci_spawn_send`.
- From a spawn your spawner waits on, it heads your result (your spawner reads nothing until you finish).
- A raw or explore spawn on Claude Code has no shell, so it cannot call this.

### `foci_spawn_stop` and `foci_spawn_kill` `<name|spawn-id|all>`
- `foci_spawn_stop` is gentle: it drops the messages waiting for the spawn and interrupts it until idle, then ends it. A message it already queued can still run a tool call first. A background spawn reports `[SPAWN RESULT]` stopped, a direct one's call ends stopped; `foci_spawn_send` refuses it meanwhile.
- `foci_spawn_kill` ends its process at once and drops unread messages: for a spawn that must make no further tool call, or still runs after a stop. A second stop (or `/stop`) of a spawn still being stopped kills it too.
- Both end every process the spawn started: its background shells, what they run, and their children (Claude Code spawns; #3401). The output names them, and `foci_spawn_status <name>` lists what was ended. Gentle and kill differ only in whether the spawn may finish its current step. A spawn's `foci_shell_job` runs in foci, not in the spawn, and is not ended this way: it is how a spawn leaves a command running after it. It passes to you once the spawn has ended: `foci_spawn_stop <job name>` stops it. A process that left the spawn's process tree first (`nohup x &` in a shell that then exits, a daemon) is not found.
- A direct spawn also stops if its call ends without its result.
