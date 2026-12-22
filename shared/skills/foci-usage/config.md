<!-- GOLDEN: ships with foci (shared/skills/foci-usage/). Overwritten on restart — edit in the foci repo, not the deployed ~/shared/skills copy. -->

# Configuration (`foci.toml` & `secrets.toml`)

Foci is configured by `foci.toml` (with secrets in a parallel `secrets.toml`), both in the config dir.

## Smart defaults: most config derives from the agent ID

Given an agent's `id`, foci auto-derives:

| Field | Derivation |
|-------|-----------|
| `workspace` | `$HOME/<id>` |
| `name` | `<id>` capitalised |
| `memory.sources` | a default source at `$workspace/memory` |
| `platforms[telegram].bot` | `<id>` (token looked up by this name) |
| `platforms[telegram].received_files_dir` | `$workspace/received_files` |
| `platforms[discord]` | auto-created only if a global Discord config exists |

So a minimal `[[agents]]` entry is often just `id = "..."` plus a model and any non-default overrides.

## Top-level shape

`foci.toml` has many tables; the ones that shape an agent's behaviour:

- `[[agents]]` — one block per agent (id, name, emoji, workspace, backend, per-agent overrides).
- `[[platforms]]` — messaging channels (Telegram, Discord) and global platform settings.
- per-agent `backend` + `backend_config` — backend selection and model (see below; `backend_config` is a per-agent table, not a global one).
- `[sessions]` — compaction threshold, max tokens, preserved messages, prompt files.
- `[memory]` — sources (combined additively per-agent), search backend, limits, conversation weight.
- `[keepalive]`, `[background]`, `[reflection]`, `[maintenance]` — the periodic timers (cache warmup, idle work, memory formation, consolidation/reset).
- `[nudge]`, `[behavior]`, `[voice]`, `[display]` — behavioural tuning.
- `[debug]` — verbose per-package logging flags (`extra_ccstream_logging`, etc.).

For the tool-call deny rules (`[[cc_backend.pretool_rules]]`, `[[agents.backend_config.pretool_rules]]`), see **pretool-rules.md**.

Config **cascades** (per-platform-per-agent → per-agent → per-platform-global → global → code default); pointer fields take the first non-nil, slices combine, maps overlay. Per-agent fields must stay nil to inherit — that's how the merge works.

## Changing config on a running server

foci does not watch `foci.toml`. **A hand edit to the file (yours, with Edit/sed, or a person's) does nothing until the next restart, for every field, including ones documented as live or hot-reloadable.** To apply a change live, make it with `/config set section.key=value` (or `/config set <agent> <key>=<value>`) or the app's config editor; the reply says `Applied live.` or `Restart to take effect` (with the reason when a live apply failed or the key has no live applier) `/config get <agent> <key>` tells you whether a field can apply live.

## Backends & models

- `backend`: empty or `"api"` = foci's own API loop; `"claude-code"` (Claude Code), `"codex"` or `"opencode"` = delegate turns to that coding agent. See **tools-backend.md** (and its per-tool siblings `tools-backend-*.md`).
- `backend_config.model`: a model alias or `developer/model_id`. Per-agent overrides the global default. **Changing the model requires a restart to apply.** On Claude Code a name like `opus` follows CC upgrades for new chats; an open chat keeps its exact model until its next compaction.
- **Model groups** (used by the `spawn` tool and internal tasks): `powerful` (chat, clone, background, compaction, memory), `fast` (spawn raw/character), `cheap` (explore, summarise). Named models live in `[models.<alias>]` with fields like `model`, `thinking`, `effort`, `context`, `cache_ttl`.

## Secrets

- `secrets.toml` sits alongside `foci.toml` and holds API keys/tokens. **Never** in `foci.toml`, git, chat, or logs.
- Reference a secret as `{{secret:SECTION.KEY}}` (e.g. `{{secret:brave.api_key}}`) — resolved **server-side** at tool-execution time. In `foci_http_request` headers it's resolved against `allowed_hosts`; in a body/form field it additionally requires `allowed_in_body`.
- The system prompt lists the *names* of available secrets so you know what's referenceable — never the values.

## Provisioning / defaults

On startup foci **seeds** embedded default character files, prompts and skills into `~/shared/`. Character files, prompts and each skill's `SKILL.md` seed only if missing, so your edits to them persist (and later shipped edits do not reach you). Every other shipped skill file (marked `GOLDEN`) is **overwritten on each start**: edit those in the foci repo, never the deployed copy.

## Full reference

Do not reconstruct config from memory. The repo ships:

- **`foci.toml.example`** (and `secrets.toml.example`) at the repo root: a commented example of every table.
- **`docs/CONFIG.md`**: every key, its type, default and values, by table.

For durable scheduled turns (crontab), see **scheduled-tasks.md**.