<!-- GOLDEN: ships with foci (shared/skills/foci-usage/). Overwritten on restart — edit in the foci repo, not the deployed ~/shared/skills copy. -->

# Todo checks — "confirm this later" with no model (#3505)

A todo can carry a **scheduled check**: shell commands foci runs at a set time with no model. For "confirm this later" work, give the todo a check instead of leaving it dated or setting a wake: it costs no model turn when everything is fine. The rest of `foci_todo` is in **tools-backend-state.md**.

## Set one
- **Create:** `foci_todo add "<title>" --text "<why: the PR, ruling or reason>" --check CMDS --check-due WHEN [--check-script PATH] [--check-timeout 10m]`. On an existing todo: `foci_todo edit <id> --check CMDS --check-due WHEN`. The todo's text is the "why": the report quotes it.
- `--check-due`: a duration (`2h`, `3d`), a local date and time (`2026-12-22 09:00`), a date, or an ISO timestamp.
- `--check`: one bash command per line; for several, `--check "$(cat <<'EOF' … EOF)"`. Each command gets `--check-timeout` (default 10m, at most 1h).
- **One check per issue.** Put every test of the issue in one check: every command runs and is reported, whatever the others exit with.
- `--check-script PATH` (executable, with a `#!` line): only when a few commands are not enough. It should report every failed test, not only the first. Its content is pinned by hash when set: if it changes, it is NOT run and the check fails.
- **Change or remove:** `edit <id>` with any of the check flags changes just that part. `edit <id> --check-cancel` removes the check (the todo shows again). Completing, dropping or removing the todo cancels a check that has not run.

## Permissions
- Commands run as you, in your workspace, under your own permission rules. A command a deny rule refuses refuses the check (on add, the todo is not added).
- A command no rule allows is put to the user NOW, in an app-wide dialog like a sudo approval (in this chat when no app device can show it); the check runs only once approved. A denied check does not run, you are told, and the todo is back in your list.
- The approval covers exactly that command list and script content: changing `--check` or `--check-script` asks again; changing `--check-due`, `--check-timeout` or the todo's text, title, priority or tags does not.
- The request never expires: the dialog stays until it is answered; one in a chat is asked again every 24 h, in your default chat if there is still no dialog. In a depth leaf, `foci_depth_report` is refused while your check's request is in the leaf's chat.

## What happens
- **Until it runs, the todo is hidden** from `list` (active, open, started), the open count in `[state]`, and triage. `list --status checking` shows the hidden ones, soonest due first; `list-all`, `search` and `get` show them with a badge (`🩺 check due …`, or `awaiting the user's approval`). `get <id>` shows the whole check.
- A check due while foci was down runs at the next start.
- **Green** (every command exits 0): the todo closes itself (done), with the commands' output as its close reason, and one log line. Nothing reaches the user. A todo made only to hold a check is thus self-closing.
- **Red** (a command exited non-zero) or **failed** (an error, a timeout, a refusal): the todo is back in your open list (badge `🔴 check red …` / `⚠️ check failed …`), and foci opens a NEW chat for it on every app device (`🔴 check: <title> #<id>` / `⚠️ check failed: <title> #<id>`).
- **In that chat**, the first message (`via=check`) is the todo, its commands and their output (long output: a summary and the saved file). Investigate there and tell the user; they can talk to you there. To run the same check again later: `foci_todo edit <id> --check-due WHEN`.
