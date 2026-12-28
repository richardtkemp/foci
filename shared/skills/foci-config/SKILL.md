---
name: foci-config
description: Read foci's config or change a setting in foci.toml. foci.toml is read-only to agents; `foci config set` asks the user to approve one change and waits for the answer. Use whenever a task needs a config value read or changed — never edit foci.toml directly.
owner: foci
seeded: true
---

> **This `SKILL.md` is yours to customise** (seed-if-missing — override it, add your own sibling files). Changes to it survive a restart, but they live only on this install: to change the skill for every agent, edit it in the foci repo (`shared/skills/foci-config/`).

# foci-config — reading and changing foci's config

## Rules

- **Never edit foci.toml directly.** Only the gateway can write it (`root:foci-secrets 0664`); your write fails with "permission denied". This is by design: a setting changes only when the user approves it. The gateway refuses to start on a file anyone else has made writable.
- One change per request. Say in chat why you ask BEFORE you run it, so the user knows what the prompt is for.
- **Run it as its own command**: `foci config set …` (or the binary's full path), no `VAR=value` prefix, nothing chained after it. On Claude Code, foci pre-approves `set`, `unset`, `add` and `cancel` in exactly that form. Any other form goes to the auto-mode classifier, which can refuse it before the user sees anything.
- To validate a config without changing it: `foci check config` (skill `foci-usage`).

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

**Cancel a request as soon as you no longer want it.** Stopping the waiting command does NOT withdraw it: the prompt stays up, and an Approve still writes the change. The id (`cfg-…`) is in the `waiting for the user to approve …` line the command prints first. To correct a value, cancel, then ask again. You can cancel only your own agent's requests.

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

To change one element of an array, use a selector; do not resend the whole array. `set` replaces that element, `unset` removes it (and the comment lines directly above it), `add` appends one. The user's prompt shows only that element.

A key inside one element is edited in place: the element's other keys, sub-tables and comments keep their text. If that is impossible, the error ends with a whole-element `foci config set '<array>[sel]' '<inline table>'` command to run instead. That one loses the element's comments and layout, so prefer the single-key path.

## Values

TOML value syntax. Quote the whole value for your shell, and any path with `[...]` in it (a shell glob).

Shortcut: a bare word on a registered string, duration or schedule field is quoted for you (`foci config set logging.level DEBUG` writes `"DEBUG"`). An agent's top-level keys (`agents[x].model`) are not registered: they need the TOML quotes, and the error says so.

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

A `set` of a whole array replaces every entry, so list all the ones you want to keep. Entries that do not differ keep their layout and comments.

## What the user sees

An app-wide dialog, like a sudo approval, with **Approve** and **Deny** buttons (a message in your default chat when no app device can show it): the asking session, the setting, its current value and the new one. A line is added when the setting takes effect only after a foci restart.

Before the prompt, foci checks that the change touches only that setting and that the changed file passes `foci check config`. A change that fails is refused at once and the user never sees it. One exception: a key the running binary does not know (a typo, or a key not yet deployed) gets a `warning:` in the prompt and in your output, and the user decides. Such a key is ignored until a binary that knows it runs, and `foci check config` (the deploy gate) fails on it until then.

## Outcomes

`set`, `unset`, `add` and `wait` print one outcome and exit 0 only for the first:

| Outcome | Meaning |
|---|---|
| `applied: <path> = <new> (was <old>)` | Approved and written, in effect now. With a second line `restart needed: <why>`, it takes effect only after a foci restart: tell the user before you rely on it. |
| `denied: ...` | The user said no. Do not ask again for the same change unless they tell you to. |
| `timed out: ...` | Nobody answered in time. Nothing changed. |
| `withdrawn: ...` | The request was cancelled with `foci config cancel`. Nothing changed. |
| `failed: <reason>` | Refused or not written: an invalid path or value, a change the config check rejects, the setting changed since you asked, or the gateway restarted. Read the reason. |

`cancel` exits 0 with `withdrawn: ...` when it withdrew the request. If the request had already ended, it prints `not cancelled, ...` with how, and exits 1. If that says `applied`, the change is written: tell the user, and undo it with a new request if it was wrong.

## Slash commands from your shell

Each sends the user an Approve/Deny prompt, replies at once, and changes nothing until approved. `/config set` and `/agents new` reply with a request id: `foci config wait <id>` prints the outcome.

- `foci command "/config set k=v"` (or `/config unset k`).
- **New agent**, wizard answers as flags: `foci command "/agents new Stuart --backend claude-code --model opus --chars defaults --wait 30m"` (also `--copy <agent-id>`). `wait` also prints the creation report (workspace, config, crontab, live start).
- `--backend-config '{env = {CLAUDE_CONFIG_DIR = "/path"}}'` on `/agents new` writes backend_config keys before the first start (e.g. the agent's own Claude Code account), so no restart is needed. Single quotes around the table inside `foci command "…"`.
- `foci command "/agents rename OLD NEW"`: the prompt shows the rename plan. It has no request id; the result is posted to the chat.

Chat only: the `/config set` wizard, bare `/agents new`, `/android`. `/agents delete` never runs from your shell: only the user deletes an agent, from chat or the app.
