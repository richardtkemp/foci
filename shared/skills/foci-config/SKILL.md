---
name: foci-config
description: Read foci's config or change a setting in foci.toml. foci.toml is read-only to agents; `foci config set` asks the user to approve one change in chat and waits for the answer. Use whenever a task needs a config value read or changed — never edit foci.toml directly.
owner: foci
seeded: true
---

> **This `SKILL.md` is yours to customise** (seed-if-missing — override it, add your own sibling files). Changes to it survive a restart, but they live only on this install: to change the skill for every agent, edit it in the foci repo (`shared/skills/foci-config/`).

# foci-config — reading and changing foci's config

## Why direct edits fail

foci.toml is owned by root and writable only by the gateway (`root:foci-secrets 0664`). You can read it; any write from your tools, your shell or a script fails with "permission denied", and the gateway refuses to start on a file anyone else has made writable. That is by design: a setting changes only when the user approves it.

## When to use it

- You need a config value: `foci config get` (what the file says) or `foci config show` (the running config).
- A task needs a setting changed (a model, a nudge, a path, an agent's option): `foci config set`, or `foci config unset` to fall back to the default.
- To check a config is valid without changing anything: `foci check config` (the `foci-usage` skill covers `foci check`).

Ask for one change per request. Say in chat why you are asking before you run it, so the user knows what the prompt is for.

**Run it as its own command: `foci config set …` (or the full path of the `foci` binary), with no `VAR=value` prefix and nothing chained after it.** On Claude Code, foci pre-approves `foci config set`, `unset`, `add` and `cancel` in exactly that form, so the auto-mode classifier never judges the call and the user always gets the approval prompt. A prefixed (`HOME=… foci config set`) or chained (`… && …`) command goes to the classifier, which can refuse it as self-modification before the user sees anything (#3232).

## Operations

| Command | What it does |
|---|---|
| `foci config show` | The running config, secrets redacted (the same as `/config toml`). |
| `foci config get <path>` | The value at `<path>` in the config file, or `<path> is unset` (its default applies). |
| `foci config set <path> <value>` | Ask the user to approve setting `<path>` to `<value>`; waits for the answer. |
| `foci config unset <path>` | Ask the user to approve removing `<path>`; waits for the answer. |
| `foci config add <path> <value>` | Ask the user to approve appending one element to the array at `<path>`; waits for the answer. |
| `foci config wait <id>` | Follow a request made earlier, e.g. one `/config set` made over the HTTP API. |
| `foci config cancel <id>` | Withdraw a request you made that is still waiting for the user. |

**Cancel a request as soon as you no longer want it** (the value was wrong, the need went away): `foci config cancel <id>`. Stopping the waiting command does NOT withdraw the request: the prompt stays in the user's chat, and an Approve still writes the change. The id (`cfg-…`) is in the `waiting for the user to approve …` line the command prints first. To correct a value, cancel, then ask again. You can cancel only your own agent's requests.

Flags: `--wait <duration>` sets how long the user has to answer (default 10m, at most 1h); `--session <key>` overrides `$FOCI_SESSION_KEY`; `--config <file>` points `get` at another file.

## Paths

TOML dotted keys. `agents[<id>]` selects one agent's `[[agents]]` block. Quote a segment that is not a bare key.

```
agent_loop.max_tool_loops          a key in a table
master_agent                       a top-level key
agents[main].model                 a key in agent "main"
agents[main].nudge.enable          a nested key in agent "main"
models."claude.fast".id            a quoted segment
blocked_paths                      a whole array of tables
agents[main].platforms             one agent's array of tables
blocked_paths[etc]                 ONE element: the table whose name (else id) is "etc"
rules[tool=Bash]                   ONE element: the table whose tool is "Bash"
tts[groq-playai].fallback          ONE key inside one element (get, set and unset)
platforms[app].pin_summary_model   ONE key in an element that has sub-tables ([platforms.app])
platforms[app].app.fcm             ONE key inside that element's [platforms.app] sub-table
rules[3]                           ONE element: index 3, counting from 0
paths["/tmp/x"]                    ONE element: the string "/tmp/x" (quote non-bare values)
```

To change one element of an array, name it with a selector instead of resending the whole array: `set` replaces just that element, `unset` removes it (and the comment lines directly above it), and the user's prompt shows only that element. `add` appends one.

A key inside one element is edited in place, even when the element has sub-tables (#3438): the element's other keys and comments keep their text. If a single-key edit cannot be made without changing anything else, the error ends with the whole-element `foci config set '<array>[sel]' '<inline table>'` command to run instead. That command does not keep the element's comments or layout, so prefer the single-key path where it works.

## Values

TOML value syntax. Quote the whole value for your shell, and quote a path with `agents[...]` in it (the brackets are a shell glob).

One shortcut (#3199): a bare word set on a registered string, duration or schedule field is quoted for you, so `foci config set logging.level DEBUG` writes `"DEBUG"`. An agent's top-level keys (`agents[x].model`) are not registered: they still need the TOML quotes, and the error says so.

```bash
foci config set agent_loop.max_tool_loops 20
foci config set 'agents[main].model' '"opus"'                     # a string needs its TOML quotes
foci config set 'agents[main].nudge.enable' false
foci config set reflection.interval '"2h"'
foci config set 'agents[main].system.system_files' '["character/SOUL.md", "character/CRAFT.md"]'
foci config set blocked_paths '[{path = "/etc"}, {path = "/root"}]'   # replaces the whole array
foci config unset 'agents[main].effort'
foci config unset 'agents[main].backend_config.pretool_rules[old_rule]'     # remove one rule
foci config set 'agents[main].backend_config.pretool_rules[old_rule]' '{name = "old_rule", tool = "Bash", command = "x", reason = "y"}'
foci config add 'agents[main].backend_config.pretool_rules' '{name = "new_rule", tool = "Bash", command = "x", reason = "y"}'
foci config unset 'tts[groq-playai].fallback'                      # one key of one element; the rest keep their text
```

A set of a whole array replaces every entry: list all the entries you want to keep. Only the entries that differ are rewritten, so the others keep their layout and comments. For one entry, prefer a selector.

## What the user sees

A message in their chat with **Approve** and **Deny** buttons: the session asking, the setting, its current value and the new value. Nothing changes unless they approve. Before the prompt is shown, foci checks that the change touches only that setting and that the changed file passes `foci check config`; a change that fails either check is refused at once and the user never sees it. One exception: a key the running binary does not know (a typo, or a key for a version not yet deployed) is not refused. The prompt warns about it, the command prints the same `warning:` line, and the user decides. A setting that does not apply live gets a line in the prompt saying it takes effect only after a foci restart. A pre-seeded key is ignored until a binary that knows it runs, and `foci check config` (the deploy gate) still fails on it while it is unknown.

## Outcomes

`set`, `unset`, `add` and `wait` print one outcome and exit 0 only for the first:

| Outcome | Meaning |
|---|---|
| `applied: <path> = <new> (was <old>)` | Approved and written. A live-appliable setting takes effect now. A setting that does not apply live (or whose live apply failed) adds a second line, `restart needed: <why>`: it takes effect only after a foci restart, so tell the user before you rely on it. |
| `denied: ...` | The user said no. Do not ask again for the same change unless they tell you to. |
| `timed out: ...` | Nobody answered in time. Nothing changed. |
| `withdrawn: ...` | The request was cancelled with `foci config cancel`. Nothing changed. |
| `failed: <reason>` | Refused or not written: an invalid path or value, a change the config check rejects, the setting changed since you asked, or the gateway restarted. Read the reason. |

`cancel` prints `withdrawn: ...` and exits 0 when it withdrew the request. When the request had already been answered or ended, it prints `not cancelled, ...` with how it ended, and exits 1. If that says `applied`, the change is written: tell the user, and undo it with a new request if it was wrong.

## /config set over HTTP

`foci command "/config set k=v"` (or `/config unset`) from your shell does not write either: it creates the same approval request and replies at once with the request id. Follow it with `foci config wait <id>`. The `/config set` wizard, bare `/agents new` and `/android` write foci.toml and can only be started from chat. To create a new agent from your shell, give the wizard's answers as flags: `foci command "/agents new Stuart --backend claude-code --model opus --chars defaults --wait 30m"` (also `--copy <agent-id>`). Add backend_config keys the agent needs from its first start with `--backend-config '{env = {CLAUDE_CONFIG_DIR = "/path"}}'` (e.g. its own Claude Code account); they are written before the live start, so no restart is needed. Inside `foci command "…"` use single quotes around the table. The user gets an Approve/Deny prompt showing the `[[agents]]` block and workspace; the reply carries a request id, and `foci config wait <id>` prints the outcome and the creation report (workspace, config, crontab, live start). `foci command "/agents rename OLD NEW"` sends the user an Approve/Deny prompt for the rename (with its plan); nothing changes unless they approve. `/agents delete` cannot run from your shell at all: only the user deletes an agent, from chat or the app.
