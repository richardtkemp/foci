<!-- GOLDEN: ships with foci (shared/skills/foci-usage/). Overwritten on restart — edit in the foci repo, not the deployed ~/shared/skills copy. -->

# Backend tools — spawns

Per-tool reference for the Claude Code (shell) backend. How `foci_*` shell functions work is in **tools-backend.md**. Every tool accepts `-h`/`--help`; read it before first use this session.

### `foci_spawn` (CC's `Agent` tool is removed)
- `foci_spawn` is the only way to start a sub-agent. No Claude Code session has the `Agent` (old name `Task`) tool (#2934): foci launches CC without it. For parallel work, start several `--background` spawns.
- `foci_spawn "<task>" --name <name>` runs a sub-call. `--name` is required, unique in this session (`all` is reserved; a run of spaces, a tab or a line break inside it is refused). The user sees the spawn by this name; `[SPAWN RESULT]` and `foci_spawn_status` show it, and the other spawn tools take it in place of the id.
- The default mode is `character`: your full system prompt, tools and permission rules, but not this conversation. So the task text must carry everything it needs (ticket id, file paths, what done means).
- It returns its result directly. With `--background` it runs in its own background session, returns at once with a spawn id, and you keep taking messages. A background spawn's result arrives ONCE as a `[SPAWN RESULT]` message; nothing else wakes you.
- A foreground spawn (no `--background`) blocks you until it returns, so you cannot talk to the user meanwhile. Keep a session the user talks to interactive: use the foreground only for a short task or a special case, or when you are yourself in the background.
- Nesting: a foreground spawn cannot start a spawn of any kind (#3081), so give a task that needs one to a background spawn. A background spawn (character or clone) can start any mode, a clone included, up to `[tools] max_spawn_depth` (default 2: your spawn's spawn is the last level).
- `--context clone` forks this session (a copy of your whole conversation, far more expensive). Use it only when the task needs so much of the conversation that you could not write it into a prompt. `--context raw` (Claude Code only) is just your prompt; `--context explore` is read-only research.
- `--model` is passed to your backend as written. Spawns have no run-time limit or `--timeout` flag. Stop them with `foci_spawn_stop`; a direct spawn also ends if its caller goes away. Model requests keep their normal idle limits.
- `--agent <id>` runs AS another agent: its character, tools, workspace, permission rules, backend and model. The result comes back to you; nothing reaches that agent's chats. It implies character mode (do not pass `--context`); `--background` works. Its `send_to_chat` lands in YOUR chat; it cannot `send_to_session` or `remind`.
- Every spawn first checks the plan allowance of the backend it runs on (the target's, with `--agent`). With less than `[tools] spawn_reserve_percent` (default 10%) left in the 5-hour or weekly window it is refused, naming the window, what is left and when it resets. `--use-reserve` runs it anyway. A backend with no usage data runs unchecked.
- A clone's permission prompts reach the user headed `🐣 From spawn <id>: <name>` and never block your own turn. A character spawn's prompts are decided by the auto-approve rules, never asked. In auto mode nobody is asked. `/stop` stops your spawns too.
- In a depth leaf `foci_spawn` is the only way to start subagent or background work (#2625): Monitor, Workflow and background shells are refused (a timed-out foreground command is still backgrounded, not killed). A leaf may report while its spawns run: their results pass up the tree. To wait on a plain command, use `foci_shell_job`.

### `foci_shell_job --name <name> [--timeout 2h] '<command>'` (depth leaves only)
- Runs a command in the background in foci, with no model (#3286), e.g. watch CI, then merge. Timeout default 1h, max 4h. It takes no spawn slot.
- Your auto-approve rules judge it: an allowed command starts at once, any other asks the user in the app (the call returns at once). A detaching command (`&`, `nohup`, `setsid --fork`, `disown`) or a deny-rule match is refused.
- Other tools treat it as a spawn: `foci_spawn_status` lists it (`shell`), `foci_spawn_stop` kills it, `foci_spawn_send` refuses it. Its `[SPAWN RESULT]` has the exit status and the output tail (the full output's file when long), and passes up the tree if you have reported. A foci restart ends it: reported lost, never re-run.

### `foci_spawn_send --id <name|spawn-id> "<message>"`
- Tell a spawn more. A running spawn gets it folded into its current turn. A finished one resumes on its branch with its earlier context and reports a new `[SPAWN RESULT]`. A finished spawn is kept 1 h after it ends (at most 200 per session); after that, or once its cache is cold, start a new one; the error says which.
- The spawn sees your message, and its first prompt, after a first line foci adds: `[MESSAGE FROM YOUR PARENT AGENT: <your agent id>]` (#3357).

### `foci_spawn_status [<name|spawn-id>] [--last N]`
- With no id: the list of running and recently finished spawns of every mode, with their names (a direct spawn is listed while it runs too) and any the 1 h limit dropped. With a name or id: its state and its last N activity entries (what it was told, its text, its tool calls).

### `foci_send_to_spawner <message>` (or piped stdin)
- Inside a spawn: message the session that spawned you while you run.
- From a background spawn it arrives now; your spawner answers with `foci_spawn_send`.
- From a spawn your spawner waits on, it is kept and heads your result, because your spawner cannot read anything until you finish.
- A raw or explore spawn on Claude Code has no shell, so it cannot call this.

### `foci_spawn_stop <name|spawn-id|all>`
- Stop a running spawn of any mode. A background one reports `[SPAWN RESULT]` as stopped; a direct one ends its call as stopped. Its process ends at once: no tool call runs after the stop, and messages it had not read yet are dropped. Stopping it again acts again; `foci_spawn_send` refuses it until it has ended.
- A direct spawn is also stopped when its call ends without its result (the `foci_spawn` process is killed, or its Bash call is stopped).
