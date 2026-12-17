<!-- GOLDEN: ships with foci (shared/skills/foci-usage/). Overwritten on restart — edit in the foci repo, not the deployed ~/shared/skills copy. -->

# Backend tools — spawns

Claude Code (shell) backend. How `foci_*` functions work: **tools-backend.md**. Read a tool's `--help` before first use this session.

### `foci_spawn` (CC's `Agent` tool is removed)
- No Claude Code session has `Agent`/`Task` (#2934): `foci_spawn` is the only sub-agent. For parallel work, start several `--background` spawns.
- `foci_spawn "<task>" --name <name>` runs a sub-call. `--name` is required and unique in this session (`all` reserved; no tab, line break or run of spaces). The user sees it, and every spawn tool takes it in place of the id.
- Default mode `character`: your system prompt, tools and permission rules, not this conversation. The task must carry all it needs (ticket id, paths, what done means).
- It returns its result directly. `--background` returns a spawn id at once; the result arrives ONCE as `[SPAWN RESULT]`, and nothing else wakes you.
- A foreground spawn blocks you (no talking to the user): only for a short task, or when you are in the background.
- Nesting: a foreground spawn cannot spawn (#3081); a background one can start any mode up to `[tools] max_spawn_depth` (default 2: your spawn's spawn is the last level).
- `--context clone` forks this whole conversation (far more expensive): only when a prompt cannot carry what the task needs. `--context raw` (Claude Code only) is just your prompt; `--context explore` is read-only research.
- `--model` passes to your backend as written. No run-time limit or `--timeout` (requests keep idle limits).
- `--agent <id>` runs AS another agent (its character, tools, workspace, rules, backend, model); the result comes to you. Character mode only; `--background` works. Its `send_to_chat` lands in YOUR chat; it cannot `send_to_session` or `remind`.
- Refused when its backend's plan (the target's, with `--agent`) has under `[tools] spawn_reserve_percent` (default 10%) left in the 5-hour or weekly window (error names window and reset). `--use-reserve` overrides; no usage data = unchecked.
- A clone's permission prompts reach the user headed `🐣 From spawn <id>: <name>`, never blocking you; a character spawn's follow the auto-approve rules (auto mode: nobody is asked). `/stop` stops your spawns too.
- In a depth leaf only `foci_spawn` starts subagent or background work (#2625): Monitor, Workflow and background shells are refused (a timed-out foreground command still backgrounds). A leaf may report while its spawns run (results pass up). To wait on a command: `foci_shell_job`.

### `foci_shell_job --name <name> [--timeout 2h] '<command>'` (background spawns and depth leaves only)
- Runs a command in the background in foci, no model (#3286), e.g. watch CI, then merge. Timeout default 1h, max 4h; no spawn slot. A foreground spawn cannot use it (#3081).
- Use it for a command that must outlive you: a stop ends every process you started, not a shell job (#3401). For output you need now, run in the foreground.
- Auto-approve rules judge it: an allowed command starts at once, any other asks the user in the app (the call returns at once); unanswered by `--timeout`, it ends timed out, never run; approved, the run gets the full timeout. A detaching command (`&`, `nohup`, `setsid --fork`, `disown`) or a deny-rule match is refused.
- It acts as a spawn: `foci_spawn_status` lists it (`shell`), `foci_spawn_stop` kills it, `foci_spawn_send` refuses it. `[SPAWN RESULT]` holds exit status and output tail (file path when long). A foci restart ends it: reported lost, never re-run.
- Result routing: to you while you run; if your run ended, it resumes you (your answer goes to your spawner); if you were stopped, to your spawner; from a reported depth leaf, up the tree.
- When your run ends or is stopped, a running job passes to your spawner (#3401): listed in its `foci_spawn_status` (`from your spawn <name>`), stopped by its `foci_spawn_stop` or `/stop`, shown in its app chat; it stays there if you resume.

### `foci_spawn_send --id <name|spawn-id> "<message>"`
- A running spawn folds it into its turn; a finished one resumes with its context and reports a new `[SPAWN RESULT]`. Finished spawns are kept 1 h (max 200 per session); after that, or with a cold cache, start a new one (the error says which).
- The spawn sees your message, and its first prompt, after a first line foci adds: `[MESSAGE FROM YOUR PARENT AGENT: <your agent id>]` (#3357).

### `foci_spawn_status [<name|spawn-id>] [--last N]`
- No id: running and recently finished spawns of every mode (direct ones while running), and any the 1 h limit dropped. With an id: its state and last N activity entries.

### `foci_send_to_spawner <message>` (or piped stdin)
- Inside a spawn: message your spawner while you run. From a background spawn it arrives now (reply: `foci_spawn_send`).
- From a direct spawn it heads your result (your spawner reads nothing until you finish).
- A raw or explore spawn on Claude Code has no shell, so it cannot call this.

### `foci_spawn_stop` and `foci_spawn_kill` `<name|spawn-id|all>`
- `foci_spawn_stop` is gentle: drops its waiting messages, interrupts it until idle, then ends it (an already-queued message can still run one tool call). It reports `[SPAWN RESULT]` stopped (a direct one's call ends stopped); `foci_spawn_send` refuses it meanwhile.
- `foci_spawn_kill` ends it at once and drops unread messages: for a spawn that must make no further tool call, or outlives a stop. A second stop (or `/stop`) mid-stop also kills.
- Both end every process the spawn started, background shells and their children (CC spawns; #3401); output and `foci_spawn_status <name>` name them. Not ended: its `foci_shell_job`s (they pass to you; `foci_spawn_stop <job name>`), and a process that left its tree first (`nohup x &` then exit, a daemon).
- A direct spawn also stops if its call ends without its result.
