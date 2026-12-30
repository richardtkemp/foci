# Foci Configuration Reference

Foci uses two TOML files: `foci.toml` (main config) and `secrets.toml` (credentials). By default, foci uses `$FOCI_CONFIG`, else `~/config/foci.toml` — the same resolution for `foci-gw`, `foci check config`, and the `foci` CLI. Override with `--config`:

```
foci-gw --config /home/foci/config/foci.toml
```

Secrets are loaded from `secrets.toml` in the same directory as the config file. Values in `secrets.toml` override matching fields in `foci.toml`.

**`foci.toml` is read-only to agents (#479).** It is `root:foci-secrets 0664`, and foci-gw refuses to load it in any other shape (see [SECRETS.md → Config file protection](SECRETS.md#config-file-protection-focitoml-479)). Editing it by hand therefore needs `sudo` (`sudoedit` keeps the file's ownership). An agent changes a setting with `foci config set <path> <value>`, which asks you to approve the change in chat (skill `foci-config`); `/config set` from chat and the app's config editor keep working without approval.

---

## Scope and Conventions

Config fields fall into three categories based on where they can be set:

1. **Global-only** — set at the top level or in a dedicated section. Not overridable per-agent.
2. **Global-or-agent** — set globally in a top-level section (e.g. `[agent_loop]`, `[nudge]`, `[sessions]`, `[tools]`) and optionally overridden per-agent in `[[agents]]`. Documented once below.
3. **Agent-only** — set only per-agent in `[[agents]]`. No global equivalent.

**Resolution order** for global-or-agent fields: agent value > global section value > hardcoded default. (Display and notify fields have a longer, platform-aware cascade — see [`[[platforms]]`](#platforms).)

**Config groups are independent top-level sections.** Fields are grouped by concern: `[agent_loop]`, `[nudge]`, `[voice]`, `[display]`, `[notify]`, `[behavior]`, `[system]`. Per-agent overrides use the same names as sub-tables of `[[agents]]` (e.g. `[agents.nudge]`, `[agents.system]`) — **except the loop group, which is `[agents.loop]` per-agent** (not `[agents.agent_loop]`, which is rejected as an unknown key). There is no `[defaults]` section; it was removed in March 2026 and its keys are now reported as unknown.

**When a change takes effect (no file watcher).** foci reads `foci.toml` at startup and does not watch it. A change applies live, with no restart, only when you make it with `/config set` (see COMMANDS.md) or the app's config editor, and only for a field that can apply live (`/config get <agent> <key>` says which; the one-line help that the `/config set` wizard and the app editor show for such a field ends "Applies live when changed with /config set or the app config editor; a hand edit to foci.toml needs a restart"). **A hand edit to `foci.toml`, by a person or an agent, takes effect only at the next restart, for every field.** In this document, "live", "live-appliable" and "hot-reloadable" mean live through those two paths. The few exceptions that read a file at the point of use (prompt files, `mcp.json`, PreToolUse rules at each CC launch, `secrets.toml`) say so where they are documented.

**Unset convention:** Throughout this document, `unset` means the field is not present in TOML. For optional/pointer fields, `unset` triggers inheritance from the parent section. For value fields, the listed default applies. Zero values (`0`, `""`, `[]`) that mean "inherit from global" are noted explicitly in the description.

---

## 1. Global-Only Configuration

Fields that exist only at the top level or in dedicated global sections. These cannot be overridden per-agent.

### Top-Level Keys

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `data_dir` | string | `$HOME/data` | Directory for shared databases (api.db, state.db), sessions, state files, and the app blob store (`app-blobs/`). Per-agent databases (reminders, scratchpad, todo, tasklist, conversation, memory indices) are stored in each agent's `workspace/.data/` directory. Relative paths resolve against `$HOME`. Absolute paths used as-is. |
| `welcome_file` | string | `"data/WELCOME.md"` | Path to a changelog/welcome file. If this file exists on startup, its contents are injected into the first agent's main session and the file is deleted. Relative paths resolve against `$HOME`. |
| `skip_security_checks` | bool | `false` | Skip the security checks on `secrets.toml` (ownership, permissions, group membership) and on `foci.toml` (the `root:foci-secrets 0664` shape the gateway otherwise requires at every load). Useful for development environments. See [SECRETS.md](SECRETS.md). |
| `file_mode` | string | `"0640"` | Octal file permissions for workspace and content files (character files, prompts, skills, tool-written files, media saves, config edits). Session files have their own `[sessions] file_mode`. |
| `timezone` | string | `""` | IANA timezone for timestamps (e.g. `"Europe/Athens"`, `"UTC"`, `"Local"`). Empty defaults to machine local time. |
| `master_agent` | string | `""` | Agent that receives system injections not addressed to a specific agent: the post-restart context turn and the update welcome/changelog. Must name a configured agent. Empty = legacy behavior (restart injection to every agent, changelog to the first agent). |
| `default_platform` | string | `""` | Platform preferred when resolving an agent's default session (external sends and injections with no explicit session) and when picking a delivery fallback connection. Must name a configured `[[platforms]]` entry. Per-agent `default_platform` overrides. Empty = most-recently-active platform wins. |

### `[anthropic]`

No fields — requires `anthropic.api_key` in `secrets.toml`. Set `powerful = "anthropic/claude-sonnet-4-6"` in `[groups]` to use. See [AUTH.md](AUTH.md) for setup guide.

### `[gemini]`

No fields remain — `cache_ttl` is now per-model via `[models.*]`. Requires `gemini.api_key` in `secrets.toml`. Set `powerful = "gemini/gemini-2.5-flash"` in `[groups]` to use.

### `[openai]`

No fields — `base_url` is configured per-endpoint via `[endpoints.openai].url` (or custom endpoints). Requires `openai.api_key` in `secrets.toml`. Set `powerful = "openai/gpt-4o"` in `[groups]` to use. The SDK provides built-in retries with exponential backoff on 429/5xx errors.

### `[[platforms]]`

Platform configuration. Each entry defines a platform (telegram, discord, slack, app) with an `id` field. All fields follow the 5-level cascade: per-agent platform → per-agent → global platform → global section (`[display]` / `[notify]`) → code default.

```toml
[[platforms]]
id = "telegram"
[platforms.access]
allowed_users = ["123456"]
[platforms.display]
show_tool_calls = "preview"
[platforms.telegram]
long_poll_timeout = "30s"

[[platforms]]
id = "discord"
[platforms.access]
allowed_users = ["789012"]
[platforms.discord]
auto_thread = true
```

#### Direct fields (no subsection)

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `id` | string | required | Platform identifier: `"telegram"`, `"discord"`, `"slack"`, `"app"`. |
| `bot` | string | `""` | Bot name. Token resolved from secret `"<platform>.<bot>"`. |
| `bot_secret` | string | `""` | Override secret key for bot token. `""` uses `"<platform>.<bot>"`. |
| `facet_bots` | string[] | `[]` | Shared facet bot pool. Bot tokens resolved via `"<platform>.<name>"` secret convention. |
| `facet_session_ttl` | string | `"60m"` | Idle TTL before a facet bot/thread can be reclaimed. `"0"` disables. |

#### Access fields (`[platforms.access]`)

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `allowed_users_only` | bool | `true` | When true, `allowed_users` must be non-empty or the platform won't start. When false, the platform starts without `allowed_users` and accepts messages from any user. |
| `allowed_users` | string[] | `[]` | User IDs allowed to interact with the bot. |
| `operator_users` | string[] | `[]` | User IDs of this agent's operators, who can run every slash command. Everyone else in `allowed_users` can only run the commands in `non_operator_commands`. Agent and global operators add up. Empty means no restriction: every allowed user can run every command. |
| `non_operator_commands` | string[] | unset | The slash commands a non-operator may run (names or aliases, any case, a leading `/` is optional). An entry may name a subcommand (`"reset hard"`); a bare name permits the command without its subcommands. The agent's list replaces the global one. Unset means `help`, `reset` and `stop`; an explicitly empty list (`non_operator_commands = []`) means non-operators can run no command. Only takes effect when `operator_users` is not empty. |
| `require_mention` | bool | `true` | Require @mention in group chats. DMs are always processed. |

Operator example (Telegram, per-agent override of a global operator):

```toml
[[platforms]]
id = "telegram"
[platforms.access]
allowed_users = ["123456", "789012"]
operator_users = ["123456"]              # 123456 runs everything; 789012 only non_operator_commands

[[agents.platforms]]
id = "telegram"
[agents.platforms.access]
operator_users = []                      # this agent has no operators of its own (global ones still apply)
non_operator_commands = ["help", "reset", "/stop", "stop all"]  # names, aliases and case all match; "stop all" is a subcommand
```

Notes on the operator gate (#2279):

- Empty `operator_users` (with nothing set at either level) means **no restriction at all** — the gate is off, `non_operator_commands` is ignored, and every command path behaves exactly as it did before the setting existed.
- The gate covers **Telegram and Discord chats only**: typed commands, dot-commands (`.tmux` is gated like `/tmux`, leading spaces and all), messages rewritten into commands by transforms, and `cmd:` button presses (judged by who pressed, not who sent the message the button rode on). The app (paired devices are the operator's own), the authenticated HTTP endpoints (`/send`, `/command`, `/status`), deferred commands, the action buttons under a suggestion and the Telegram command menu (which keeps listing every command) are **not** gated.
- Wizard replies and permission/question prompt buttons (`im:`/`wz:`) are not gated: a non-operator cannot *start* a wizard (its command is refused), but answering a prompt another member started is a separate feature.
- Entries can name **subcommands** (the ones `/help <command>` lists): `reset` permits `/reset` (and `/reset` with arguments that name no subcommand) but not `/reset hard`, which cancels the turn and skips memory formation; that needs its own `"reset hard"` entry. Likewise `stop` does not permit `/stop all`, `/stop subagents` or `/stop commands`, `agents` does not permit `/agents new` (the new-agent wizard), `todo` permits listing but not `/todo new`, `/todo rm` and the other verbs, and `display` permits showing the options but not setting them (`/display reset`, `/display show_thinking off`). So the default list lets non-operators run plain `/help`, `/reset` and `/stop` only. A command whose only permitted forms are subcommands is still listed by `/help`; its keyboard and `/help <command>` show only the permitted subcommands, and the refusal names the refused form ("`/reset hard` is only for this agent's operators.").
- A forbidden command answers "`/tmux` is only for this agent's operators." and the refusal is logged at WARN on the agent's logger; `/help` and the "Did you mean" suggestions only offer commands the caller may run; a name that is not a registered command keeps the usual "Unknown command" reply.
- A `non_operator_commands` entry naming no registered command (or no subcommand of it) is reported at WARN on startup and ignored.
- Like `allowed_users`, a change needs a **restart** to apply.

#### Display fields (`[platforms.display]`)

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `show_tool_calls` | string | `"off"` | Tool call display: `"off"`, `"preview"`, `"full"`. |
| `show_thinking` | string | `"off"` | Thinking display: `"off"`, `"compact"`, `"true"`. |
| `display_width` | int | `44`/`60` | Character width for dividers. Default varies by platform. |
| `stream_output` | bool | `false` | Stream model output in real-time. |
| `stream_interval` | string | `"250ms"`/`"1200ms"` | Duration between message edits during streaming. Default varies by platform. |
| `streaming` | bool | `false` | Use streaming API. Per-platform override for `[display] streaming`. |
| `received_files_dir` | string | `""` | Save received files to this directory. Empty disables. |
| `injected_message_header` | string | `"[[ System message ]]"` | Header prepended to injected/system messages. Empty disables. |
| `statusline` | string | `""` | Template for the per-message `[meta]`/`[state]` header. Empty uses the built-in default. See [Statusline template](#statusline-template). |
| `table_wrap_lines` | int | `5` | Max wrapped lines per table cell. `0` truncates with `…`. |
| `table_style` | string | `"pretty"` | Table style: `"pretty"` or `"markdown"`. |

#### Notify fields (`[platforms.notify]`)

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `startup_notify` | bool | `true` | Send notification on startup. |
| `compaction_notify` | bool | `true` | Send notification on compaction. |
| `task_list_notify` | bool | `true` | Send notification on task list changes. |
| `compaction_debug` | bool | `false` | Send compaction summary as file attachment. |
| `warning_max_per_window` | int | `3` | Max identical warnings allowed per time window before suppression. `0` disables rate-limiting. |

#### Debug fields (`[platforms.debug]`)

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `inject_agent_warnings` | string | `"off"` | Inject warnings into agent session: `"all"`, `"errors"`, `"off"`. From `[debug]`. |
| `inject_chat_warnings` | string | `"off"` | Send warnings as chat notifications: `"all"`, `"errors"`, `"off"`. From `[debug]`. |
| `compaction_debug` | bool | `false` | Send compaction summary as file attachment. From `[debug]`. |
| `log_api_key_suffix` | bool | `false` | Log last 4 chars of API keys. From `[debug]`. |
| `messages_in_log` | bool | `false` | Log user message content. From `[debug]`. |

#### Telegram-specific fields (`[platforms.telegram]`)

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `long_poll_timeout` | string | `"30s"` | HTTP-client timeout for `getUpdates`. Telegram-side long-poll is derived as this minus 5s. Lower values keep TCP connections active across stateful middleboxes (CGNAT, ISP routers) that silently drop idle state. Must exceed 5s. |

#### Discord-specific fields (`[platforms.discord]`)

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `auto_thread` | bool | `true` | Create threads for facet sessions. |
| `guild_id` | string | `""` | Restrict to a single guild. Empty allows all guilds. |

#### Slack-specific fields (`[platforms.slack]`)

One Slack app over Socket Mode serving several agents. These fields live on the **global** `[[platforms]] id = "slack"` entry only — the channel→agent mapping spans agents, so a per-agent `[[agents.platforms]] id = "slack"` entry carries only the cascading groups (`access`, `notify`, `display`); a `[platforms.slack]` block on a per-agent entry, or on any other `[[platforms]]` entry (whatever its id), is a load error rather than silently ignored.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `default_agent` | string | `""` | Agent that answers direct messages. Empty means DMs start no turn (and get no reply). |
| `channels` | array | `[]` | Channel→agent mapping, one entry per channel: `{ id = "C0123456789", agent = "helen" }`. Exactly one agent per channel — mapping a channel twice is a config error, as is naming an unknown agent. A mention in an unmapped channel gets one "not set up here" reply in its thread. |
| `bot_token_secret` | string | `"slack.bot_token"` | Secrets key holding the bot token (`xoxb-…`). |
| `app_token_secret` | string | `"slack.app_token"` | Secrets key holding the app-level token (`xapp-…`) used for Socket Mode. |
| `api_base` | string | `"https://slack.com/api"` | Override the Slack Web API base URL (for tests). |
| `request_timeout` | duration | `"30s"` | HTTP timeout for every Slack Web API call, including the Socket Mode `apps.connections.open`. |
| `connect_timeout` | duration | `"10s"` | Timeout for the Socket Mode WebSocket dial and handshake. |
| `unmapped_reply_hold` | duration | `"10m"` | How long one "not set up here" reply silences an unmapped channel's thread before it may be sent again. |

The timeouts bound every outbound Slack call: a stalled Slack endpoint returns an error instead of hanging the session's worker (or all inbound traffic, for the calls the socket read loop makes synchronously). Streaming replies use the shared `display.stream_interval` (`[platforms.display]` inside the Slack `[[platforms]]` entry, or per-agent `[[agents.platforms]]` with `id = "slack"`; default `2s` — `chat.update` is Tier 3).

`secrets.toml`:
```toml
[slack]
bot_token = "xoxb-..."
app_token = "xapp-..."
```

The tokens never appear in foci.toml, logs, error messages or agent context (secrets store only). A credential problem (missing key, empty value, wrong token shape) leaves Slack off: the startup log, `foci check config` and the deploy's `make check-config` all name the secret KEY that is wrong, and the rest of foci starts normally. This includes a `[[platforms]] id = "slack"` entry with no `[platforms.slack]` block: the entry declares the platform, so the default credential keys and the "answers nothing" mapping check apply to it like any explicit block. The config check reads `secrets.toml` beside the config only when a slack platform is configured, and opens it without following symlinks — every path component is opened with `openat` + `O_NOFOLLOW` and the read goes through that one verified regular-file descriptor, so a symlink anywhere in the path (a symlinked directory included) or anything but a regular file is refused rather than read. A malformed `secrets.toml` fails the check naming the line number only; the parser's message can quote fragments of the file, so it is never shown.

`default_platform = "slack"` is rejected at load: a Slack conversation is never an agent's default chat, and never receives agent-wide traffic (startup notices, cron, keepalive, approval prompts).

**Slack app setup** (one workspace, no public URL):

1. Create an app at api.slack.com/apps → *From scratch*.
2. **Socket Mode** → ON. Create an **app-level token** with the `connections:write` scope — this is the `xapp-…` value for `slack.app_token`.
3. **OAuth & Permissions** → bot token scopes: `chat:write`, `app_mentions:read`, `im:history`, `files:write`. Install the app to the workspace — the **bot token** (`xoxb-…`) is the value for `slack.bot_token`.
4. **Event Subscriptions** → ON, subscribe to bot events: `app_mention` and `message.im`.
5. **App Home** → turn the **Messages Tab** ON (otherwise users cannot DM the app).
6. Invite the bot to each mapped channel (`/invite @botname`).
7. Put both tokens in `secrets.toml`, map your channels in `[platforms.slack]`, and list the Slack member IDs (`U…`, from a user's profile → **Copy member ID**) in `allowed_users`.

Access uses the existing allowlist rule for now: with `allowed_users_only = true` (the default) and an empty `allowed_users`, **nobody can talk to the agent** — put the member IDs of the people who may use it in `allowed_users` (global and/or per-agent, resolved for the agent the message routes to). A refused message gets no reply at all; the refusal is only in foci's log. The one exception is the unmapped-channel notice above: a channel with no agent mapped has no allowlist to consult, so the single "not set up here" reply goes to **anyone** who @mentions the bot in such a channel, listed or not. `require_mention` is ignored on Slack: channels always need a mention (only `app_mention` events start turns there), DMs never do.

**Limits of this release** (each lands in a later part of #2459): a person not on the allow list gets no reply — except the one-time "not set up here" notice in a channel with no agent mapped, which anyone who mentions the bot there receives; foci commands are not available from Slack (command-looking text reaches the agent as an ordinary message); an agent's approval requests raised from a Slack conversation are **denied immediately** with a short notice in the conversation — the same applies to a Slack-only agent's approvals from anywhere (cron, askgw), which have no operator destination yet; tool-call and thinking display are ignored (always off); replies go as plain text (no Markdown conversion) and very long replies are not split; the connection is not re-established if Slack closes it (restart foci); files you share are announced to the agent by name only; in a channel thread only the mentioning message is read. A message Slack refuses — too long for one Slack message, or sent faster than Slack allows — is logged and lost, not retried or split.

#### App-specific fields (`[platforms.app]`)

Settings for the native FOCI app (WebSocket) platform.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `host` | string | `""` | Public hostname the app should use to reconnect to this server, sent during the connection handshake. |
| `push` | bool | `true` | Send an FCM wake-up push when the app is offline and a message arrives; requires the `app.fcm_credentials` secret. |
| `fcm_credentials` | string | `""` | Path to an FCM service-account JSON key file, used instead of the `app.fcm_credentials` secret. |
| `push_coalesce` | string | `"15s"` | Minimum time between wake-up pushes to one device for the same conversation. |
| `replay_buffer` | int | `1000` | Number of recent server messages kept in memory per conversation so the app can catch up after reconnecting. |
| `replay_ttl` | string | `"24h"` | Maximum age of a message kept in the in-memory reconnect-replay buffer. |
| `replay_store_path` | string | `"app-frames.db"` | File path, relative to `data_dir`, of the database that durably stores replay messages. |
| `replay_store_ttl` | string | `"720h"` | Maximum age of a message kept in the on-disk replay database (30 days). |
| `max_blob_mb` | int | `50` | Maximum size, in megabytes, of a file the app can upload via `/app/blob`. |
| `blob_ttl` | string | `"24h"` | How long an uploaded blob is kept on the server before deletion. |
| `devices_path` | string | `"app-devices.json"` | File path, relative to `data_dir`, where paired app devices are stored. |
| `allowed_devices` | string[] | `[]` | Device IDs permitted to pair. Empty allows any device. |
| `trusted_proxies` | string[] | loopback + private ranges | Proxies (IPs or CIDR ranges) whose `X-Forwarded-For` the app login lockout trusts to name the real client (#3078). A request from any other peer is locked out by its own socket address; through a trusted chain the key is the first hop that is not a trusted proxy. Default: `127.0.0.0/8`, `::1`, `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `fc00::/7` (the tailnet and public addresses are not trusted). `["none"]` trusts no peer. Hot: applies to the next request. |
| `checkbox_store_path` | string | `"app-checkboxes.db"` | File path, relative to `data_dir`, of the database that durably stores markdown-checkbox tick state (the cross-device checkbox mirror). |
| `checkbox_replay_docs` | int | `200` | How many most-recently-updated checkbox documents one post-reconnect replay sends at most. |
| `checkbox_replay_ttl` | string | `"2160h"` | Maximum age of a checkbox document still replayed to a device after it reconnects (90 days). |
| `checkbox_retention` | string | `"8760h"` | How long a checkbox document is kept after its last update before the startup sweep deletes it (365 days). |
| `checkbox_max_docs` | int | `10000` | Maximum number of checkbox documents stored on the server; a document already stored can always be updated. |
| `mermaid_cmd` | string | `"mmdc"` | Command that renders mermaid diagrams (app `mermaid` blocks and `send_to_chat` `.mmd` files); `"off"` disables. Without it the app shows the diagram source. |
| `mermaid_browser` | string | `""` | Path to the Chrome/Chromium that renders mermaid diagrams. Default: first of `chromium`, `chromium-browser`, `google-chrome-stable`, `google-chrome` on `PATH`, else puppeteer's own download. |

#### Bot token resolution

Bot tokens are resolved by convention: `"<platform>.<botname>"` in `secrets.toml`. No explicit bot map is needed. Slack resolves its two tokens from the keys named by `[platforms.slack].bot_token_secret` / `app_token_secret` (see the Slack section).

For example, an agent with `bot = "primary"` on a telegram platform resolves its token from the secret key `telegram.primary`. To override the convention, set `bot_secret` on the platform entry.

`secrets.toml`:
```toml
[telegram]
primary = "123456:ABC..."
secondary = "789012:DEF..."

[discord]
primary = "MTIzNDU2Nzg5..."
```

#### Provider-driven defaults

Platform defaults (display_width, stream_interval, etc.) are supplied by each platform's provider implementation, not hardcoded in config loading. Adding a new platform just requires implementing the `MessagingProvider` interface — no config loader changes needed.

### `[http]`

HTTP API server.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `port` | int | `18791` | HTTP server port. |
| `bind` | string | `"127.0.0.1"` | Bind address. Use `0.0.0.0` for external access. |
| `graceful_shutdown_timeout` | string | `"30s"` | Time to wait for in-flight requests on shutdown. Go duration format. |
| `ws_enabled` | bool | `false` | Enable `/voice` WebSocket endpoint. |
| `socket_path` | string | `""` | Unix socket path for same-user auth. Empty (default) auto-resolves to `~/data/foci-gw.sock`. Same-user connections via this socket are authenticated by the kernel using `SO_PEERCRED` — no API key needed. |

Endpoints: `POST /send`, `GET /status`, `POST /command`, `POST /wake`, `POST /webhook/{agent}/{hookid}`, `GET /voice` (WebSocket, when `[http] ws_enabled = true`).

All endpoints accept an `agent` field (JSON body for POST, query param for GET) to target a specific agent by ID. When empty or omitted, the first configured agent is used. The `/send` endpoint also accepts an optional `session` field to target a specific session key (defaults to `main`).

#### CLI (`foci` command)

The `foci` CLI wraps the HTTP API. All subcommands accept `-a <id>` / `--agent <id>` to target a specific agent. The `send` command also accepts `-s <session>` / `--session <id>` to target a specific session:

```
foci send -a research "check the news"
foci send -a clutch -s research "text"  # routes to clutch/i0/0 (research session)
foci branch -a research
foci status --agent=research
foci ping -a research
foci eval -a research "df -h"
foci command -a research /cache
```

When omitted, the first agent and main session are used (backward compatible).

### `[askgw]`

Ask gateway — a Unix-socket (and optionally HTTP) gateway for the `foci ask` command, allowing external tools and scripts to send a single query to an agent and receive the response. Access is gated by Unix group membership and/or a UID allowlist (checked via `SO_PEERCRED`).

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `enabled` | bool | `false` | Enable the ask gateway. |
| `socket_path` | string | `""` | Unix socket path for the ask gateway. Empty auto-resolves to a default under the data directory. |
| `group` | string | `"foci-askgw"` | Unix group whose members may connect to the ask socket. |
| `allowed_uids` | string[] | `[]` | Additional numeric user IDs allowed to connect, regardless of group membership. |
| `default_agent` | string | `""` | Agent to target when the ask request doesn't specify one. Empty = first configured agent. |
| `default_timeout_seconds` | int | varies | Default response timeout in seconds when the ask request doesn't specify one. |
| `max_frame_bytes` | int | varies | Max size in bytes of a single NDJSON frame on the ask socket. Oversized frames close the connection. |
| `http_enabled` | bool | `false` | Also expose the ask gateway over HTTP (alongside the Unix socket). |

### `[tracing]`

OpenTelemetry trace export of every agent turn (root span + tool/subagent children + one generation per `api.db` row) to an OTLP/HTTP collector — in practice a self-hosted Langfuse. Off by default. When enabled, requires the secrets `langfuse.public_key` and `langfuse.secret_key` (OTLP basic-auth username/password).

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `enabled` | bool | `false` | Export a trace for every agent turn (tool calls, subagents, prompt/reply content, usage and cost) over OTLP/HTTP to the endpoint below. |
| `endpoint` | string | `""` | OTLP/HTTP base URL; spans are POSTed to `<endpoint>/v1/traces`. For self-hosted Langfuse: `http://127.0.0.1:3100/api/public/otel`. |
| `environment` | string | `"production"` | Value of the `langfuse.environment` attribute stamped on every span (e.g. production, dev). |
| `content` | bool | `true` | Attach prompt, reply, thinking and tool input/output text to spans (secret values are redacted before export); false exports shape, timing, usage and cost only (plus redacted error messages and subagent labels). |
| `system_prompt` | bool | `true` | Also export the full system prompt text as a child event the first time a session launches with a new prompt hash (the hash and length are always recorded). |
| `max_field_bytes` | int | `2097152` | Longest text field exported on a span before truncation, in bytes. |
| `flush_timeout` | string | `"5s"` | How long shutdown waits for buffered spans to export. |

### `[evals]`

Rubric registry — the axes a trace can be scored on (see `docs/EVALS.md`). Each rubric is a `<name>.md` file with YAML front matter in the directory below; the gateway watches it and mirrors each rubric as a Langfuse score config. Does nothing unless `[tracing]` is enabled.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `rubrics_dir` | string | `<home>/shared/evals` | Directory of rubric files, watched for changes. |

### `[logging]`

Logging and diagnostics. The `messages_in_log` field can be overridden per-agent — see [Global-or-Agent: Notifications & Logging](#notifications--logging).

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `level` | string | `"INFO"` | Log level: `DEBUG`, `INFO`, `WARN`, `ERROR`. |
| `event_file` | string | `"logs/foci.log"` | Path to event log file. Relative paths resolve against `$HOME`. |
| `api_file` | string | `"logs/api.jsonl"` | Path to API call log (JSONL). One entry per API call with tokens, cost, duration. Relative paths resolve against `$HOME`. |
| `api_db` | string | `$data_dir/api.db` | The cost ledger: one row per API call on every backend (see WIRING "Cost ledger"). `""` disables. |
| `api_shadow_db` | string | `""` | A scratch cost ledger a backend's new cost adapter books into BESIDE the live one while it is verified (#2111 §12; no backend books there at present — the Claude Code adapter was the last verified this way, #2115). Never read by `/cost` or the tracing export; compare it with `foci-gw ledger-shadow`. Relative paths resolve against `$data_dir`. `""` disables. |
| `conversation_log` | bool | `true` | Enable per-agent conversation logging. Each agent's database is stored at `workspace/.data/conversation.db`. |
| `full_payload` | bool | `false` | Write full API request/response bodies to `payload_file`. |
| `payload_file` | string | `"logs/api-payload.jsonl"` | Path for full payload log. Only used when `full_payload = true`. Relative paths resolve against `$HOME`. |


| `warning_window_duration` | string | `"5m"` | Time window for warning deduplication. Go duration format. |
| `warning_proactive_active_interval` | string | `"5m"` | Min interval between proactive warning turns when user is active. Go duration format. |
| `warning_proactive_inactive_interval` | string | `"1h"` | Min interval between proactive warning turns when user is inactive. Go duration format. |
| `warning_proactive_activity_threshold` | string | `"10m"` | User is "active" if last message within this window. Go duration format. |
| `log_rotation` | bool | `true` | Enable built-in log rotation. |
| `rotation_period` | string | `"24h"` | How often to check and rotate logs. Go duration format. |
| `retention_period` | string | `"48h"` | Keep lines newer than this in the active log. Older lines archived to gzip. |
| `rotation_max_line_size` | string | `"64MB"` | Max line size for the rotation scanner buffer. Accepts `KB`, `MB`, `GB` suffixes. If a log line exceeds this size, rotation fails and that log file won't be rotated. |
| `archive_dir` | string | `""` | Directory for gzip archives. `""` uses `logs/archive/`. |
| `log_file_mode` | string | `"0600"` | Octal file permissions for log files (event, API, payload). Applied on creation and after rotation. Use `"0640"` for group-readable logs. |

When `inject_agent_warnings` or `inject_chat_warnings` is enabled (per-agent), repeated identical warnings are deduplicated: after `warning_max_per_window` occurrences within `warning_window_duration`, further duplicates are suppressed and summarised as "... and N more in last Xm" on the next drain. Warning messages are normalised — IP addresses, hex strings, and multi-digit numbers are replaced with placeholders so semantically identical errors are grouped together.

### `[sessions]`

Session storage. Compaction and prompt fields that can be overridden per-agent are in [Global-or-Agent: Compaction & Sessions](#compaction--sessions).

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `dir` | string | `$data_dir/sessions` | Directory for JSONL session files. Relative paths resolve against `$HOME`. |
| `compaction_max_tokens` | int | `4096` | Max output tokens for the compaction summary. |
| `compaction_min_messages` | int | `4` | Minimum messages in session before compaction is allowed. |
| `max_system_prompt_chars_file` | int | `20000` | Warn at startup if any system prompt file exceeds this many chars. `0` disables. |
| `max_system_prompt_chars_total` | int | `80000` | Warn at startup if total system prompt exceeds this many chars. `0` disables. |
| `archive_after` | string | `"24h"` | Gzip idle session files after this duration of inactivity. Go duration format. Each agent's most recently created chat session is never archived regardless of age. Sessions with active branches are also skipped. Archived sessions are transparently decompressed when accessed. `"0"` effectively disables (no sessions will be old enough). |
| `file_mode` | string | `"0600"` | Octal file permissions for session files (branches, appends, compacted rewrites). Applied at file creation time. Example: `"0640"` for owner read/write + group read. |
| `max_live_sessions` | int | `0` | **Gateway total** of live conversations: the most delegated-agent backends (one Claude Code / opencode / codex session process each) kept open at once across ALL agents together. It is not a per-agent default and agents do not inherit it; each agent can also have its own cap, `[[agents]].sessions.max_live_sessions` (see below). When the cap is full, the conversation that has been idle the longest (no turn, no background subagents or commands, no open permission prompt, not compacting) is closed like an idle close and resumes where it left off on its next message. If none is idle, a new **user** message waits for a place and its sender gets the same "⏳ queued" note as `[behavior] max_concurrent_turns`; `/stop` ends the wait. System work (keepalive, cron, `foci send`, spawns, batch jobs, branches) never waits: it goes ahead over the cap, and the count comes back down once conversations are idle again. `0` means no cap (the default; nothing changes). Restart required. |
| `idle_timeout` | duration | `""` (3h) | How long a delegated agent's conversation can sit idle before its backend process is closed (the next message resumes it), for every delegated agent. An agent's `backend_config.idle_timeout` overrides it. A value that does not parse, or is not positive, fails config load. A backend closes at most half its timeout, and never more than 10 minutes, after it went idle. Also the starting point of `[permissions] prompt_ttl`. Restart required. |

Per-agent live-session cap: `[[agents]].sessions.max_live_sessions` (int, default unset = no per-agent cap) caps how many conversations THIS agent keeps open at once, with the same eviction, queued-note and system-work rules as the gateway total above. It does **not** inherit `[sessions] max_live_sessions`: the global key is the gateway total, the agent key the agent's own share. Both caps apply; a negative value at either level fails config load. Restart required.

Sessions are stored as JSONL files at `{dir}/agent/{id}/{type}.jsonl`.

All prompt-path fields (`branch_orientation_facet_prompt`, `branch_orientation_headless_prompt`, `branch_orientation_depth_prompt`) are file paths, not inline strings. If the file can't be read, a warning is logged and the embedded default is used. Prompt files are read live at the point of use — edits take effect immediately without a restart.

The compaction-summary prompt has no config key: override it per-agent by dropping a `compaction-summary.md` in the agent's `prompts/` dir (searched: agent `workspace/prompts` → `shared/prompts` → embedded default), the same file-only mechanism as the nudge framing prompts. An empty `compaction-summary.md` resolves to empty and disables the delegated `/compact` summary prompt.

When no config override is set, embedded defaults from `shared/prompts/` are used:
- `shared/prompts/branch-orientation-headless.md` — headless branches (cron, spawn, keepalive)
- `shared/prompts/branch-orientation-facet.md` — user-attached facet branches
- `shared/prompts/compaction-summary.md` — compaction summary prompt
- `shared/prompts/compaction-handoff.md` — post-compaction handoff message
- `shared/prompts/keepalive.md` — keepalive ping prompt (a prompt dir may hold an executable `keepalive.sh` instead, run per session: see [Keepalive prompt scripts](#keepalive-prompt-scripts))
- `shared/prompts/background.md` — background work prompt
- `shared/prompts/reflection.md` — reflection pass prompt (memory + skill formation; interval, session-end, and compaction)
- `shared/prompts/memory-consolidation.md` — MEMORY.md consolidation prompt

### `[memory]`

Memory system (full-text search over markdown files + conversation history).

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `search_backend` | string | `"bleve"` | Search backend: `"fts5"` (SQLite FTS5) or `"bleve"` (blevesearch/bleve). |
| `reindex_debounce` | string | `"0s"` | Delay before reindexing after file changes. Go duration format. |
| `conversation_weight` | float | `0.1` | Weight multiplier for conversation search results (0.0–1.0). Lower = conversation appears further down in results. FTS5 only — bleve does not index conversations. |
| `search_limit` | int | `20` | Maximum number of search results to return. |
| `sweep_interval` | string | `"0"` | Periodic full reindex interval. Catches files added via git, rsync, or other mechanisms that bypass fsnotify. Go duration format. `"0"` (default) disables — fsnotify catches changes. First sweep runs 30s after startup when non-zero. |

When set, creates databases in the data directory (`$HOME/data/` by default): `memory.db` (FTS5), `memory.bleve/` (bleve), `reminders.db`, `scratchpad.db`. Only the active backends' databases are created.

When multiple backends are active, the `memory_search` tool exposes a `backend` parameter so the agent can choose which to query. When only one is active, the parameter is hidden.

#### `[[memory.sources]]`

Multiple memory sources with weighted relevance.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `name` | string | required | Unique identifier (e.g. `"canonical"`, `"code"`, `"docs"`). |
| `dir` | string | required | Directory path to index. |
| `weight` | float | `1.0` | Weight multiplier for search ranking (0.0–1.0). Higher = more relevant. |
| `kind` | string | `""` | `""` (memory notes) or `"wiki"`: current facts, additive (an agent's wiki entry does not replace its default source), `_meta/` and the root `index.md` not indexed, footnotes stripped, never recency-boosted; an agent with a wiki source has JIT memory search only the wiki, its dated files of the last `[jit_memory] recent_dated_days` days and conversation history ([MEMORY.md](MEMORY.md#wiki-sources-3335)). |

Example:
```toml
[[memory.sources]]
name = "canonical"
dir = "/home/foci/character/memory"
weight = 1.0

[[memory.sources]]
name = "docs"
dir = "/home/foci/project/docs"
weight = 0.5
```

Per-agent memory sources (`[[agents.memory.sources]]`) are documented in [Agent-Only: Memory](#memory).

An edit to `[[memory.sources]]` or `[[agents.memory.sources]]` (add, remove, or any key of an entry) applies live, with no restart (#3337): each affected memory index indexes the new set in the background, one index at a time, drops the documents of a removed source, and only then searches the new set. The log line `memory sources applied live` marks each index, and `memory source "<name>" indexed live` each added source. A failed re-index logs `memory sources not applied` with the reason, and that index keeps its old sources. Two cases still need a restart, and the edit says so: a process that started with memory search off, and per-agent sources in a process that started with one shared index. The `Indexed sources` list in an agent's environment prompt stays as it was at start.

### `[[tts]]`

Text-to-speech voices. Each entry has a `priority`, and a speech request tries the voices **highest priority first** (#2974). Entries with the same priority (unset is `0`) keep their config order, so a config with no priorities tries its entries top to bottom. An agent can put voices ahead of that order with `voice.tts` and `voice.tts_order` (see [Voice](#voice)).

A voice whose conditions are not met is **skipped** with no call to the provider: a text longer than its `max_chars`, or over Google's 5,000-byte limit. A voice that **fails** (a rate limit, a quota, a dead endpoint, a missing key) is left at once for the next one, and foci logs a warning; a skip is not logged as a warning. There is no retry or wait: a spoken reply is live, so a provider that asks for a delay is passed over, not waited out. If every voice is skipped or fails, the reply is delivered as text only.

foci auto-registers a built-in, key-less `edge-tts` voice under the id `edge-tts` whenever at least one `[[tts]]` entry is configured, and tries it after every configured voice. Declare a `[[tts]]` entry with `id = "edge-tts"` to replace the built-in, for example to pin a voice or to give it a priority.

**`fallback` is retired.** Before #2974 each entry named one `fallback` entry, forming a chain. The key is still accepted, so an old config loads, but it changes nothing: foci logs a warning at load that names the order now used. `fallback = ""` no longer stops a voice's chain. Set `priority` instead, and remove `fallback`.

`[[tts]]` applies live when changed with `/config set`, `foci config set` (the whole array, `tts`, or one entry, `tts[<id>]`) or the app's config editor (#2946): adding, removing or reordering an entry, or changing any of its keys, reaches the next speech request with no restart. A speech request already in progress finishes with the voices it started with. A connected app gets the new voice list for read-to-me at once: the change re-sends `hello` to every app socket. A hand edit to foci.toml still needs a restart.

In the app's config editor each voice is a card with every key below except the retired `fallback`, and `replacements` is edited as word pairs. Cards can be added, removed and moved up or down (list order only breaks priority ties). A save rewrites only the voices that changed, so the others keep their layout and comments; a voice that is edited loses a `fallback` key it still carries. The editor keeps the file's layout: `[[tts]]` blocks stay blocks, and a one-line `tts = [...]` stays one line.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `id` | string | `""` | Lookup key for agent overrides. |
| `format` | string | `""` | Provider format: `"openai"`, `"google"` (Google Cloud Text-to-Speech) or `"edge-tts"`. |
| `endpoint` | string | `""` | API endpoint URL (ignored for edge-tts). For google, `""` means `https://texttospeech.googleapis.com/v1/text:synthesize`. |
| `model` | string | `""` | Model name (ignored for edge-tts and google: a Google voice name picks its type). |
| `voice` | string | `""` | Voice name (format-specific). `""` defaults to `"alloy"` for OpenAI and `"en-GB-Neural2-B"` for google. A google voice name such as `"en-GB-Neural2-D"` also gives the language (`en-GB`). |
| `rate` | float | `0` | Speed multiplier: `1.3` = 30% faster, `0.8` = 20% slower. `0` means omit/default. Sent to the endpoint (`speed` for openai, `--rate` for edge-tts) unless `local_speed_control` is set. |
| `secret` | string | `""` | Secret name in secrets.toml (e.g. `"groq.api_key"`). If empty, auto-detected from endpoint hostname. Set it for google: a Google Cloud API key with the Text-to-Speech API enabled. |
| `command` | string | `"edge-tts"` | Binary for edge-tts format. |
| `response_format` | string | `"wav"` | Audio format for OpenAI-compatible APIs: `"mp3"`, `"wav"`, `"opus"`, `"aac"`, `"flac"`. Groq only supports `"wav"`. For google: `"mp3"` (the default there), `"wav"` or `"ogg"` (Opus); any other value is refused at load. |
| `replacements` | map | `{}` | Word replacements applied to text before synthesis. Case-insensitive whole-word matching; preserves original case pattern. Example: `{ foci = "foki" }`. |
| `priority` | int | `0` | Order in which voices are tried: highest first. Equal priorities keep config order. Negative values are allowed. |
| `fallback` | string | — | Retired (#2974): accepted but not read, with a warning at load. Use `priority`. |
| `max_chars` | int | `0` | Longest text this voice takes, in characters (Unicode code points), counted on the text it would receive: after speech clean-up and word replacements. A longer text skips the voice with no provider call and goes to the next one. `0` means no limit. Applies to voice replies, voice notes and the app's Speak. Example: `200` on Groq Orpheus. |
| `local_speed_control` | bool | `false` | For an endpoint that ignores the speed it is sent (Groq Orpheus): foci leaves `speed` out of the request and applies `rate` itself, time-stretching the returned clip with pitch kept. The stretch is ffmpeg's `atempo` filter when `ffmpeg` is on foci's PATH; without it (or if it fails) foci uses its built-in stretch, which needs no binary but sounds worse, and logs a warning at load and on each clip. `openai` format with a `wav` response only; anything else is refused at load. If the clip is not 16-bit PCM WAV it plays at its own rate, with a warning. |

**Google Cloud Text-to-Speech** (`format = "google"`). Neural2, WaveNet, Standard and Chirp 3 HD voices all go through this format; the voice name picks the type. The rate is sent to Google, which takes 0.25 to 2.0: foci clamps a rate outside that range, with a warning. Google takes at most 5,000 bytes of text per request; a longer text skips the voice with no call, like `max_chars`. Example:

```toml
[[tts]]
id = "neural2"
format = "google"
voice = "en-GB-Neural2-B"
secret = "google_cloud.api_key"
max_chars = 4500
```

### `[[stt]]`

Speech-to-text provider entries. Multiple entries are supported; the first batch entry is the default. Agents override by id via `stt = "id"` in their config.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `id` | string | `""` | Lookup key for agent overrides. |
| `format` | string | `""` | Provider format: `"openai"` (batch: transcribes an uploaded recording) or `"deepgram-flux"` (streaming: the app's hands-free voice input, #3018). |
| `endpoint` | string | `""` | API endpoint URL. `deepgram-flux`: empty = `wss://api.deepgram.com/v2/listen`. |
| `model` | string | `""` | Model name (e.g. `"whisper-large-v3"`). `deepgram-flux`: empty = `flux-general-en` (or `flux-general-multi`). |
| `secret` | string | `""` | Secret name in secrets.toml. If empty, auto-detected from endpoint hostname. |
| `replacements` | map | `{}` | Word replacements applied to transcribed text after transcription. Case-insensitive whole-word matching; preserves original case pattern. Example: `{ foki = "foci" }` (reverse of TTS replacements). |

API keys are resolved via the `secret` field or auto-detected from the endpoint hostname (e.g. `https://api.groq.com/...` → `groq.api_key` in secrets.toml; a `deepgram-flux` entry → `deepgram.api_key`). The `/voice` WebSocket endpoint is enabled via `[http] ws_enabled = true`.

**Hands-free voice input (`deepgram-flux`, #3018).** A streaming entry is never a batch provider: it is not in the `stt =` choice and never the default, even when listed first. The first streaming entry that has a key turns on the app's hands-free voice input: the app streams its microphone to foci (`/app/stt/stream`), foci relays it to Deepgram Flux (the key stays on the server), the words show as they are heard, and when Flux reports the end of the turn the text is sent as the user's message, with the entry's and `[voice] stt_replacements` applied. With no key, one warning (at startup, or when the entries are rebuilt) and the app records and uploads as before. The end-of-turn settings are `[voice] stream_*` (below), read at each stream, so they apply live.

**Live (#3042).** Adding, removing or changing a `[[stt]]` entry with `foci config set` (`stt`, `'stt[<id>]'`, `'stt[<id>].<key>'`) or the app config editor applies with no restart: the next upload is transcribed by the new batch entry, and the first streaming entry with a key turns hands-free voice input on or off for the next stream (connected apps get a fresh `hello` with the new capabilities at once). A transcription or a stream already running finishes on the provider it started with. A key added, changed or removed in secrets.toml for an existing entry applies at that entry's next use, with no `[[stt]]` edit: the entries are rebuilt when a key differs from the one they were built with. A connected app learns that hands-free voice became available through a key edit alone at its next connect. A hand edit to foci.toml needs a restart, as for every live key.

```toml
[[stt]]
id = "flux"
format = "deepgram-flux"   # key: deepgram.api_key
```

### `[bitwarden]`

Your Bitwarden vault. The login is not configuration: you enter it in the foci app with `/bitwarden setup`. See [BITWARDEN.md](BITWARDEN.md).

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `server_url` | string | — | Address of your Bitwarden or Vaultwarden server, `https://` included. `/bitwarden setup` logs in to it. Live; a change needs a new set-up. Global only: one vault per host. |

On a Mac with [the protected gateway](BITWARDEN.md#the-protected-gateway), this key and `[browser]`'s `logins` come from `/Library/foci/settings.toml`, which only root can change, `executable_path` is always root's copy of Chrome, and `foci.toml`'s values for them are ignored with a warning.

### `mcp.toml`

Separate config file in the same directory as `foci.toml`. Defines MCP server connections. Missing file = no MCP servers (no error). The file is re-read on every MCP tool call, so changes take effect without restarting.

```toml
[[servers]]
name = "filesystem"
command = "npx"
args = ["-y", "@modelcontextprotocol/server-filesystem", "/home/user/docs"]

[[servers]]
name = "remote"
url = "https://mcp.example.com/sse"
agents = ["research", "assistant"]
```

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `name` | string | required | Unique server name (used in tool calls). |
| `command` | string | `""` | Command to start a stdio MCP server. Mutually exclusive with `url`. |
| `args` | string[] | `[]` | Arguments passed to `command`. |
| `env` | string[] | `[]` | Extra environment variables (`KEY=VALUE`). |
| `url` | string | `""` | HTTP endpoint for Streamable HTTP MCP server. Mutually exclusive with `command`. |
| `agents` | string[] | `[]` | Agent IDs that can use this server. Empty = all agents. |

### `[environment]`

Environment block injected as the first system prompt block, providing the agent with runtime context (workspace, paths, messaging platform, message metadata format).

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `enabled` | bool | `true` | Inject environment block as the first system block. `false` disables. |
| `docs_path` | string | `"shared/docs"` | Path to platform docs directory. Shown in environment block. Relative paths resolve against `$HOME`. |

When enabled, a text block is programmatically built at startup and prepended before character files. It contains:

- **Workspace** — workspace path, agent ID, platform URL, docs path (if configured), messaging platform
- **Paths** — config file, log directory
- **Message Metadata** — documents the `[meta]` header fields (time, gap, model, prev_cost, prev_tokens)
- **Session Structure** — lists character files and explains what the human can/cannot see

The block is built once per agent at startup from config values — no runtime overhead. It does not include secrets, character identity, or skill lists (those have their own blocks).

### `[resources]`

System resource monitoring.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `memory_guard_enabled` | bool | `true` | Enable the system memory guard. Monitors total RSS of all the foci user's processes, warns and kills under memory pressure. |
| `memory_guard_interval` | string | `"60s"` | Check interval. Go duration format. `"0"` turns the guard off. |
| `memory_warn_percent` | int | `25` | Warn threshold as % of total RAM. |
| `memory_kill_percent` | int | `40` | Kill threshold as % of total RAM. |
| `memory_kill_after` | string | `"60s"` | How long usage and pressure must both stay over their thresholds before a kill. The guard then checks more often than `memory_guard_interval` (six times in this period). One reading under a threshold starts the count again. `"0"`: the first reading kills. |
| `memory_kill_min_percent` | int | `10` | Smallest process the guard kills, as % of total RAM, counting swapped and compressed memory. With no process this large it warns once instead: ending a small test run or build only makes it run again. `0`: any size. |
| `memory_pressure_threshold` | float | `10.0` | Memory pressure required before the guard warns or kills. Linux: PSI `avg10`. macOS: normal = 0, warning = 5, critical = 100. |
| `goroutine_monitor_enabled` | bool | `false` | Warn in the log when `runtime.NumGoroutine()` exceeds `goroutine_monitor_threshold` (a possible leak). Off by default (#2649): the auto threshold flapped on small hosts. Applies live. Process-global. |
| `goroutine_monitor_interval` | string | `"60s"` | Goroutine count check interval. Set to `"0"` to remove the monitor entirely (then `goroutine_monitor_enabled` has no effect until a restart with a non-zero interval). Go duration format. |
| `goroutine_monitor_threshold` | int | `0` (auto) | Warn when `runtime.NumGoroutine()` exceeds this value. `0` = auto: `30 + 25×agents + 5×telegram_bots`. |

All `memory_*` settings apply live; a change restarts the `memory_kill_after` count.

The guard kills the foci process that holds the most memory: on Linux any process of the foci user, on macOS only a descendant of foci-gw. The message gives the time of the kill and the process's age, and names its command line (secrets redacted, cut at 300 characters), its working directory and the session it was started for.

### `[debug]`

Developer and debugging knobs. All off by default.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `log_api_key_suffix` | bool | `false` | Log the last 4 characters of API keys at DEBUG level on each provider API call. Applies to all providers (Anthropic, OpenAI, Gemini, voice) and secrets used in `http_request` tool calls. Useful for diagnosing which credential is being used when multiple keys are configured. |
| `messages_in_log` | bool | `false` | Log user message content to the event log. When `false`, messages are logged at DEBUG level with no content for privacy. When `true`, messages are logged at INFO level with content (truncated to 100 chars). Per-agent override via `[agents.debug]`. |
| `enable_pprof` | bool | `false` | Expose the `net/http/pprof` profiling endpoints under `/debug/pprof/*` on the gateway HTTP server. Off by default — they allow CPU/heap profiling and goroutine dumps, so enable only when actively profiling. Process-global (top-level `[debug]` only). |


### `[models.*]`

Named model definitions with per-model settings. Each section defines an alias and its parameters. Aliases can be used anywhere a model is referenced (groups, fallbacks, `/model` command).

```toml
[models.glmturbo]
model = "openrouter/z-ai/glm-5-turbo"
thinking = true
effort = "high"
enable_keepalive = true
context = "202k"

[models.kimi]
model = "openrouter/moonshotai/kimi-k2.5"
thinking = true
enable_keepalive = true
```

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `model` | string | *(required)* | Full `developer/model_id` string |
| `endpoint` | string | `""` | Explicit endpoint override (empty = auto-detect from developer) |
| `thinking` | string/bool | `""` | Thinking mode: `"adaptive"`, `"off"`, `true`, `false` |
| `effort` | string | `""` | Effort level: `"low"`, `"medium"`, `"high"` |
| `speed` | string | `""` | Speed mode: `"fast"` or empty |
| `context` | int/string | `0` | Context window size in tokens (e.g. `262000` or `"262k"`) |
| `enable_keepalive` | bool | `nil` | Enable keepalive pings (`nil` = auto-detect from developer) |
| `cache_ttl` | string | `""` | Cache TTL as Go duration. For Anthropic: `"5m"` or `"1h"` (sent as cache control TTL, also drives keepalive interval). For Gemini: any Go duration (context cache TTL, `"0"` disables). Empty = auto-detect from developer defaults. Also the cache lifetime foci assumes for this model everywhere: the app's warmth indicator and the keepalive "already expired, don't warm" ceiling both read it first, then the delegated backend's own lifetime (Claude Code 1h, codex 1h). |
| `cache_strategy` | string | `""` | Cache marker strategy (Anthropic only): `"auto"` (top-level, API decides breakpoints) or `"explicit"` (manual breakpoints on system prompt and second-to-last message). Empty = `"auto"`. |

**Model defaults hierarchy:** Per-model settings (thinking, effort, speed) act as defaults for any session using that model. Session-level overrides via `/thinking`, `/effort`, `/speed` take precedence. Clearing a session override (e.g. `/effort none`) reverts to the model default.

**Live edits (#3439).** Adding, changing or removing a `[models.*]` entry applies without a restart, so a group can point at a model added in the same session (see `[groups]` below for when each agent picks it up).

### `[[modelinfo]]`

Model registry overrides — pricing, capabilities, and context window for models not in the built-in registry, or partial overrides of existing ones. Each `[[modelinfo]]` block defines one model entry.

The `id` can be a bare model ID (e.g. `claude-haiku-4-5`) or a provider-prefixed ID (e.g. `zai-coding-plan/glm-5.2`). Provider semantics:

- **Bare id** — writes to the providerless (`""`) entry. Affects ALL lookups for that model, regardless of provider. This is how you override a built-in model's pricing for everyone.
- **Provider-prefixed id** — writes to a provider-specific entry. Only affects lookups that carry that provider prefix (e.g. `Cost("openrouter/gemini-2.5-flash")` — but NOT `Cost("gemini-2.5-flash")`). Use this when the same model has different pricing from different providers.

**For new models** (id not in the built-in registry), `context_window`, `input_per_1m`, and `output_per_1m` are required. Capability flags default to `false` and cache pricing to `0.0` when omitted.

**For overrides** (id matches a built-in registry entry), only the fields you specify are changed — the rest keep their built-in values. All fields are optional except `id`.

```toml
# Full definition of a new model (bare id)
[[modelinfo]]
id = "my-custom-model"
context_window = 200000
can_effort = false
can_thinking = false
can_speed = false
can_caching = false
input_per_1m = 1.00
output_per_1m = 5.00
cache_read_per_1m = 0.10
cache_write_per_1m = 1.25

# Partial override of a built-in model (bare id → affects all lookups)
[[modelinfo]]
id = "claude-haiku-4-5"
input_per_1m = 0.80
output_per_1m = 4.00

# Provider-specific entry (only matches lookups with the provider prefix)
[[modelinfo]]
id = "zai-coding-plan/glm-5.2"
context_window = 1000000
can_thinking = true
input_per_1m = 0.0
output_per_1m = 0.0
```

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `id` | string | *(required)* | Model ID, optionally provider-prefixed (e.g. `claude-haiku-4-5` or `openrouter/gemini-2.5-flash`). Bare id overrides/crates the providerless entry (all lookups); prefixed id creates a provider-specific entry (prefixed lookups only) |
| `context_window` | int | *(required for new)* | Context window size in tokens |
| `can_effort` | bool | `false` | Whether the model supports `output_config.effort` |
| `can_thinking` | bool | `false` | Whether the model supports thinking/reasoning |
| `can_speed` | bool | `false` | Whether the model supports fast mode (`speed: "fast"`) |
| `can_caching` | bool | `false` | Whether the model supports explicit TTL-bounded prompt caching |
| `input_per_1m` | float | *(required for new)* | Cost per 1M input tokens in USD |
| `output_per_1m` | float | *(required for new)* | Cost per 1M output tokens in USD |
| `cache_read_per_1m` | float | `0.0` | Cost per 1M cache-read tokens in USD |
| `cache_write_per_1m` | float | `0.0` | Cost per 1M cache-write tokens in USD |

Live-updatable when edited through the app's config editor: the change takes effect immediately and logs `applied modelinfo live`. There is no file watcher, so a hand edit of `foci.toml` takes effect on the next restart.

### `[groups]`

Model group assignments, call site overrides, and fallbacks. Group names are arbitrary string keys; values are `developer/model_id` strings or `[models.*]` alias names.

The three built-in groups are `powerful` (required), `fast`, and `cheap`. `fast` and `cheap` default to `powerful` when unset. You can also define custom groups.

```toml
[groups]
powerful = "haiku"
fast = "haiku"
cheap = "haiku"
reasoning = "opus"      # user-defined group
```

**`[groups.calls]`** — Override which group a specific call site uses. Keys are call site names, values are group names (including user-defined ones).

Default call site → group assignments:

| Group | Call sites |
|-------|-----------|
| **powerful** | `chat`, `spawn-clone`, `background`, `compaction`, `memory-capture`, `memory-consolidate` |
| **fast** | `spawn-raw`, `spawn-character` |
| **cheap** | `spawn-explore`, `summarize-tool`, `summarize-file`, `prompt-diff` |

Ungrouped call sites (`keepalive`) always use the session model regardless of group configuration.

**`[groups.fallbacks]`** — Automatic model failover on transient errors. When a model returns 529 (overloaded), 5xx (server error), or times out (`context.DeadlineExceeded`), the agent automatically retries the request with the configured fallback model. Fallback is per-request — the primary model is always tried first on the next turn.

Keys and values are `developer/model_id` strings. Chains are supported (e.g., opus → sonnet → haiku) up to a maximum depth of 3. Cycles are detected and broken at startup.

Not triggered by: 401 auth errors, 400 bad requests, 429 rate limits.

```toml
[groups.fallbacks]
opus = "sonnet"                                          # name → name
sonnet = "haiku"                                         # chains: opus → sonnet → haiku
"google/gemini-2.5-pro" = "anthropic/claude-sonnet-4-6"  # cross-endpoint fallback
```

**Live edits (#3439).** A change to any `[groups]` key (a group, `calls`, `fallbacks`, global or per-agent) applies without a restart. Each API agent's next turn and side call use it: a session with no `/model` override moves to the new chat model, and fallbacks, per-model defaults and the summary/spawn groups follow. A turn already running finishes on its current model. Delegated agents (claude-code, codex, opencode) keep the model in their `backend_config`; for them a group edit changes only side calls that resolve through the groups, such as the app's fast-summary target. `foci config set` prints this on a `live:` line. A group that names a model that does not resolve (no `[models.*]` entry and not `developer/model_id`), or a `calls` entry that names no defined group, is refused at load and by `foci config set`.

All `[groups]` keys can be overridden per-agent via `[agents.groups]`. Per-agent group values override global; `calls` and `fallbacks` maps are merged (per-agent keys win).

```toml
[[agents]]
id = "research"
[agents.groups]
powerful = "anthropic/claude-opus-4-6"  # this agent uses opus instead of global powerful
cheap = "google/gemini-2.5-flash"       # different cheap model for this agent
[agents.groups.fallbacks]
opus = "google/gemini-2.5-pro"          # override global fallback for this agent
```

### `[endpoints]`

Named API endpoints. Built-in defaults (anthropic, gemini, openai, openrouter) are populated automatically if not present. Users can override built-ins or add custom endpoints.

Three independent concepts drive model routing:

| Concept | Example | Determines |
|---------|---------|------------|
| **Endpoint** | `openrouter` | Base URL, API key |
| **Wire format** | `anthropic`, `openai`, `gemini` | Which client serializes the request |
| **Model ID** | `claude-opus-4-6` | String passed in the API call |

Format is auto-inferred from model name: `claude-*` → anthropic, `gemini-*` → gemini, `gpt-*`/`o3*`/`o4*` → openai. Unknown models fall back to openai.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `format` | string | `""` | Wire format for single-format endpoints: `"anthropic"`, `"openai"`, or `"gemini"`. |
| `url` | string | `""` | Base URL. Empty uses SDK default. |
| `anthropic_url` | string | `""` | Anthropic-format URL for multi-format endpoints. |
| `openai_url` | string | `""` | OpenAI-format URL for multi-format endpoints. |
| `gemini_url` | string | `""` | Gemini-format URL for multi-format endpoints. |
| `api_key` | string | `""` | Secret name in secrets store (e.g. `"openrouter.api_key"`). |
| `http_timeout` | string | varies | HTTP timeout. Go duration format. Default `"120s"` for most endpoints, `"600s"` for anthropic (extended thinking). |
| `max_in_flight` | int | `0` | For a local model server: how many of foci's calls to this endpoint run at once. Calls over the cap wait in foci, in priority order (see "Call priority" below). `0`, the default, turns the dispatch off: no cap, no priority, calls go straight out. Set it to the server's parallel slots (Ollama runs one request at a time unless `OLLAMA_NUM_PARALLEL` says otherwise, and does not report it over its API). Ignored for OpenRouter. |
| `zero_cost` | bool | `false` | For a local model server: every model on this endpoint is free. foci books each call it sends to the endpoint at $0 in the cost ledger (not as unpriced, cost unknown), and does not warn that the model has no pricing or alarm `invModelNotInTable` for it. The ledger keeps the real model name. Applies to the calls foci itself sends to `[endpoints]` (direct-API agents, compaction, summaries, spawns, fast summaries); the Claude Code, codex and opencode backends do not use `[endpoints]`. |
| `keepalive.enabled` | bool | unset | Set `false` to turn keepalive off for every session whose model runs on this endpoint, overriding the agent and global `[keepalive] enabled` and `[models.*] enable_keepalive` (see [Keepalive](#keepalive-keepalive--agentskeepalive)). Meant for a local model server, which has no paid prompt cache to keep warm. Unset or `true`: the agent and global settings decide; `true` does not turn keepalive on. Write it as `keepalive.enabled = false` in `[endpoints.<name>]` or as `enabled = false` in an `[endpoints.<name>.keepalive]` sub-table. API agents only: a Claude Code, opencode or codex agent's backend runs its own model, not a foci endpoint. |
| `instruction_role` | string | `"developer"` | OpenAI format only: the message role that carries the system prompt, `"developer"` or `"system"`. Any other value fails config load. Some OpenAI-compatible servers drop the developer role and still return success, so the model runs with no system prompt: Ollama's Qwen renderer does this. Set `"system"` for such an endpoint. |

Built-in endpoint defaults:
- `anthropic` — `format = "anthropic"`, `api_key = "anthropic.api_key"`, `http_timeout = "600s"`
- `gemini` — `format = "gemini"`, `api_key = "gemini.api_key"`, `http_timeout = "120s"`
- `openai` — `format = "openai"`, `api_key = "openai.api_key"`, `http_timeout = "120s"`
- `openrouter` — multi-format (`anthropic_url` + `openai_url` both set to `https://openrouter.ai/api/v1`), `api_key = "openrouter.api_key"`, `http_timeout = "120s"`

Example custom endpoint:
```toml
[endpoints.local]
format = "openai"
url = "http://localhost:8080/v1"
api_key = "local.api_key"
```

Then use it: `model = "local/my-fine-tuned-model"`.

Clients are lazy-initialized on first use — endpoints that are never referenced don't create connections.

**Thinking models (#3026).** The fast-summary calls (pin labels, Stop-view summaries, chat names, chat sections) send `reasoning_effort: "none"`, so a thinking model such as qwen3 on Ollama answers at once instead of using its small answer budget for reasoning. An endpoint that refuses the field (HTTP 400 naming it) gets the call again without it, and later calls to it leave it out until the next config edit.

**Call priority (#3019).** On an endpoint that sets `max_in_flight` above 0 (a local model server; not OpenRouter), foci orders its own calls by priority. Every other endpoint is untouched. High: agent turns a user's message drives (and every agent call not listed below), pin labels, Stop-view step summaries. Medium: automatic chat names and chat sections, and agent turns that automation started: a `foci send` / HTTP `/send` (cron) or a `foci branch` / HTTP `/branch` without `--human`, a webhook, a message from another agent (`send_to_session`), a reminder wake (`foci_remind` wake). Low: background agent turns (keepalive, reflection, memory consolidation, the memory passes, nudge extraction). At most `max_in_flight` calls of any tier run, and the next goes when one returns, highest priority first. Under the cap, a High call is never held by the priority; a Medium call waits while a High or another Medium call runs; a Low call waits while a High or Medium call runs or a Medium call waits. A waiting chat name or sections check is replaced by a newer check of the same chat; a waiting agent turn is never replaced; waits have no time limit. `/status` shows the held calls (the fast-summary load section's "Held by foci" line, and "Endpoint dispatch" for every caller on these endpoints). foci sees only its own calls: other clients of the same model server are invisible to it. With `max_in_flight` matching the server's slots, foci never sends more requests than the server runs at once, so a foci request waits in the server's queue only behind another client's; a low `OLLAMA_MAX_QUEUE` then limits mostly those other clients.

Endpoint changes apply live (no restart) when made with `foci config set` or the app config editor: the next API call to a changed endpoint uses its new `url`, `api_key`, `http_timeout`, `instruction_role`, `max_in_flight` or `zero_cost`, and the next keepalive tick its new `keepalive.enabled`. Calls already running finish on the old settings. An edit that leaves an endpoint unable to build a client (e.g. `api_key` names a missing secret) keeps the old client and logs an error. Removing an endpoint does not stop clients already built for it until a restart. A hand edit to foci.toml still needs a restart.

### `[tools]`

Tool behavior settings (global-only fields). Fields that can be overridden per-agent are in [Global-or-Agent: Tool Behavior](#tool-behavior).

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `temp_dir` | string | `"/var/tmp/foci/tool-results"` | Directory for large tool result files. Under /var/tmp so it survives a reboot; foci removes the files it wrote here (`tool-result-*`, `foci-spill-*`) after 14 days (#3204). |
| `tmux_cols` | int | `300` | Window width (columns) applied via `resize-window` after `tmux new-session`. |
| `tmux_rows` | int | `30` | Window height (rows) applied via `resize-window` after `tmux new-session`. |
| `exec_default_timeout` | int | `30` | Default timeout for exec commands in seconds. |
| `max_spawn_depth` | int | `2` | How deep spawns may nest (#3061), for every spawn mode, backend and agent: a chat is depth 0, its spawn depth 1, that spawn's spawn depth 2. A session may start a spawn only if the new spawn's depth is at most this; a session that may not is not given the spawn tools. A foreground (direct) spawn starts no spawn at any depth (#3081). Depth-mode fan-out trees are not counted. A value below 1 counts as 1. Applies live to the next spawn call and the next session start (a session already running keeps the tools it launched with; a call over the limit is refused). |
| `user_command_timeout` | string | `"15m"` | How long a shell command the user runs from chat (a `!` message, or a code block's run button in the app) may run before it is stopped. Go duration (e.g. `"2h"`); must be positive (an invalid or non-positive value is rejected at load). Same on every backend. Applies live to the next command. |
| `summary_context_turns` | int | `5` | Number of recent conversation turns included as context when auto-summarising oversized tool results. |
| `summary_context_chars` | int | `6000` | Max characters of conversation context sent to the cheap model for auto-summary. |
| `tmux_memory_check_interval` | string | `"5m"` | How often to check tmux server RSS. Go duration format. `"0"` disables monitoring. |
| `tmux_memory_warn` | string | `"10%"` | Warn threshold. Sends Telegram notification. Formats: `"N%"` (% of RAM), `"Nmb"`, `"Ngb"`. |
| `tmux_memory_critical` | string | `"20%"` | Critical threshold. Sends Telegram notification with stronger message. Same formats. |
| `tmux_memory_kill` | string | `"30%"` | Kill threshold. Kills tmux server, notifies, cleans up tool state. Same formats. |
| `tmux_autopilot` | bool | `true` | Auto-unwatch sessions after inactivity notification, auto-watch on send. |
| `tmux_watch_threshold` | string | `"30s"` | Default inactivity watch threshold. Go duration format. |
| `tmux_session_ttl` | string | `"24h"` | Auto-kill idle tmux sessions after this duration of no agent interaction. Go duration format. `"0"` disables. |
| `web_search_max_uses` | int | `0` | Max Anthropic web searches per API call. `0` = unlimited. Only applies when `search_provider = "anthropic"`. |
| `web_search_allowed_domains` | string[] | `[]` | Domain whitelist for Anthropic web search. Mutually exclusive with `web_search_blocked_domains`. |
| `web_search_blocked_domains` | string[] | `[]` | Domain blacklist for Anthropic web search. Mutually exclusive with `web_search_allowed_domains`. |
| `web_fetch_max_uses` | int | `0` | Max Anthropic web fetches per API call. `0` = unlimited. Only applies when `fetch_provider = "anthropic"`. |
| `web_fetch_allowed_domains` | string[] | `[]` | Domain whitelist for Anthropic web fetch. Mutually exclusive with `web_fetch_blocked_domains`. |
| `web_fetch_blocked_domains` | string[] | `[]` | Domain blacklist for Anthropic web fetch. Mutually exclusive with `web_fetch_allowed_domains`. |

The `summary` tool uses the **cheap** model group (call site: `summarize-file`). Configure via `[groups]` cheap or `[groups.calls]` overrides.

Tmux memory monitoring detects runaway memory from long-running tmux sessions (glibc malloc fragmentation). Notifications are sent to agents whose `inject_agent_warnings` is `"off"` — agents with injection enabled already see log warnings in their session.

### `[browser]`

Browser automation tool configuration. Enabled by default. Agents get a `browser` tool that uses accessibility tree snapshots with element refs for interaction.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `enabled` | bool | `true` | Enable browser tool for all agents. |
| `headless` | bool | unset | Unset: as fits the platform. On Linux the browser is a normal one with a window, on a virtual screen (1440x900) that nobody sees and that foci starts and stops with it. This needs `Xvfb` (package `xvfb`); without it the browser runs headless, and the log and the `start` result say so. On macOS a window would open on your own screen, so the browser is headless there, and describes itself as the Chrome it is. `true`: always headless; some sites refuse that. `false`: a window on your own screen, to watch it (on Linux with no display, the virtual one). |
| `timeout_sec` | int | `30` | Default timeout for page operations in seconds. |
| `executable_path` | string | `""` | Path to Chrome/Chromium binary. Empty runs go-rod's pinned Chromium build from `$HOME/.cache/rod/browser`, downloading it on first launch if absent. An installed Chrome or Chromium (e.g. `/usr/bin/chromium`) is never auto-detected; set this key to use one. The pinned Chromium cannot play H.264 or AAC, so most site video players fail in it; point this key at Chrome or Chrome for Testing to play them. The pinned build is Chromium 128 (2024), and some sites refuse a browser that old (Sports Direct's sign-in does); an up-to-date system browser gets through. |
| `dom_stable_sec` | float | `1.0` | DOM stability check interval in seconds before capturing auto-snapshots. |
| `dom_stable_diff` | float | `0.2` | DOM change threshold (0.0–1.0) for stability detection. Lower = stricter. |
| `logins` | bool | `false` | Let the agent log in, sign up and pay on websites with your Bitwarden vault. You approve each saved login and each card in the foci app; the agent never sees a password or a card number. Needs `/bitwarden setup`. See [BITWARDEN.md](BITWARDEN.md). Live. |
| `login_approval_timeout` | duration | `"30m"` | How long a login approval waits for your answer. Live. |

Per-agent override: each key under `[agents.browser]` overrides the same key under `[browser]`.

Example:
```toml
[browser]
enabled = true
timeout_sec = 30
```

Every browser starts with a new, empty profile, deleted when it ends. What sites store (cookies, site data, the page cache) stays in the browser's memory and is never written to it. Files that a site gives to download go to `~/Downloads` of the user foci runs as. The sites of remembered Bitwarden logins stay signed in all the same ([BITWARDEN.md](BITWARDEN.md)). Websites see the language of the environment foci runs in: `LANG` on Linux, the system's language on macOS.

### `[permissions]`

Controls foci-level auto-approval of delegated backend permission requests. When a delegated coding agent (e.g. Claude Code) requests permission for a tool invocation, foci checks these rules before prompting the user. Matched requests are auto-approved silently with an INFO log entry.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `auto_approve` | string[] | `[]` | Patterns to auto-approve. Format: `"ToolName"` (any input) or `"ToolName:pattern"` (match input). See below for pattern matching and Bash safety details. |
| `auto_approve_common_readonly` | bool | `true` | Enable built-in allowlist of read-only tools (Search, Glob, Grep, Read, WebSearch, WebFetch) and safe shell commands (ls, cat, grep, jq, read-only git subcommands, etc.). Adding read-only git (#2734) means a session that can write a repository's `.git/config` without a prompt (every delegated agent's workspace rule) can plant a program that an approved `git status`/`diff`/`log -p` runs; see `autoapprove.ReadonlyGitRule`. |
| `auto_approve_common_safe_write` | bool | `false` | Enable built-in allowlist of side-effecting commands that are typically low-risk for a coding agent: `curl`, `wget`, `mkdir`, `touch`. **Opt-in** — see the warning below. |
| `prompt_ttl` | duration | `3h` | How long an unanswered interactive prompt (permission request, AskUserQuestion) stays live. On expiry it is resolved as a denial/cancel — so a turn blocked waiting on it doesn't orphan — and its message is edited to show it expired. **Effective value is `min(prompt_ttl, idle timeout)`** — it starts at `[sessions] idle_timeout` when set, else the delegated-backend default (`agent.DefaultIdleTimeout`, 3h), and a configured value only ever *lowers* it, so setting anything above the idle timeout has no effect. A prompt must never outlive the backend waiting on it; the idle reaper clears the prompt anyway when it closes that backend. |
| `substitutability_check` | string | `"auto"` | Global only. Whether the substitutability check below applies: `"on"` always, `"off"` never, `"auto"` only when foci **cannot** replace its own executable. When foci can (every single-user install, including every macOS install), its agents run as the same user and could already rewrite foci, its config and its allowlist, so vetoing a writable `gh` protects nothing; `auto` then turns the check off and logs one INFO line at startup (and one line in `foci check config`) naming the binary and the reason. It stays off on a Mac whose `foci-gw` is root's ([the protected gateway](BITWARDEN.md#the-protected-gateway)): the allowlist is still the agents' to rewrite there. A Linux install keeps it: `foci-gw` is root-owned in `/usr/local/bin`. If `os.Executable` fails, `auto` keeps the check on. |

Rules from global `[permissions]` and per-agent `[[agents]].permissions` are combined (union) — both sets apply. Both bools follow standard cascade (per-agent overrides global).

> **⚠ A command foci could substitute is never auto-approved** (unless `substitutability_check` turns the check off; see above). An allowlist entry is only as
> trustworthy as the binary behind it, so the executable behind every Bash command is checked **at the
> moment it is approved** — not once at startup — and the approval is refused if any of these hold:
>
> 1. the executable file is writable by the foci process;
> 2. the directory holding it is writable — the file can be unlinked and replaced, so a read-only file
>    in a writable directory is *not* protected;
> 3. for a **bare command name** (`git *`, `sqlite3 *`), the `PATH` search is performed and tests 1 and
>    2 are applied to the executable that actually wins.
>
> Rationale: approving such an entry does not approve the command you read, it approves whatever runs
> under that name at run time, and the agent can change that *after* the gateway starts. Checking at
> match time is what makes this a control rather than a report: a shadow planted mid-session is caught
> on the next command, with no restart or config reload. A refused command is not denied — it simply
> falls through to a normal approval prompt.
>
> The check applies **regardless of which rule matched**, including the built-in read-only group. The
> question "can this binary be swapped" does not depend on the provenance of the rule that allowed it.
>
> **Startup additionally drops** any `auto_approve` entry that already fails the test, with a warning
> naming it. That is hygiene, not the control — it reports an entry that would never have matched
> anyway. The entry stays in the config file; it is ignored, not rewritten. Startup and
> `foci check config` (run as the service user) also name each **built-in group command** (read-only,
> safe-write) that will be vetoed — once per group and command, and only when some agent the groups
> are live for has the group enabled: a delegated backend that still asks for approval (an API agent
> never receives the groups, and `skip_permissions` never prompts, so neither can stop
> auto-approving) — with the group, the command, the reason and the path; a vetoed built-in
> otherwise just falls through to an approval prompt with no line anywhere saying so. And
> `foci check config` adds a summary line with the count and the sorted command names, config entries
> and built-ins together.
> `foci check config` does not check any of this when run as root (root's `access(2)` says every file
> is writable, and it never sources the rc file as root) or when the shell env file, or any
> directory on its path, is writable by anyone other than the invoking user and root — not
> group-writable (a shared home is the common case), not world-writable, not another user's, not
> reached through a symlink, with no `..` component in the path (`..` resolves after symlinks, so
> the written path can hide the directory the file really lands in), and not a relative path (a bare
> name is searched on `PATH`, and any other relative path resolves against the daemon's
> `WorkingDirectory`, not the check's cwd — give an absolute or `~/` path); it prints one warning
> saying so instead.
> A configured shell env file that is missing, or that cannot be sourced, does not stop the check:
> startup gets no overlay from it either, so the verdicts agree — but `foci check config` says in one
> warning that the PATH it judged has no rc overlay.
>
> **A writable `PATH` directory that does not contain the command is deliberately NOT a finding.** It
> describes a shadow that *could* be created, not one that exists. Reporting it would drop working
> entries en masse — one writable `~/.local/bin` early on `PATH` would invalidate every bare-name rule —
> and a warning that fires on a hypothesis is one operators learn to ignore. If the shadow is ever
> created it becomes the `PATH` winner, and the check catches it on the next startup.
>
> Exempt: **Read/Edit/Write entries** (they name data, not code), **bash builtins** (`cd`, `echo`,
> `test` — the shell resolves these before searching `PATH`, so no planted file can shadow them),
> **glob tokens** (`foci_*` names no single file), and relative paths (no cwd exists at
> config-load time). The built-in readonly/safe-write groups are NOT exempt: the match-time veto
> covers them like any other rule — which is exactly why startup and `foci check config` report the
> built-in commands it will refuse.
>
> `PATH` is read from the operator population (`execguard.Live()` → `procx.PathDirs` for the
> operator) — the environment captured from the operator's rc file and handed to every agent shell
> — so the check searches the same `PATH` those shells search; it is read at check time, never
> captured once at startup.

> **⚠ Safe-write rules are not path-scoped.** Unlike `Edit`/`Write` rules, which can be pinned to a workspace (`Edit:/path/to/workspace/*`), Bash-command rules are prefix-matched on the command string. Enabling `auto_approve_common_safe_write` means `mkdir ./build` and `mkdir /etc/foo` are both auto-approved — the allowlist trusts the agent not to target paths outside its workspace. Leave this off unless you've reasoned about that trust boundary for your deployment.

Delegated backends also auto-approve workspace Edit/Write access (scoped to the agent's workspace directory).

#### Pattern matching

Each rule is `"ToolName"` (match any invocation) or `"ToolName:pattern"` (match the tool's key input field):

| Tool | Matched field |
|------|--------------|
| Bash | `command` |
| Read, Edit, Write, NotebookEdit | `file_path` |
| Glob, Grep | `pattern` |
| WebFetch | `url` |
| WebSearch | `query` |

Patterns with `*` or `?` use glob matching (`*` = any characters, `?` = single character). Without glob characters, prefix matching with word boundary is used — `ls` matches `ls -la` but not `lsblk`.

#### Bash command chaining safety

Bash commands containing shell operators (`&&`, `||`, `;`, `|`) are split into segments and **every segment must independently match a rule**. This means rules are composable — if `cd /tmp`, `ls`, and `git *` are all approved, then `cd /tmp && ls && git status` is also approved, but `cd /tmp && rm -rf /` is rejected because `rm -rf /` doesn't match any rule.

Commands containing subshell injection (`$(...)` or backticks) are always rejected and fall through to the user prompt.

A segment carrying known-dangerous flags or arguments is also always prompted, even when a rule matches it: `sed -i`, `find -exec`, `sort -o`, `rg --pre`, `git grep -O` and sqlite3 dot-commands — and, because the shell expands an unquoted glob *before* the command runs, any unquoted glob argument that could expand into a flag on those same commands: `rg foo *` in a directory containing a file named `--pre=./x.sh` would run `rg foo --pre=./x.sh …`. Quote the glob (`rg foo '*.go'`), escape it (`rg foo \*`), or give it a literal prefix (`rg foo src/*.go`) to keep the command auto-approved. There is deliberately no `--` exemption — some commands (find) do not honour `--` for every later argument.

sqlite3 is auto-approved only as `sqlite3 -readonly -safe <db> '<sql>'` (the two flags first, in either order). `-readonly` protects the database file only: the CLI's `writefile()` and `edit()` functions write any file even under it. `-safe` refuses those, `readfile()`, `load_extension()`, `ATTACH` and the dot-commands that reach the filesystem or a shell. A `sqlite3 -readonly` without `-safe` prompts, and the prompt says to add `-safe` (#3064).

Arithmetic that names a variable is always prompted (#3064, Dick's ruling 2026-11-13): bash evaluates a variable's value as an expression, and a command substitution in an array subscript inside that value runs (`x='a[$(id)]'; (( x ))` runs `id`). This covers `(( ))`, `for (( ))`, `let`, `$(( ))`, `$[ ]`, array subscripts (`${a[i]}`, `a[i]=v`, `([i]=v)`), substring offsets (`${s:i}`), the numeric comparisons of `[[ ]]` (`-eq`, `-lt`, …), `declare -i`, and the name lookups that evaluate a subscript: `[[ -v n ]]`, `test -v n`/`[ -v n ]` (and `-R`), and the indirect expansion `${!x}`. Arithmetic of literal numbers only (`(( 1 + 2 ))`, `${s:0:3}`, `[[ $# -gt 0 ]]`) and the whole-array forms (`${a[@]}`, `${!a[@]}`) keep approval.

```toml
[permissions]
auto_approve = [
  "Bash:cd /home/rich/git/foci",     # composable with other rules via &&
  "Bash:git -C /home/rich/git/foci *",
  "Bash:gcalcli *",
]
auto_approve_common_readonly  = true    # default
auto_approve_common_safe_write = false  # default — opt-in, not path-scoped
```

### `[skills]`

The shared skills directory, and any number of extra skill directories. Skills are loaded from these directories, in this order:

1. **Shared:** `$home/shared/skills/` (where `$home` is the parent of the agent's workspace), or `[skills] dir`
2. **Global extras:** each entry of `[skills] extra_dirs`, in the order listed
3. **Per-agent extras:** each entry of `[agents.skills] extra_dirs`, in the order listed
4. **Per-agent:** `$workspace/skills/`, or `skills_dir`

When two directories contain a skill with the same name, the **later** directory wins, so the per-agent dir still beats everything and the shared dir still loses to everything. A clash between the shared and per-agent dirs logs an INFO `override:` line, as it always has. A clash where either side is an extra dir logs a WARN `name clash:` line naming both directories, because an extra dir is usually someone else's tree and a clash with it is more likely an accident.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `dir` | string | `""` | Shared skills directory. Empty uses the default `$home/shared/skills/`. Restart required. |
| `extra_dirs` | string array | `[]` | Extra skill directories for every agent, loaded **in addition to** the shared and per-agent dirs. Each entry is either a folder of skill folders, or one skill folder (`SKILL.md` at its root, e.g. a repo whose root is the skill), which loads as that one skill. Live (applies at each agent's next session start). |

Per-agent: `skills_dir` in `[[agents]]` overrides the per-agent directory (default: `$workspace/skills/`; restart required). `[agents.skills] extra_dirs` adds extra directories for that agent only; they come **after** the global `extra_dirs` and never replace them. Live, like the global key.

Extra-dir paths: a leading `~` is `$HOME`; a relative path resolves against the foci home dir (`$FOCI_HOME`, else `$HOME`), like the other path keys; absolute paths are used as-is. An entry naming the shared or per-agent dir, or repeating an earlier entry, is ignored. A missing or unreadable extra dir logs a WARN (once a day) and is skipped — it never stops startup. Skills in an extra dir appear exactly like the others: listed in the prompt with their real path, re-read at every session start, and included in the reflection pass's skill-change detection (so a reflection edit to one is reported like an edit to a shared skill).

```toml
[skills]
extra_dirs = ["~/git/ai-sudo/skills"]

[[agents]]
id = "clutch"
[agents.skills]
extra_dirs = ["~/git/clutch-only-skills"]
```

Each subdirectory with a `SKILL.md` is loaded. The skill name and description (from YAML frontmatter) are injected into the system prompt. Skills with `command` + `script` frontmatter auto-register as slash commands.

### `[[blocked_paths]]`

Configurable path prefixes that the `write` and `edit` tools will refuse to modify. When a write or edit targets a path under a blocked prefix, the tool returns the `rebuke` message as a successful result (not an error), nudging the agent to use a different approach (e.g. delegating to `claude` via tmux).

Per-agent override: `blocked_paths` in `[[agents]]` — see [Global-or-Agent: Skills & Message Transforms](#skills--message-transforms). Per-agent values replace (not merge with) global values.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `path` | string | required | Directory or file prefix to block. Resolved to absolute for matching. |
| `rebuke` | string | required | Message returned as the tool result when a blocked write/edit is attempted. |

Example:
```toml
[[blocked_paths]]
path = "/home/foci/myagent/code"
rebuke = "Do not write code directly. Use claude via tmux to make changes in the code directory."

[[blocked_paths]]
path = "/home/foci/myagent/config"
rebuke = "Config files are managed externally. Describe the change you want and the human will apply it."
```

This is separate from the security-based path blocking in `secrets.toml` (which returns hard errors). Config blocked paths are a soft operational guardrail.

### `[[commands]]`

Custom slash commands. Each entry is a `[[commands]]` table array.

**Inline keyboards:** Built-in commands with parameters (`/model`, `/thinking`, `/effort`, `/speed`, `/display`, `/config`, `/sessions`, `/tmux`) show inline keyboard buttons when invoked bare. No configuration needed. `/effort`, `/thinking`, and `/speed` are hidden from `/help` and keyboards when the current model doesn't support them.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `name` | string | required | Command name (without `/`). |
| `description` | string | `""` | Shown in `/help` output. |
| `script` | string | required | Shell command to execute. |
| `timeout` | int | `10` | Timeout in seconds. |

Example:
```toml
[[commands]]
name = "deploy"
description = "Deploy the latest build"
script = "/home/foci/scripts/deploy.sh"
timeout = 30
```

### `[[message_transforms]]`

Global regex find/replace rules applied to inbound user messages before command dispatch. Per-agent override: `message_transforms` in `[[agents]]` — see [Global-or-Agent: Skills & Message Transforms](#skills--message-transforms).

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `find` | string | required | Go regex pattern to match. |
| `replace` | string | required | Replacement string. Supports `$1`, `$2`, etc. for capture groups. |

Rules run in sequence — the output of one becomes the input of the next. Transforms fire before command dispatch, so a transform can produce a command (e.g. `s` → `/status`). Messages that are already recognized commands are not transformed.

Example:
```toml
[[message_transforms]]
find = '(?is)^((why|when|what|how|where|who|did|does|do|is|are|was|were|can|could|would|should)\b.*\?\s*)$'
replace = "Questions are just requests for information.\n-------\n$1"

[[message_transforms]]
find = '(?i)^((can we|could we|should we)\b.*)'
replace = "This is a question, not an instruction.\n-------\n$1"
```

Invalid regex patterns are logged as errors and skipped.

---

## 2. Global-or-Agent Configuration

Fields that can be set globally and overridden per-agent in `[[agents]]`. Each field is documented once.

**Resolution order:** agent value > global section value > hardcoded default.

Set global values in the top-level sections:
```toml
[agent_loop]
max_tool_loops = 50

[system]
system_files = ["IDENTITY.md", "SOUL.md", "COHERENCE.md"]
```

Effort, thinking, and speed are per-model settings in [`[models.*]`](#models) (they are not accepted in `[agent_loop]`). At runtime, unsupported params are skipped with a warning; if a model returns a 400 error about thinking/effort/speed, the params are stripped and the request is retried once. Override at runtime via `/effort`, `/thinking`, `/speed`.

Override per-agent in `[[agents]]` sub-tables (note the loop group is `loop` per-agent, `agent_loop` globally):
```toml
[[agents]]
id = "research"

[agents.loop]
max_tool_loops = 100
```

### Model & Response

Models are configured via `[groups]` (group assignments with `developer/model_id` strings). See [`[groups]`](#groups). Thinking, effort, speed, and prompt-cache TTL are set per model in [`[models.*]`](#models). Loop fields go in `[agent_loop]` (per-agent `[agents.loop]`); system fields in `[system]` (per-agent `[agents.system]`).

| Key | Type | Default | Section | Description |
|-----|------|---------|---------|-------------|
| `max_output_tokens` | int | `16384` | `[agent_loop]` | Maximum tokens in model response. Larger values allow longer responses. |
| `max_tool_loops` | int | `100` | `[agent_loop]` | Maximum tool iterations per agent turn. Complex tasks may need more. |
| `streaming` | bool | `true` | `[agent_loop]` | Use streaming API. Text and thinking deltas are delivered incrementally. Works with any provider that implements streaming (Anthropic, OpenAI). |
| `system_files` | string[] | see below | `[system]` | Ordered list of workspace files to load as system prompt blocks. |

Default `system_files` order (most-stable first for cache efficiency):
```
["IDENTITY.md", "SOUL.md", "COHERENCE.md", "AGENTS.md", "TOOLS.md", "USER.md", "MEMORY.md", "KEEPALIVE.md"]
```

Missing files are silently skipped. The last file gets the cache breakpoint marker.

### Braindead Warning

Implemented as a built-in nudge rule with an `every_n_tools` trigger. When tool calls reach the threshold, a warning is injected via the nudge system. Subject to the same cooldown and rate-limiting as other nudge rules. Set in `[nudge]`, overridable per-agent via `[agents.nudge]` (except `turn_lock_warn_threshold`, which is a `[behavior]` / `[agents.behavior]` field).

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `nudge_default_braindead_threshold` | int | `10` | Tool calls before injecting a braindead warning. `0` disables. |
| `nudge_default_braindead_prompt` | string | `""` | Custom warning text injected when the threshold is hit. `""` uses a hardcoded default. |
| `turn_lock_warn_threshold` | string | `"3m"` | Warn if turn lock wait exceeds this duration. Go duration format. `proactive_warning` triggers are excluded. |

### Nudge System

Mid-turn behavioral reminders extracted from character files. Rules are extracted by an LLM from the agent's character files (system prompt) and stored in `{workspace}/nudge-rules.json` (or `{workspace}/character/nudge-rules.json` if the `character/` directory exists). Rules are re-extracted when character files change (detected via content hash on compaction).

Available in both `[nudge]` and `[agents.nudge]`.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `nudge_enable` | bool | `true` | Enable the nudge system. When enabled, loads rules from disk and injects reminders during the agent loop. |
| `nudge_auto_extract` | bool | `false` | Auto-extract rules from character files via LLM when they change. When false, nudges still fire from an existing `nudge-rules.json` but the LLM is never called to create or update it. |
| `nudge_cooldown` | int | `5` | Minimum tool calls between repeating the same reminder. Prevents spam. Also the shared cross-rule window for `tool_pattern` — see docs/NUDGE.md#1309. |
| `nudge_max_per_batch` | int | `1` | Maximum reminders injected per tool batch. Also caps simultaneous regex matches on one message. |
| `nudge_max_per_turn` | int | `0` | Maximum total reminders injected across a whole turn, summed over every trigger type. `0` = unlimited. |
| `nudge_extraction_model` | string | `""` | Model for the one-shot nudge-extraction LLM call, passed to the agent's backend. Unset or `""`: foci's fast model answers directly (the fast-summary target: `pin_summary_model`, unset the `[groups]` fast model, #3440); the agent's own model only when no fast model can be called. |
| `nudge_pre_answer_gate` | bool | `false` | Enable pre-answer verification gate. When the model wants to end a turn after 2+ tool calls, inject pre_answer reminders and let it reconsider once. |
| `nudge_pre_answer_min_tools` | int | `2` | Minimum tool call iterations before the pre-answer gate fires. |
| `nudge_default_enable` | bool | `true` | Enable built-in tool/skill reminders. When enabled, periodically reminds the agent which tools and skills are available. |
| `nudge_default_frequency` | int | `50` | User turns between tool/skill reminders. The turn counter is a lifetime counter (never reset). |
| `nudge_default_scratchpad_frequency` | int | `20` | User turns between scratchpad review reminders. Only fires when scratchpad entries exist, prompting the agent to update or clear stale entries. `0` disables. |

**Trigger types** (configured per-rule in `nudge-rules.json`):
- `every_n_tools(N)` — remind every N individual tool calls during a turn (default N=5)
- `every_n_turns(N)` — remind every N user turns; lifetime counter, never reset (used by default nudges)
- `pre_answer` — remind just before the model returns a final answer
- `after_error` — remind when a tool call returns an error
- `regex(pattern)` — remind when the user's message matches a Go regex pattern

### Display

Set in `[platforms.display]`, overridable per-agent via `[agents.platforms.display]`. A chat follows its own platform's value (agent-platform → agent → global-platform → global → default). At runtime, the `/display` command sets per-session overrides without modifying the config file; it marks a value `(override)` only when the chat stores one:

```
/display                          # show current effective values
/display show_tool_calls preview  # set per-session override
/display stream_output on         # set per-session override
/display display_width 80         # set per-session override
/display reset                    # clear all overrides back to config defaults
```

Supported keys: `show_tool_calls`, `show_thinking`, `stream_output`, `display_width`. Aliases: `stream` → `stream_output`, `width` → `display_width`.

`show_tool_calls` and `show_thinking` do not apply to the app (#3478): the config keys are ignored for it at every layer. Each app device chooses Off / Preview / Full for tool calls and for thinking in the app's settings, and the server sends each device what it chose, from its next turn (a device that never chose gets neither). A per-session `/display show_tool_calls …` or `/display show_thinking …` override still applies in an app chat and wins over every device's choice (`compact` and `true` count as full); `/display` in an app chat reports the values as chosen per device unless the chat has an override. Tool-call arguments are capped at 4 KiB and results at 8 KiB, thinking blocks at 16 KiB, all secret-redacted; only clients that support the content receive it. Telegram and Discord are unchanged.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `show_tool_calls` | string | `"off"` | Tool call display mode: `"off"` (hidden), `"preview"` (shown then overwritten by reply), `"full"` (shown and kept; reply is a separate message). Accepts bool for backwards compat (`true` → `"preview"`, `false` → `"off"`). Overridable at runtime via `/display`. |
| `show_thinking` | string | `"off"` | Thinking block display mode: `"off"` (stripped), `"compact"` (toggle button), `"true"` (always shown). Accepts bool (`true` → `"true"`, `false` → `"off"`). Overridable at runtime via `/display`. |
| `injected_message_header` | string | `"[[ System message ]]"` | Header prepended to injected/system messages (keepalive, async notifier, HTTP API, proactive warnings) so users can distinguish them from agent replies. Empty string disables the header. |
| `statusline` | string | `""` | Template for the per-message `[meta]`/`[state]` header the agent receives. Empty uses the built-in default. See [Statusline template](#statusline-template). |

#### Statusline template

The `statusline` controls the `[meta]`/`[state]` header prepended to every message an agent receives. When empty, the built-in default is used:

```
[meta] time={time} gap={gap} {human_gap} model={model} via={via}
[state] {state}
[running] {running}
[ask] {ask}
```

To **add to** the default rather than replace it, put `{default}` in your template: it expands to the whole default template above, so the custom header keeps every default line, including any added in later releases. For example:

```toml
statusline = """{default}
[deploy] ${~/bin/undeployed-commits}"""
```

**Where to set it.** Set a global template in `[display]` and override it per agent with `display.statusline` inside the agent's `[[agents]]` block. There is no top-level `statusline` key on an agent. Most specific wins:

1. `[[agents.platforms]]` `display.statusline`: this agent, turns arriving via that platform
2. `[[agents]]` `display.statusline`: this agent
3. `[[platforms]]` `display.statusline`: every agent, turns arriving via that platform
4. `[display] statusline`: every agent
5. any `[[platforms]]` `display.statusline`: a last fallback for turns not arriving via a platform (cron, keepalive, `foci send`)
6. the built-in default

The platform tiers apply only to a turn that arrived via that platform. `{default}` works at every tier.

The field is hot-applied when changed with `/config set` or the app's config editor: the next turn uses the new template. There is no file watcher, so a hand edit of `foci.toml` takes effect on the next restart.

Two interpolation forms:

- `{field}` — a built-in field (below). Unknown names are left verbatim so typos are visible.
- `${command}` — runs `sh -c command` and embeds its stdout. Runs on **every turn**, bounded by a 3s timeout and a 4KB output cap; any failure embeds nothing and never blocks the turn. Stdout newlines are flattened to spaces. The command runs as trusted config — but note its **output** is injected into the prompt, so a script pulling in untrusted data is a prompt-injection vector.

Rendering rules: conditional fields self-omit to empty; runs of spaces are collapsed and each line trimmed; a line whose every placeholder rendered empty is dropped (this is what makes the `[state]` line vanish when all stores are empty).

Available fields:

| Field | Renders | Notes |
|-------|---------|-------|
| `{time}` | message timestamp (RFC3339) | always |
| `{gap}` | time since last message, or `none` | always |
| `{human_gap}` | `human_gap=3d2h`: time since the human last wrote to this agent, in any of its chats; cron, wake, keepalive, agent and system messages do not count | `human_gap=none` if no human input is recorded; empty only when the agent has no session index |
| `{model}` | resolved model | always |
| `{via}` | platform (`telegram`/`api`/`cron`/…) | always |
| `{cost}` | `prev_cost=$X` | empty on first message |
| `{tokens}` | `prev_tokens=in:…/out:…/cR:…/cW:…` | empty on first message |
| `{state}` | `tasks: … \| todos: … \| scratchpad: …` | composite; empty when all stores empty |
| `{todos}` / `{tasks}` / `{scratchpad}` | individual labelled state part | self-omit when empty |
| `{running}` | `subagents: … \| bg_commands: … \| spawns: …` | composite; the session's background work, each item with how long it has run; empty when nothing runs |
| `{subagents}` / `{bg_commands}` / `{spawns}` | individual labelled part, e.g. `spawns: 1 (bug-hunt 2m5s)` (a spawn shows by its name) | self-omit when empty; at most 5 items listed, the rest counted |
| `{ask}` | paused-ask reminder | only while an ask is paused |
| `{cost_raw}` | `$X` | bare value, always |
| `{tokens_in}` / `{tokens_out}` / `{cache_read}` / `{cache_write}` | token count | bare value, always |

### Message Handling

Set in `[agent_loop]`, overridable per-agent via `[agents.loop]`.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `duplicate_messages` | bool | `false` | Send user text twice per API call. Can improve instruction following. Automatically suppressed when extended thinking is enabled with effort above "low", since thinking already produces high-quality responses. |
| `batch_partial_assistant_messages` | bool | `false` | When `false`, text in mid-turn responses (alongside tool calls) is sent to Telegram immediately. When `true`, text is accumulated and returned concatenated when the turn completes. |
| `batch_partial_joiner` | string | `""` | Separator inserted between batched partial messages when `batch_partial_assistant_messages` is `true`. |

### Compaction & Sessions

Global defaults set in `[sessions]`, overridable per-agent. Per-agent `unset` inherits from `[sessions]`.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `compaction_threshold` | float | unset → curve | Trigger compaction when context usage exceeds this fixed fraction (0.0–1.0). **Unset (default)** uses a non-linear curve that spends a smaller fraction of larger windows — ~80% of a 200k window, ~48% of 1M, ~38% of 2M (anchored at 0.8 up to a 200k pivot, then `0.8·(W/200k)^-0.32`). Setting a value pins that flat fraction for all window sizes. |
| `compaction_handoff_msg` | string | see below | Message injected after the summary to orient the agent post-compaction. |
| `compaction_preserve_messages` | int | `25` | Preserve the last N messages through compaction. Preserved messages are appended verbatim after the summary + handoff, keeping their original roles. `0` disables (summary only). The summarizer only sees messages *before* the preserved window. |
| `branch_orientation_facet_prompt` | string | `""` | Path to prompt file for user-attached facet branches. Supports template variables `{branch_key}`, `{parent_key}`, `{branch_type}`, `{direct_chat}`. `""` uses embedded default from `shared/prompts/branch-orientation-facet.md`. |
| `branch_orientation_headless_prompt` | string | `""` | Path to prompt file for headless branches (cron, spawn, keepalive). Same template variables, plus `{report_rule}`: the report-back instruction, rendered per branch type — "report via `send_to_session` to the parent" for types that may send, or "you cannot message the main session" for reflection/keepalive branches, which `send_to_session` refuses. `""` uses embedded default from `shared/prompts/branch-orientation-headless.md`. |
| `branch_orientation_depth_prompt` | string | `""` | Path to prompt file for depth-mode leaf branches (leaves started by `foci_depth_fanout`). Supports template variables `{branch_key}`, `{parent_key}`, plus `{opening_rule}` (how the leaf opened: with its own question to the user, or with a task the user does not see) and `{report_rule}` (the leaf's report-format instruction: the `orientation` given to `foci_depth_fanout`, per leaf or for the whole fan-out). `""` uses embedded default from `shared/prompts/branch-orientation-depth.md`. A per-agent `[agents.sessions]` value overrides the global one. |
| `reload_on_compact` | bool | `true` | For delegated (Claude Code) backends, reload the system prompt from disk at compaction so character-file and skill edits take effect. The reload is a CC session bounce (restart + resume), so it only fires when the prompt rebuilt from disk **differs** from the one the running session launched with — fingerprinted by a hash of the character files plus the skill list. An unchanged prompt means no bounce and no interruption to the flow. It catches character-file edits and skill add/remove (the skill list is in the prompt), but **not** skill body-content edits (skill bodies load on demand and never appear in the prompt). |
| `compaction_quiet_hours` | string | `"23:00-07:00"` | Daily quiet-hours window `"HH:MM-HH:MM"` in the process timezone; may wrap midnight (e.g. `"23:00-07:00"`, start inclusive, end exclusive). During the window, a scheduler check compacts each **idle** open session — the default session plus every open app chat — whose context usage is at or above `compaction_quiet_threshold`, at most once per window occurrence, through the same pipeline as `/compact`. On by default; set `""` to turn it off (globally, or per agent in `[agents.sessions]`). Live-appliable. |
| `compaction_quiet_threshold` | float | `0.5` | Fraction of the session's usable context (greater than 0, at most 1) — the size at which foci auto-compacts it (`compaction_threshold` applied to the context window), or the whole window when auto-compaction is off — at or above which an idle session is compacted during `compaction_quiet_hours`. Live-appliable. |
| `compaction_quiet_min_idle` | duration | `"30m"` | How long a session must have been idle — no user activity and no turn of any kind — before quiet-hours compaction may compact it. The 30m default is shorter than the default keepalive interval (55m) and the cache lifetime (1h), so the compaction lands after the user has clearly stopped, while the cache from their last turn is still warm (the compaction reads cheaply), and before the first keepalive would re-warm the full context. Live-appliable. |
| `compaction_precold` | bool | `false` | Pre-cold compaction: compact an idle open session (the default session plus every open app chat) shortly before its prompt cache expires, when keepalive will not warm it again — keepalive is off for the agent, or keepalive's `max_user_idle` runs out before its next warm. The next turn then writes a smaller cache. Off by default; set globally or per agent in `[agents.sessions]`. Live-appliable. See [HEARTBEAT.md](HEARTBEAT.md#when-keepalive-stops-pre-cold-compaction) for how it relates to keepalive. |
| `compaction_precold_threshold` | float | `0.5` | Fraction of the session's usable context (greater than 0, at most 1), with the same meaning as `compaction_quiet_threshold`, at or above which `compaction_precold` compacts an idle session. Live-appliable. |
| `compaction_precold_lead` | duration | `"10m"` | How long before the cache expires `compaction_precold` may compact the session (cache lifetime: `[models.*] cache_ttl`, Anthropic default 1h). Capped at half the cache lifetime, so a short-lived cache (5 minutes) is not compacted right after the user's turn. The 30s scheduler tick must fit inside it. Live-appliable. |
| `context_window_ttl` | duration | `"24h"` | How long foci reuses the context window size a backend last reported for an account and model. While it is fresh, a turn's end does not ask the backend again; an older one is asked for again, once per session. `"0"` asks in every session. `/model` always asks. Live-appliable. |
| `context_window_timeout` | duration | `"30s"` | How long foci waits for a backend to report its context window size. The session's post-turn step waits for it. On a timeout foci logs a warning and uses the last size it knows for the model. Live-appliable. |

#### Compaction Triggers

Compaction triggers in four modes:

1. **Main threshold** — compact when context exceeds the usable-context fraction. By default this is a non-linear curve (smaller fraction of larger windows: ~80% of 200k, ~48% of 1M, ~38% of 2M); an explicit `compaction_threshold` pins a flat fraction instead.
2. **Manual** — the user can run `/compact` at any time.
3. **Quiet hours** — during the configured `compaction_quiet_hours` window (default `"23:00-07:00"`; `""` turns it off), the periodic scheduler compacts each idle open session whose context usage is at or above `compaction_quiet_threshold`: at most once per window occurrence, only after a human has interacted since any earlier quiet compaction, only while the session's cache is still warm, only on a context size measured since the last compaction (a fill booked before any compaction is stale and does not count), and never mid-turn, with queued input, or with background work in flight (stricter than `/compact`, which proceeds while background work runs when the prompt is unchanged). A successful quiet compaction posts one note to the session's chat even when `compaction_notify` is off — it is the only sign of an unprompted action.
4. **Pre-cold (opt-in)** — with `compaction_precold = true`, the periodic scheduler compacts each idle open session whose cache is still warm but expires within `compaction_precold_lead`, whose context usage is at or above `compaction_precold_threshold`, and which keepalive will not warm again (keepalive off, or its `max_user_idle` runs out first). It uses the same safety conditions as quiet hours (never mid-turn, with queued input, or with background work; only on a context size measured since the last compaction) and the same `/compact` pipeline. It fires at most once per idle period: a new human interaction re-arms it. It does not fire on a session that quiet hours already compacted in the same idle period; the two triggers yield to each other while either runs. Quiet hours compacts on a clock window whatever the cache state; pre-cold compacts on cache expiry at any time of day. A success posts one "Pre-cold compaction" note to the session's chat even when `compaction_notify` is off. Config load warns when it is enabled together with keepalive and `max_user_idle = 0`, because keepalive then never lets the sessions it warms go cold.

### Tool Behavior

Global defaults set in `[tools]`, overridable per-agent via `[agents.tools]`. Per-agent `0` inherits from `[tools]`.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `max_result_chars` | int | `15000` | Max characters in a tool result before writing to a temp file and returning a guard message (no partial content). Global: `[tools]`. |
| `max_summary_chars` | int | `300000` | Max chars to auto-summarise via the cheap model. Results larger than this are saved to file with hints but skip the summary call. Global: `[tools]`. |
| `auto_summarise` | bool | `true` | Auto-summarise oversized tool results via the cheap model. `false` skips summary calls entirely (results are saved to file with hints instead). Global: `[tools]`. Per-agent `unset` inherits from `[tools]`. |
| `max_summary_input_chars` | int | `100000` | Max chars of tool result text embedded in the summary prompt. Larger results are truncated in the prompt (the full output is on disk). Prevents excessive memory use and token cost during auto-summarisation. Global: `[tools]`. |
| `max_image_pixels` | int | `2073600` | Max pixels (width × height) for images before downscaling. Images exceeding this are proportionally resized and re-encoded as JPEG (quality 85). Default is 1920×1080. `0` disables downscaling. Global: `[tools]`. |
| `exec_auto_background` | int | `10` | Seconds before auto-backgrounding long-running exec and http_request calls. `0` disables. Global: `[tools]`. |
| `max_concurrent_spawns` | int | `20` | Max concurrent `spawn` sessions per agent; further spawns queue (FIFO): a background spawn at the limit returns at once saying it is queued, and starts when a slot frees (#3235); a `spawn_send` that resumes a finished spawn at the limit returns queued the same way (#3244). Live: an edit applies to the next spawns, a raise starts queued ones at once, a lower stops no running spawn. Global: `[tools]`. |
| `explore_confine_reads` | bool | `false` | Confine an API agent's explore spawn's `read` to the agent's workspace, `/tmp` and `file_allowed_paths`, as foci's other file tools are (#3076). Off by default (#3100, Dick 2026-11-13: "Make it opt-in, off"): an explore spawn may read any file the foci user can read; the secrets blocklist still applies. Applies live, on the next read. Global: `[tools]`, per-agent: `[[agents]].tools`. |
| `explore_max_depth` | int | `100` | Max tool loops for `spawn` explore mode. Explore agents do multi-step research so this is higher than the default `max_tool_loops`. Global: `[tools]`. |
| `explore_confine_reads` | bool | `false` | Confine an API agent's explore spawn's `read` to the agent's workspace, `/tmp` and `file_allowed_paths`, as foci's other file tools are (#3076). Off by default (#3100): an explore spawn reads any file the foci user can read, as a Claude Code explore spawn does; the secrets blocklist applies either way. Applies live, on the next read. Global: `[tools]`, per-agent: `[[agents]].tools`. |
| `spawn_reserve_percent` | int | `10` | Percent of a backend's plan allowance a `spawn` leaves untouched (#2662). Before a spawn starts, foci reads the allowance of the backend it runs on (the target agent's, for a spawn as another agent); when the 5-hour or weekly window has less than this left, the spawn is refused unless the caller passes `use_reserve` (`--use-reserve`). `0` turns the check off (and stops the scheduled usage reads, one per account every 4-14 min, that keep the check fast). Backends with no usage data (opencode, API agents) are not checked; a failed or still-running usage read lets the spawn run and says so in its result. Hot-reloadable. Global: `[tools]`, per-agent: `[[agents]].tools`. |
| `tool_call_preview_chars` | int | `450` | Max characters for tool call parameter preview in Telegram `show_tool_calls = "preview"` mode. Global: `[tools]`. |
| `max_upload_file_size` | int | `52428800` | Max file size in bytes for multipart/form-data file uploads (default 50MB). Global: `[tools]`. |
| `max_file_read_bytes` | int | `52428800` | Max file size in bytes the `read`/`edit` tools will load. Files larger than this are refused by stat size before being read into memory (large-file OOM guard); use `offset`/`limit` for big files. Global: `[tools]`, per-agent: `[[agents]].tools`. |
| `http_max_spill_bytes` | int | `52428800` | Ceiling on `http_request` response bytes retained (default 50MB). Text responses longer than the inline preview (capped at `max_result_chars`; 1MB if that is 0) spill the full body to disk so it isn't discarded (an explicit `max_response_bytes` is a hard cap: nothing past it is kept or spilled) — the agent reads it via the tool-result guard (API path) or by streaming it through `foci-call` (delegated path). This ceiling bounds disk use for untrusted remote bodies; bodies beyond it are truncated on disk (logged). Global: `[tools]`, per-agent: `[[agents]].tools`. |
| `web_fetch_max_bytes` | int | `1048576` | Max bytes of a response the builtin `web_fetch` reads (default 1 MiB; `0` means the default, a negative value is refused). A longer response is cut at this limit and the result ends with a note that says so. Does not apply to `fetch_provider = "anthropic"`. Applies live. Global: `[tools]`, per-agent: `[[agents]].tools`. |
| `search_provider` | string | `"brave"` | Web search provider: `"brave"` (client-side, needs `brave_api_key`) or `"anthropic"` (server-side). Brave is recommended: Anthropic's server-side search returns encrypted content blobs that massively inflate token counts (observed: 256k tokens from just two searches) and bypass the tool result size guard entirely. Brave results are client-side, guardable, and far more token-efficient. Global: `[tools]`. |
| `fetch_provider` | string | `"builtin"` | Web fetch provider. See [TOOLS.md](TOOLS.md) for provider details. Global: `[tools]`. |
| `todo_format` | string | `"lines"` | Todo list rendering format: `"lines"` (one item per line) or `"table"` (tabular layout). Global: `[tools]`. |
| `remind_default_time` | string | `"08:00"` | Clock time (`HH:MM`, 24-hour, in foci's timezone) at which a `remind` is due when its `when` names a day but no time: a date (`2026-02-26`) or `tomorrow` (#3469). Applies to passive reminders and wakes. Any other value, an empty one included, is refused at load and by `foci config set`. Applies live, to reminders set after the change; stored ones keep their due time. Global: `[tools]`, per-agent: `[[agents]].tools`. |
| `allow_tools` | string[] | unset | The only foci tools the agent may have. The agent's list **replaces** the global one; an unset or empty list means every tool (so an agent can set `allow_tools = []` to lift a global allowlist for itself). See [Tool access](#tool-access). Global: `[tools]`, per-agent: `[[agents]].tools`. Needs a restart. |
| `deny_tools` | string[] | unset | Foci tools the agent must never have, applied after `allow_tools` (a tool in both is withheld). The global and agent lists **add up**: an agent cannot lift a globally denied tool. See [Tool access](#tool-access). Global: `[tools]`, per-agent: `[[agents]].tools`. Needs a restart. |
| `file_allowed_paths` | string[] | unset | Extra directories foci's own file tools may read or write, beyond the agent's workspace and `/tmp`, which are always allowed (#3076). The tools are `http_request` (`body_file`, `files[]`, `save_to`), `summary`, `send_to_chat`'s `file`, and an API agent's `read`/`write`/`edit`. A path is checked after symlinks are resolved, and the secrets blocklist still applies inside every area. The global and agent lists **add up**. `~` is the home dir; a relative entry resolves against the foci home dir. An `ask` grader may also run from these directories (#3083). Applies live, on the next tool call. Global: `[tools]`, per-agent: `[[agents]].tools`. |

#### Tool access

`allow_tools` and `deny_tools` decide which **foci tools** each agent gets, on every backend: the native tools of an API agent, and the `foci_*` shell functions (exec bridge) of a Claude Code, opencode or codex agent. With neither set anywhere, every agent keeps every tool, exactly as before.

- Entries are foci tool names — `ask`, `browser`, `client`, `close_session`, `compact_session`, `depth_claims`, `depth_fanout`, `depth_report`, `depth_status`, `edit`, `http_request`, `mcp`, `memory_search`, `read`, `remind`, `scratchpad`, `send_to_chat`, `send_to_session`, `set_session_alias`, `shell`, `spawn`, `spawn_send`, `spawn_status`, `summary`, `task_list`, `tmux`, `todo`, `web_fetch`, `web_search`, `whoami`, `write` — not the `foci_`-prefixed shell-function names. Matching is exact and case-sensitive; no globs.
- **Allow:** the agent's `allow_tools` if it sets one, else the global one. Empty means no allowlist.
- **Deny:** the union of the global and the agent's `deny_tools`, applied after allow.
- A withheld tool is never built (a denied `web_search` with `search_provider = "anthropic"` adds no server-side tool; a denied `browser` starts no browser; a denied `mcp` loads no MCP config) and appears nowhere: not in the tool list, the `shell` tool's function list, spawned sub-agents, the delegated `foci_*` functions or their auto-approve rules, or the environment block's Foci Shell Tools list. A direct exec-bridge call to it is refused as an unknown tool.
- A name that is not a foci tool (a typo, or `foci_todo` instead of `todo`) is a config error: `foci check config` prints it with the scope (`tools` or `agents[<id>].tools`), the list and the valid names and exits 1, and the gateway refuses to start. A misspelt deny entry can therefore never leave a tool silently switched on.
- **Not covered:** Claude Code and opencode built-in tools (`Bash`, `Read`, `Write`, `Edit`, `WebFetch`, ...) are not foci tools. Restrict those with `backend_config.pretool_rules` / `allowed_tools`.

```toml
[tools]
deny_tools = ["browser"]   # no agent gets the browser

[[agents]]
id = "public"
[agents.tools]
allow_tools = ["web_search", "web_fetch", "todo", "whoami"]   # only these (the browser is still denied globally)
deny_tools = ["send_to_session"]
```

### Notifications & Logging

Notification fields (`startup_notify`, `inject_agent_warnings`, etc.) are part of `NotifyConfig` and follow the 5-level cascade: per-agent platform → per-agent → global platform (`[[platforms]]`) → `[notify]` → code default. See the `[[platforms]]` section for the full list.

| Key | Type | Default | Global location | Description |
|-----|------|---------|-----------------|-------------|
| `messages_in_log` | bool | `false` | `[debug]` | Log user message content to the event log. When `false`, messages are logged at DEBUG level with no content for privacy. When `true`, messages are logged at INFO level with content (truncated to 100 chars). Per-agent override via `[agents.debug]`. |
| `steer_mode` | bool | `true` | `[behavior]` | When enabled and the agent is mid-turn (executing tool calls), user messages are injected between tool calls at the next tool boundary as `[user]` content blocks instead of queuing behind the turn lock. This lets users redirect a runaway agent without `/stop`. opencode agents never steer, whatever this says (#3115): opencode has no mid-turn input, so a mid-turn message waits and runs as the next turn; nothing aborts the running turn. System messages (keepalive, warnings, a modeless `foci send`) never steer regardless of this setting — they queue for a fresh turn. On an API-mode agent no per-message choice can fold into them either (a steer choice arriving while a system turn runs waits for it and then runs as its own turn); on a delegated agent that steers (Claude Code, codex) a steer choice can fold into a running system turn. Any message can override per message: the app's send options, `foci send --steer`/`--queue` (HTTP `steer` field), or the `/steer <message>` / `/queue <message>` chat prefixes on Telegram/Discord. A per-message choice beats this config for that message. |
| `group_throttle` | string | `""` | `[behavior]` | Group chat throttle window. Non-mention messages accumulate silently and are delivered as a batch when the timer fires. @mentions flush all buffered messages immediately and reset the timer. Go duration format (e.g. `"30s"`, `"1m"`). Empty or `"0"` disables (default). Works with both `require_mention = true` (non-mentions buffered instead of dropped) and `false` (non-mentions buffered instead of processed immediately). |
| `max_concurrent_turns` | int | `0` | `[behavior]` | Caps how many user conversations this agent works on at once, across all its sessions. When the cap is reached a new message waits its turn instead of starting at once; its sender gets a short "⏳ queued" note and the reply follows as soon as a running conversation finishes. Messages that arrive while a conversation waits are batched into the same turn. System injections (keepalive, reflection, cron, a plain `foci send` with no delivery mode) are NOT counted, still run while a user turn waits, and are never dropped by `/stop` — a `foci send --steer`/`--queue` (any per-message delivery choice, #1318) is a user turn instead: counted against this cap, its sender gets the queued note, and `/stop` can drop it while it waits. `/stop` (and `/reset hard`) drops a still-queued message — it never runs. `0` means no limit (the default; nothing changes). Not `[voice] max_concurrent_turns`, which caps voice turns on one voice connection. Restart required. Per-agent: `[[agents]].behavior`. |
| `prompt_suggestion_max_usage` | int | `0` | `[behavior]` | Claude Code agents only. The plan usage percent at or above which the agent stops predicting your next message (the suggestion chip above the app composer). The highest plan window Claude Code reports (five-hour or weekly; overage does not count) is compared. Below it, foci also overrides Claude Code's own skip while it warns that the limit is near (`allowed_warning`); a `rejected` status always stops it. `0`, the default, turns suggestions off (#2951); set a limit such as `90` to turn them on. Overridable per agent in `[agents.behavior]`; applies from the next turn without a restart (#2931). |
| `max_concurrent_turns_all_agents` | int | `0` | `[behavior]` | The same cap counted across every agent on this gateway together: at most this many user conversations run at once process-wide. A waiting sender gets the same queued note; injections are not counted (a `foci send --steer`/`--queue` is a user turn and is counted, as in `max_concurrent_turns` above); `/stop` (and `/reset hard`) drops a still-queued message. Global-only (no per-agent override), `0` means no limit (the default), and it is not `[voice] max_concurrent_turns`. Restart required. |
| `stay_busy_wait_threshold` | string | `"1h"` | `[behavior]` | The app's stay-busy alert stays quiet while the agent waits on something other than you, and alerts once it waits for you (#3112). A scheduled wake (`foci_remind wake=true`) counts as "something else" only while it is due within this duration; a background shell command and a pending async tool result count only while younger than it. Turns, subagents, spawns, a wait for another agent, a usage-held message and a working depth leaf count at any age. Go duration format; overridable per agent; a live edit applies within a minute, no restart. Does not change what the app shows. |
| `stream_output` | bool | `false` | `[[platforms]]` | Stream model output in real-time. Requires `streaming = true` for API-level delta callbacks. |
| `stream_interval` | string | `"250ms"`/`"1200ms"` | `[[platforms]]` | Duration between message edits during streaming. Default varies by platform. |
| `compaction_debug` | bool | `false` | `[notify]` | Send the compaction summary to Telegram as a markdown file attachment after compaction completes. Useful for verifying what survived the cut. Part of `NotifyConfig` — follows the 5-level cascade. |
| `warning_max_per_window` | int | `3` | `[notify]` | Max identical warnings per time window before suppression. `0` disables rate-limiting. Part of `NotifyConfig` — follows the 5-level cascade. |
| `rate_limit_notify_to` | string | `"all"` | `[notify]` | Where a usage-limit warning (Claude Code's `rate_limit_event`, codex's rate-limit update) is delivered. `"all"` (default, #3137) sends it to every open chat of the agent (the app's open conversations) and to the chat whose session crossed the threshold, each chat once; with none of those reachable it falls back to the agent's default chat. For an agent with several logins (`backend_config.accounts`, #3186), `"all"` sends it only to the chats whose session is on the login the warning is about, and never falls back to the default chat, which may be on another login (#3242). Every usage warning names its login ("(account: <email>)" on its first line) when the login has a name. `"session"` sends it to the chat whose session crossed the threshold, falling back to the agent's default chat when that session has no live connection; `"default"` always sends it to the default chat (the behaviour before #1857); `"both"` sends it to the session chat and the default chat when they differ. Under `"all"` and `"both"`, a session on a platform that confines replies to the session's own conversation (Slack, #2459) keeps its notice in that conversation and never has it copied out; under `"all"` such a conversation also never receives a notice raised by another session. The warning throttle is per agent and login because the limit is account-wide, so one threshold crossing fires one notice per agent however many of its sessions see it, and one login's levels never hide or re-arm another's; under `"session"` only the session that *first* crossed it is told. Other agents on the same account get their own notice when they run. Claude Code agents are also warned from the scheduled usage reads (#3144): a read that shows the 5-hour or weekly window at one of the `usage_warning_levels` sends the same notice to the same target, once per level per window and agent, and a level already announced by either the stream or a read is not announced again. Hot-applied. Part of `NotifyConfig` — global or per-agent. |
| `usage_reset_warning_hours` | int | `48` | `[notify]` | How many hours before a banked usage reset expires a warning is sent (#3519). A usage reset is a free refill of the plan's limits that the provider keeps until it is used (Codex; see `/usage_reset`). Sent once per reset for the whole account, also across restarts, where `rate_limit_notify_to` sends usage warnings. Checked at each scheduled usage read, so `[tools] spawn_reserve_percent = 0` turns it off too. `0` sends none. Global or per agent. |
| `usage_warning_levels` | string | `"50,60,70,80,90,95,96,97,98,99"` | `[notify]` | The usage levels, in percent of a usage window, at which a usage warning is sent (#3145): comma-separated whole numbers from 1 to 99, any order; `"none"` sends no level warnings. Drives every usage warning: Claude Code's stream (`rate_limit_event`) and its scheduled usage reads, and codex's pushed rate-limit updates. Each level is announced once per window per agent and login, at the highest level reached (a first warning at 83% announces level 80, not 50-80), whichever source sees it first: Claude Code's own warning at 96% and a read at 96% are one message. The levels replace Claude Code's own warning steps, so a level not in the list is not announced even when Claude Code warns there. A level is announced only while the window's use is greater than the share of the window already gone (#3242, Dick 2026-11-21: "Only send these alerts if percent exceeds progress-through-window"): 50% used with 82% of the 5-hour window gone is not sent. Such a level is not marked as told, so a later reading that is ahead of its window still announces it. A reading whose window has no known reset or length, or whose reset has already passed, is not judged this way. A reached limit (Claude Code's rejection, codex's window used up at 100% or its limit-reached state) is always announced, whatever the levels. Delivered per `rate_limit_notify_to`. Hot-applied. Part of `NotifyConfig` — global or per-agent. |
| `cache_bust_notify` | bool | `true` | `[notify]` | Send a chat notification when a model call reads less of the prompt cache than its request should have (a cache bust, #2933): it names the tokens read, expected and rewritten, the rewrite's cost, the likely cause (model switch, system prompt change, fork miss, or a changed request) and the session. It goes to the session's chat; a session with no visible chat of its own (an app fork or spawn) sends it up the family tree to the nearest chat that shows it, else to the agent's default chat. A cache that expired after its time-to-live is logged but not alerted. Hot-applied. Part of `NotifyConfig` — global or per-agent. |
| `facet_no_compact` | bool | `true` | `[sessions]` | Set `no_compact` on facet sessions. Facet sessions are short-lived parallel forks that shouldn't trigger compaction. Set to `false` if you want facet sessions to compact normally. |

### Per-agent platform overrides

All platform fields from `[[platforms]]` can be overridden per-agent via `[[agents.platforms]]`, using the same subsection structure (`[agents.platforms.display]`, `[agents.platforms.access]`, `[agents.platforms.notify]`, `[agents.platforms.debug]`). The 5-level cascade handles resolution. See the `[[platforms]]` section for the full list of available fields.

### Voice

| Key | Type | Default | Global location | Description |
|-----|------|---------|-----------------|-------------|
| `tts_rate` | float | `0` | `[voice]` | Per-agent TTS speech rate multiplier. Combined with entry rate: effective = entry.rate × agent.tts_rate (0 treated as 1.0). |
| `tts` | string | `""` | `[voice]` | TTS voice to try first, by `[[tts]]` id. Empty = the priority order alone. The other voices still follow if it is skipped or fails. An id that names no entry is ignored, with a warning at load. Applies live. |
| `tts_order` | list | `[]` | `[voice]` | TTS voices to try next, by `[[tts]]` id, in this order (after `tts`). Voices not listed follow in priority order. A per-agent list replaces the global one. An id that names no entry is ignored, with a warning at load. Applies live. Example: `tts_order = ["neural2", "groq-playai"]`. |
| `stt` | string | `""` | `[voice]` | Override STT entry by id (empty = default entry). |
| `tts_replacements` | map | `{}` | `[voice]` | TTS word replacements (merged with `[[tts]]` entry replacements; per-agent wins). Case-insensitive whole-word matching. |
| `stt_replacements` | map | `{}` | `[voice]` | STT word replacements (merged with `[[stt]]` entry replacements; per-agent wins). Case-insensitive whole-word matching. |
| `stream_eot_threshold` | float | unset | `[voice]` | Hands-free voice input: end-of-turn confidence needed before the words are sent, 0.5 to 1 (Flux `eot_threshold`; unset = Flux's 0.7). Out of range: the provider default, with a warning. Applies live, from the next stream. |
| `stream_eot_timeout` | duration | unset | `[voice]` | Hands-free voice input: after speech stops, the longest wait before the words are sent anyway, 500ms to 60s (Flux `eot_timeout_ms`; unset = Flux's 5s). Applies live, from the next stream. |
| `stream_silence_timeout` | duration | `15s` | `[voice]` | Hands-free voice input: the stream (billed per open minute) closes when no new words are heard for this long. `0s` = no silence close (a 5-minute cap still applies). Applies live, from the next stream. |
| `max_frame_bytes` | int | `1048576` | `[voice]` | Max size in bytes of a single inbound `/voice` WebSocket frame. Frames over this close the connection (DoS guard). |
| `max_audio_bytes` | int | `52428800` | `[voice]` | Max accumulated audio buffer in bytes for one recording. Exceeding it stops recording and returns an error (memory DoS guard). |
| `max_concurrent_turns` | int | `4` | `[voice]` | Max in-flight STT→agent→TTS turns per `/voice` connection. A client that floods frames beyond this is told to slow down rather than spawning unbounded goroutines. |
| `http_timeout` | duration | `60s` | `[voice]` | Timeout for outbound STT/TTS HTTP calls (replaces the previously-unbounded `http.DefaultClient`). |
| `http_max_response_bytes` | int | `67108864` | `[voice]` | Max STT/TTS HTTP response body read (via `io.LimitReader`), guarding against an unbounded upstream. |

### Live voice calls (`[voice_call]` / `[agents.voice_call]`)

Live speech-only calls with an agent from the app (#3465; wire contract in
[LIVE-CALL.md](LIVE-CALL.md)). A realtime speech-to-speech model (Fish Audio
Realtime1-Mini) is the agent in the call: its prompt is the agent's character
files followed by the voice instructions; it runs `memory_search`, `todo`
(list, search, add), `remind` (a wake of the call's chat), `web_search`,
`send_to_chat` and `shell` itself, and hands anything slower to the chat's
agent as a turn in the chat. Calls are offered (hello feature `liveCall`) when
the realtime key is in `secrets.toml`: `fish.api_key` (a Classic key) for the
default endpoint. Every agent can take a call; every key applies from the next
call. The shell runs only commands one of the agent's auto-approve rules
allows (as a depth leaf's shell jobs; delegated agents only): a call cannot
answer an approval. JIT memory runs on the call's lines when `[jit_memory]` is
on for the agent (external judge) and `jit` is not false. Each call is booked in the cost ledger as
the seconds its realtime session was open (`session_second`, $1.20 an hour).

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `endpoint` | string | `wss://api.fish.audio/v1/realtime` | The realtime service's WebSocket address. |
| `model` | string | `realtime-1-mini` | The realtime model that is the agent in the call. |
| `secret` | string | `""` | The key's name in `secrets.toml`. Empty: named after the endpoint's host (`fish.api_key`). |
| `voice` | string | `""` | A Fish Audio voice id (32 hex characters). Empty: the service's default voice. |
| `instructions` | string | `""` | A file with the voice instructions, added after the character files. Empty: `voice-call.md` from the prompts folders, else the built-in instructions; `none`: no voice instructions. |
| `silence_timeout` | duration | `5m` | Hang up after this long with no caller speech. |
| `shell_wait` | duration | `5s` | A shell command that runs longer moves to the background; its result is spoken when it ends. |
| `shell_timeout` | duration | `10m` | The longest a call's shell command may run. |
| `max_tool_calls` | int | `3` | The most tool calls the voice model may make for one thing the caller says (handoffs not counted); past it a call is refused and the model must answer or hand off. |
| `context_messages` | int | `20` | How many of the chat's latest messages (earlier calls included) the voice model is given when a call starts. `0`: none. |
| `max_result_chars` | int | `6000` | The most characters of a tool result, a handoff reply, a JIT note or the start-of-call messages given to the voice model. |
| `transcript_hold` | duration | `4s` | The longest the voice agent's line waits for the transcript of the caller's line before it, so the chat shows them in speaking order. Past it, the agent's line is written first. |
| `jit` | bool | `true` | Run JIT memory on the call's lines (it also needs `[jit_memory]` on for the agent). `false` keeps JIT notes out of calls only, for example when they distract the small voice model, while chats keep them. |

The Fish session settings below are sent in the call's `session.update` only when set; unset, the service keeps its own default (in brackets). See Fish's [session configuration](https://docs.fish.audio/api-reference/endpoint/websocket/realtime.md).

| Key | Type | Description |
|-----|------|-------------|
| `eagerness` | string | Turn detection: `low` waits longer before answering, so a pause mid-thought does not end the caller's turn; `auto`, `medium` and `high` answer as soon as the model decides the caller has finished. [`auto`] |
| `thinking` | bool | Whether the model thinks before answering (`fish.thinking`). Fish strongly advises keeping it on: thinking starts before the caller finishes, so it adds little delay. Fish has no session-level effort level. [`true`] |
| `language` | string | The language the agent speaks, a BCP-47 tag such as `en`, `en-GB` or `el` (`fish.language`). Fish has evaluated the model on English calls only. [`auto`: detected per sentence] |
| `transcription_language` | string | The language of the caller's words for their chat transcript, a two-letter ISO 639-1 code. [detected] |
| `audio_lead_ms` | int | 0 to 500: how many milliseconds ahead of its play time each piece of the agent's audio is sent (`fish.audio_lead_ms`). More absorbs network jitter; it does not delay the answer. [`100`] |
| `no_backchannel` | bool | `true`: standard speech synthesis, without the conversational backchannel style of English speech (`fish.no_backchannel`). [`false`] |

### Usage hold (`[usage_hold]`, global only)

When a Claude Code or Codex usage window (Claude Code: the 5-hour and 7-day windows; Codex: its primary and secondary windows) reaches the threshold, every agent on that account holds (a Claude Code account is a login: the agents with no `CLAUDE_CONFIG_DIR` of their own share the host's, and agents that share a `CLAUDE_CONFIG_DIR` share theirs; all Codex agents are one account): only keepalives and reminders (foci_remind fires) run. Your messages, cron sends, webhooks, agent-to-agent messages and periodic work wait; each held message is answered with a "held until" note, and at the end the waiting messages of a conversation run as one turn. New spawns and spawn_send are refused. When the backend reports the limit as reached, keepalives and reminders stop too. Each window clears on its own, at its reset time or when a report for that window is clearly under the threshold: more than 5 points under it (at a threshold of 95, under 90). A report just under the threshold leaves a held window held, so readings near the threshold that arrive out of order do not flip the hold on and off (#3382). Each start and end of a hold is logged with the reading, reset time or forced lift that caused it. On Claude Code and Codex agents, `/limit_reset` lifts the hold of the agent's own account (and the agent's rate-limit gate) at once, and `/usage` does the same when its read of that account shows every window under the threshold (#3043; Codex #3379: a fresh read with no bucket at a reached limit). Each agent posts a notice in its default chat when the hold starts and when it ends; on Claude Code the notice, and the "held" reply, name the account (its email, else its folder). The state survives a restart. There is no per-agent setting: `[agents.usage_hold]` fails config load.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `threshold` | int | `98` | Usage percentage (1 to 100) at which the account holds. Live-appliable: the next usage report uses the new value. |
| `resume_max_idle` | duration | `"12h"` | A conversation whose turn the hold interrupted resumes it when the hold lifts. If the conversation has been idle longer than this at the lift (idle since the interruption, or since your latest message held during the hold), the agent does not resume on its own: it tells you what it was doing and asks what to do. `"0"` means always resume. Live-appliable: the next lift uses the new value. Spawns and background work are not affected. |

### Banked usage resets (`[usage_reset]`, global only)

A banked usage reset is a free refill of the plan's limits that the provider keeps for the account until it is used or expires (Codex; see `/usage_reset`). foci uses each one by itself shortly before it expires, so it is not lost (#3530). It is used once for the account, whichever agents share it, and then foci's own usage hold on that account is lifted and a notice says so. If the use fails, or the provider says there is nothing to refill yet, foci tries again every 5 minutes until the reset expires. The host must be awake in that time. There is no per-agent setting: the reset belongs to the account.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `auto_use_before` | duration | `"2h"` | How long before its expiry a reset is used. `"0"` = never. Live-appliable. |

### Keepalive (`[keepalive]` / `[[agents.keepalive]]`)

Cache keepalive timer. Fires a lightweight branch session to keep the prompt cache warm. For Anthropic, the interval defaults to 55 minutes (just under the 1-hour cache TTL). For OpenAI and DeepSeek models, keepalive is auto-detected by developer name and fires at 95% of the model's prompt cache TTL: 30 minutes for OpenAI GPT-5.6 and later (every ~28m30s), 5 minutes for earlier OpenAI models and DeepSeek (every ~4m45s). Keepalive yields to a running quiet-hours or pre-cold compaction (see [Compaction & Sessions](#compaction--sessions)): re-warming a full context that is about to be compacted is the exact waste that trigger exists to remove.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `enabled` | bool | `false` | Enable keepalive timer. |
| `interval` | string | `"55m"` | Time since cache last warmed before firing. Should be less than the model's cache TTL (Anthropic default 1h; configurable per-model via `[models.*] cache_ttl`). |
| `prompt` | string | `""` | Prompt file path. `""` = embedded default (or `keepalive.sh` / `keepalive.md` from the prompt dirs), `"default"` = embedded, `"none"` = disabled, `/path` = custom file, or an executable script run once per warmed session (see [Keepalive prompt scripts](#keepalive-prompt-scripts)). |
| `timeout` | string | `"2m"` | Cancel a keepalive turn that has not completed this long after it starts. A healthy keepalive ends in seconds; one that hangs (for example on a rejected usage limit) is stopped, its session can be warmed again on the next tick, and the cache touch it recorded is put back. Each session's keepalive runs on its own, so a hung one never delays another session's. Live-appliable. |
| `force_in_session` | bool | `false` | Force keepalive to run in the existing session instead of a real backend fork, even on a backend that can branch (e.g. Claude Code). Backends that can't fork already behave this way; this opts a fork-capable backend into the same behaviour for keepalive only. Live-appliable. |

**Per-endpoint off switch (#3020).** An endpoint can turn keepalive off for its sessions: `keepalive.enabled = false` in `[endpoints.<name>]` (see [`[endpoints]`](#endpoints)). It overrides `enabled` here, at agent and global level, and `[models.*] enable_keepalive`. The check is per session, on the endpoint the session's model runs on (its `/model` override, else the agent's default), so an agent with one chat on a local model and one on a cloud model warms only the cloud one. It applies to API agents only and is live-appliable.

#### Keepalive prompt scripts

The keepalive prompt (only this prompt) may be an executable script instead of a markdown file. Use it when the prompt must differ by session: with several warmed sessions (`warm_open_app_chats`), a markdown prompt that asks for routine work asks for it once per session every cycle; a script can ask for it once.

- **Where.** A runnable `keepalive.sh` in a prompt dir (agent `workspace/prompts`, then `shared/prompts`) is used in place of `keepalive.md` in the same dir; a `keepalive.sh` without the execute bit is ignored. Or set `prompt` to the path of any executable regular file. `none`, `default`, `~/` and the embedded fallback behave as for a markdown prompt.
- **When.** Once per warmed session per cycle, just before that session's keepalive is sent.
- **Input.** Arguments `<agentID> <sessionKey>`. Environment: `FOCI_KEEPALIVE_INDEX` (0-based position of this session among this cycle's targets), `FOCI_KEEPALIVE_COUNT` (number of targets this cycle), `FOCI_KEEPALIVE_DEFAULT` (`1` if this is the agent's default session, else `0`), `FOCI_AGENT_ID`, `FOCI_SESSION_KEY`.
- **Output.** Trimmed stdout is the prompt, used verbatim (no template processing).
- **Failure.** A non-zero exit, a run over 15 seconds, a spawn error or empty stdout logs a warning and sends the built-in ping to that session. A script cannot cancel a keepalive.
- **Privilege.** It runs as the foci user with the foci-secrets group dropped and the operator's shell environment: the same privilege as the agent's own shell tool.

Example: the ping everywhere, plus git stewardship in the first session of each cycle.

```sh
#!/bin/sh
# keepalive.sh <agentID> <sessionKey>: keepalive prompt for one session.
PING='[KEEPALIVE] Cache keepalive ping. Respond with `[[NO_RESPONSE]]` and nothing else.'
if [ "$FOCI_KEEPALIVE_INDEX" != "0" ]; then
  echo "$PING"
  exit 0
fi
cat <<'EOT'
[KEEPALIVE] Cache keepalive, plus routine upkeep (this session only):
check `git status` in your home repo; commit and push finished changes in one batch.
Then respond with `[[NO_RESPONSE]]`.
EOT
```

### Background (`[background]` / `[[agents.background]]`)

Background work timer. Fires when the user is idle, there are open background-tagged todos, and the `can_run_background` gate allows it.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `enabled` | bool | `false` | Enable background work timer. |
| `interval` | string | `"15m"` | Time since last interaction before firing. |
| `prompt` | string | `""` | Prompt file path. `""` = embedded default, `"default"` = embedded, `"none"` = disabled, `/path` = custom file. |
| `can_run_background` | string | `""` | Path to an executable run before each background operation. Exit 0 allows the tick; any non-zero exit skips it; empty/unset always allows. A command that fails to execute (missing/not executable) is treated as allowed and logged as a warning, so a broken script can't wedge all background work. Runs via `procx.Spawn` (foci-secrets group stripped) with a 10s timeout, receiving `FOCI_SESSION_KEY`, `FOCI_AGENT_ID`, and `FOCI_ENDPOINT` in the environment. The real-429 `RateLimitGate` still gates background work independently. |
| `force_in_session` | bool | `false` | Force background work to run in an independent session instead of a real backend fork, even on a backend that can branch. Backends that can't fork already behave this way; this opts a fork-capable backend into the same behaviour for background work only. Live-appliable. |

**Validation warnings:**
- `background.interval > keepalive.interval` — keepalive resets the cache timer; background work may never trigger.
- `keepalive.interval > model cache TTL` — cache may expire between keepalives (Anthropic default TTL is 1 hour; configurable per-model via `[models.*] cache_ttl`).

### Scheduler (`[scheduler]` / `[[agents.scheduler]]`)

Poll cadence for the periodic scheduler. A single ticker drives all four timers (keepalive, background, reflection, consolidation): on each tick it checks whether any of their configured intervals has elapsed. `tick_interval` is **only** that polling cadence — every real threshold lives in the individual timers' own `interval` settings — so lowering it just makes the timers respond sooner (used by the integration suite to run the cron tests fast), and is not something most deployments need to change.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `tick_interval` | string | `"30s"` | How often the periodic timers are checked. Must be ≤ the shortest timer interval you care about firing on time. |

See [HEARTBEAT.md](HEARTBEAT.md) for full details on the `can_run_background` gate and timer logic.

### Reflection (`[reflection]` / `[[agents.reflection]]`)

The periodic reflection pass captures both factual memory (into daily memory files) and procedural knowledge (autogenerated skills under `workspace/skills/`) from recent session activity. All sub-features default to enabled. (MEMORY.md consolidation moved to `[maintenance]` — see below.)

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `interval_enabled` | bool | `true` | Enable periodic reflection pass on timer. |
| `interval` | string | `"1h"` | The longest a session's activity waits for interval reflection: each session is reflected no later than this after its oldest unreflected activity. |
| `interval_prompt` | string | `""` | Prompt override. `""` = embedded `reflection.md`, `"none"` = disabled, `/path` = custom file. |
| `session_end_enabled` | bool | `true` | Run reflection on `/reset` and facet reclaim. |
| `session_end_prompt` | string | `""` | Prompt override. `""` = embedded `reflection.md`, `"none"` = disabled, `/path` = custom file. |
| `compaction_enabled` | bool | `true` | Run reflection before compaction summarises context. |
| `compaction_prompt` | string | `""` | Prompt override. `""` = embedded `reflection.md`, `"none"` = disabled, `/path` = custom file. |
| `force_in_session` | bool | `false` | Force the periodic (interval-triggered) reflection pass to run in the existing session instead of a real backend fork, even on a backend that can branch. Backends that can't fork already behave this way; this opts a fork-capable backend into the same behaviour for interval reflection only — session-end and pre-compaction reflection are unaffected. Live-appliable. |

All prompt fields use 3-state resolution: `""` or `"default"` → embedded default from `shared/prompts/`, `"none"` → disabled, file path → read file with embedded fallback on error.

**Interval reflection** runs in the keepalive timer loop and schedules each session on its own (#3315). A session with any activity since its last reflection is reflected:
1. no later than `interval` after its oldest unreflected activity, and
2. earlier, just before keepalive would next warm its cache, when that comes first, so the reflection fork reads a warm cache and keepalive then waits a full keepalive interval from the fork's cache read;
3. earlier still, for a session whose prompt cache lives 1h or more, 5 minutes before that cache expires, whether or not keepalive warms it (#3319). A 5-minute cache keeps only the cap.

It fires at a turn boundary. When a single turn runs past the `interval` cap, a backend that forks (Claude Code, codex, opencode) is forked mid-turn and the fork sees the turn so far; an API agent or an in-place reflection (`force_in_session`) waits for the turn to end. There is no idle wait and no minimum amount of activity. A failed reflection is retried after 5 minutes. Reflections of one agent run one at a time.

**Session-end** fires asynchronously on `/reset` and facet reclaim. Creates a branch from the expiring session (preserving conversation history) so the caller doesn't block.

**Compaction** fires immediately before compaction summarises and replaces context. Creates a branch from the pre-compaction session so the reflection agent sees the full conversation history that's about to be summarised. The branch is created synchronously (capturing the branch point) before compaction starts; the reflection agent runs asynchronously in a goroutine.

### Maintenance (`[maintenance]` / `[[agents.maintenance]]`)

Scheduled housekeeping that runs at a wall-clock time of day **or** on a fixed interval: MEMORY.md consolidation and a daily session reset. Both `consolidation_time` and `reset_time` accept either a `"HH:MM"` 24-hour clock time (interpreted in the process timezone, fired daily) **or** a Go duration like `"20h"` (fixed interval since the last run). A daemon that was asleep past a scheduled clock time fires once on wake (catch-up), never once per missed day. Any other value is refused when the config loads.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `consolidation_enabled` | bool | `true` | Enable periodic MEMORY.md curation. |
| `consolidation_time` | string | `"20h"` | When to consolidate: `"HH:MM"` daily or a duration like `"20h"`. Last-run timestamp persisted across restarts. |
| `consolidation_prompt` | string | `""` | Prompt override. `""` = embedded `memory-consolidation.md`, `"none"` = disabled, `/path` = custom file. |
| `consolidation_max_idle` | string | `"1h"` | Skip consolidation if the user has been idle longer than this (no point curating a stale session). Empty/`0` = no idle limit. |
| `reset_time` | string | `""` | Daily session reset: `"HH:MM"`, a duration, or `""` to disable. Fires a soft `/reset` (memory formation + key rotation). |
| `reset_idle_guard` | string | `"55m"` | Skip the scheduled reset if the user interacted within this window, so a live conversation isn't wiped. Empty/`0` = always fire. |
| `consolidation_force_in_session` | bool | `false` | Force memory consolidation to run in the existing/independent session instead of a real backend fork, even on a backend that can branch. Backends that can't fork already behave this way; this opts a fork-capable backend into the same behaviour for consolidation only. Live-appliable. |

**Consolidation** reviews daily memory files and curates MEMORY.md. The last-run timestamp is persisted in state, so it survives restarts. Skips if the user has been idle longer than `consolidation_max_idle` (default 1h — no point curating a stale session).

**Reset** fires a soft session reset at `reset_time` — identical to a manual `/reset`: memory is formed from the session, then the session key rotates so the next message starts fresh. Disabled when `reset_time` is empty. Skipped while a turn is in flight or if the user was active within `reset_idle_guard`. Both `consolidation_time` and `reset_time` resolve per-agent (an `[[agents.maintenance]]` override wins over the global `[maintenance]`), so each agent can keep its own schedule. Applied on restart.

### Skills & Message Transforms

| Key | Type | Default | Global location | Description |
|-----|------|---------|-----------------|-------------|
| `skills_dir` | string | `""` | `[skills] dir` | Per-agent skills directory. Empty uses default `$workspace/skills/`. |
| `skills.extra_dirs` | array | `[]` | `[skills] extra_dirs` | `[agents.skills] extra_dirs`: extra skill dirs for this agent, ADDED after the global list (not a replacement). See [`[skills]`](#skills). |
| `message_transforms` | array | `[]` | `[[message_transforms]]` | Regex find/replace rules applied to inbound messages. `[]` inherits from global `[[message_transforms]]`. |
| `blocked_paths` | array | `[]` | `[[blocked_paths]]` | Path prefixes blocked for write/edit tools. `[]` inherits from global `[[blocked_paths]]`. Per-agent replaces global (not merged). |

### Webhooks

| Key | Type | Default | Global location | Description |
|-----|------|---------|-----------------|-------------|
| `webhooks` | map: hook ID → prompt path string, or table `{ prompt, session }` | `{}` | `[system]` | Maps webhook hook IDs to a prompt file and, optionally, a session setting. Used by `POST /webhook/{agent}/{hookid}`. Per-agent merges with global per hook ID: an agent's entry replaces the global entry for that ID whole (no field-level merge); unmatched global keys are preserved. Live: a `/config set` or app-editor edit applies without a restart. |

Each entry is either a prompt path string (the original form) or a table with these keys:

| Sub-key | Required | Description |
|---------|----------|-------------|
| `prompt` | yes | Prompt file path (same resolution as the string form). |
| `session` | no | `persistent` (default): every call revives the per-hook independent session `agent/i<hookID>`. `new-per-call`: every call gets a fresh independent session. Any other value is a fixed session, resolved exactly like a `?session=` value. A `?session=` query value always overrides it. |

A table without `prompt`, an empty `prompt`, an empty `session`, or any other sub-key is a config error at load that names the hook. `/config set system.webhooks.<id>=<path>` writes the string form; write the table form by editing the file.

Prompt paths are resolved via `prompts.ResolvePrompt`: bare filenames (e.g. `"deploy.md"`) are searched in `{workspace}/shared/prompts/` then `{shared}/prompts/`; absolute paths are read directly.

```toml
[system]
webhooks = { new_commit = "new_commit.md", deploy = "deploy.md" }

[[agents]]
id = "scout"
[agents.system]
webhooks = { alert = "alert-handler.md" }  # adds alert; inherits new_commit, deploy from [system]

[[agents]]
id = "ops"
[agents.system.webhooks]
deploy = { prompt = "deploy.md", session = "new-per-call" }  # replaces the global deploy entry whole
pager = { prompt = "pager.md", session = "oncall" }           # fixed session: ops/ioncall
```

---

## 3. Agent-Only Configuration

Fields that only exist per-agent in `[[agents]]`. These have no global equivalent.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `id` | string | `""` | Agent identifier. Used in session keys (`ID/c{chatID}`), every database, the sessions tree (`data/sessions/ID`), the default workspace and bot name, and crontab lines. **Read-only in the app config editor**: an edit of `agent.id` is refused with the command to run instead. To rename an agent, send `/agents rename OLD NEW` (see "Renaming an agent" below). |
| `default_platform` | string | `""` | Per-agent override of the global `default_platform` (see top-level keys). |
| `name` | string | capitalised `id` | Human-readable name (e.g. `"Clutch"`). Defaults to capitalised agent ID (e.g. `clutch` → `Clutch`). Used in `/voice` WebSocket agent list. |
| `emoji` | string | `""` | Emoji for agent (e.g. `"🥔"`). Used in `/voice` WebSocket agent list. |
| `workspace` | string | `$HOME/$id` | Path to workspace directory containing character files (IDENTITY.md, SOUL.md, etc.). Defaults to `$HOME/<agent-id>` if not set. |
| `backend` | string | `""` | Backend selection. Empty or `"api"` = traditional agent loop (Foci calls API, executes tools). A coding agent name (`"claude-code"`, `"codex"`, `"opencode"`) delegates entire turns to an external agent subprocess. |
| `backend_config` | table | `{}` | Backend-specific settings (typed struct — see [Coding Agent Backends](#coding-agent-backends)). |

### Per-agent platform configuration (`[[agents.platforms]]`)

Per-agent platform settings override the global `[[platforms]]` entries. All shared and platform-specific fields from `[[platforms]]` are available here.

```toml
[[agents]]
id = "myagent"

[[agents.platforms]]
id = "telegram"
bot = "myagent"
facet_bots = ["spare1"]
[agents.platforms.display]
show_tool_calls = "preview"
[agents.platforms.notify]
startup_notify = true
[agents.platforms.telegram]
table_wrap_lines = 5

[[agents.platforms]]
id = "discord"
bot = "myagent"
[agents.platforms.notify]
startup_notify = false
[agents.platforms.discord]
auto_thread = false
```

Agent-specific fields:

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `bot` | string | `$id` | Bot name for this agent. Token resolved from secret `"<platform>.<bot>"`. |
| `bot_secret` | string | `""` | Override secret key for bot token. `""` uses `"<platform>.<bot>"`. |

All other fields (display, access, notification, platform-specific) inherit from the global `[[platforms]]` entry with the same ID, then from the global `[display]` / `[notify]` sections, then from code defaults.

### Memory (`[[agents]].memory`)

All `[memory]` settings can be overridden per-agent. Sources are combined additively (global + agent-specific); all other fields use the standard Merge cascade (per-agent → global).

When any agent has per-agent memory sources or overrides index-creation settings (`search_backend`, `reindex_debounce`, `conversation_weight`, `sweep_interval`), each agent gets its own index. Agent-specific sources automatically receive a weight boost of +1.0 and are prefixed with `agent/` in results.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `memory.sources` | array | see below | Per-agent memory directories. Combined with global `[memory]` sources. When empty, defaults to a single source: `{name: $id, dir: $workspace/memory, weight: 1.0}`. |
| `memory.search_backend` | string | (inherit) | Override search backend for this agent (`"fts5"` or `"bleve"`). |
| `memory.reindex_debounce` | string | (inherit) | Override reindex debounce delay for this agent. |
| `memory.conversation_weight` | float | (inherit) | Override conversation search weight for this agent. |
| `memory.search_limit` | int | (inherit) | Override max search results for this agent. |
| `memory.sweep_interval` | string | (inherit) | Override periodic reindex interval for this agent. |

Each source entry:

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `name` | string | required | Source identifier (prefixed with `agent/` in results). |
| `dir` | string | required | Directory path to index. |
| `weight` | float | `1.0` | Base weight (boosted by +1.0 automatically). |

When no agent has per-agent memory sources or setting overrides, a single shared index (`memory.db`) is used — fully backward compatible.

### Multi-Agent Example

```toml
# Global memory (shared by all agents)
[[memory.sources]]
name = "shared"
dir = "/home/foci/shared/memory"
weight = 1.0

# Shared facet pool (fallback for any agent)
[[platforms]]
id = "telegram"
facet_bots = ["spare1"]

[[agents]]
id = "main"
model = "anthropic/claude-sonnet-4-6"
workspace = "/home/foci/character"

[[agents.platforms]]
id = "telegram"
bot = "primary"
facet_bots = ["mainling"]  # per-agent facet pool

[[agents.memory.sources]]
name = "workspace"
dir = "/home/foci/clutch/memory"
weight = 1.0    # effective weight: 2.0 (1.0 + 1.0 boost)

[[agents]]
id = "research"
model = "google/gemini-2.5-flash"
workspace = "/home/foci/character"

[[agents.platforms]]
id = "telegram"
bot = "secondary"
# no facet_bots — uses shared pool only

[agents.memory]
conversation_weight = 0.3  # research agent weighs conversations higher

[[agents.memory.sources]]
name = "workspace"
dir = "/home/foci/scout/memory"
weight = 1.0
```

**Facet acquisition priority:** When `/facet` is invoked, per-agent pool is tried first. If all per-agent bots are busy (or none configured), the shared pool is used as fallback. Released bots return to whichever pool they came from.

---

### Renaming an agent

The agent id cannot be changed by editing it: `foci.toml`'s `id` line is one of many places that hold it. Rename it from chat or the app, while foci runs:

```
/agents rename OLD NEW                         # show what would change; changes nothing
/agents rename OLD NEW --yes                   # back up, then rename
/agents rename OLD NEW --move-workspace --yes  # also move ~/OLD to ~/NEW
/agents rename NEW OLD --yes                   # undo: rename it back
```

Only agent OLD stops, for the time the rename takes; every other agent carries on, and NEW starts with OLD's history, in OLD's place in the agent list. From a shell (`foci command "/agents rename OLD NEW"`), or from an agent, the rename is not run directly: you get an Approve/Deny prompt in chat, as for any config change an agent asks for. The result is posted to the chat the command came from.

The rename edits `foci.toml` for you: the agent's `id`, `master_agent`, `[askgw] default_agent` and agent lists name the new id; the agent keeps its workspace directory through an explicit `workspace = "<old path>"` (unless `--move-workspace`), and keeps its Telegram/Discord bots through an explicit `bot = "OLD"` where the bot name was the id default. It also renames the `[agents.OLD.*]` tables and `allowed_agents`/`denied_agents` entries in `secrets.toml` and the `foci … -a OLD` lines of the crontab of the user foci runs as. Everything it changes is backed up first under `data/backups/`.

If a step fails, the rename stops there and says why; while `foci.toml` still names OLD, OLD runs again. Sending the same command again resumes it.

Moving the workspace changes the working directory of every backend session, so a Claude Code / opencode / codex session that cannot be found under the new folder starts fresh. Turn ids change, so a Langfuse re-export creates new traces for the agent's old turns. Renaming the first agent while Telegram shared facet bots are configured: send `/restart` afterwards, so the shared facet bots serve the renamed agent.

### Deleting an agent

Delete an agent from chat or the app, while foci runs:

```
/agents delete NAME      # aliases: /agents rm NAME, /agents remove NAME
```

Nothing changes before you confirm twice: the first prompt lists what goes; the second, in the app a dialog with a big red warning, asks once more. Cancel either (or let it expire) and nothing changes. Only NAME stops; every other agent carries on.

What goes, after a backup under `data/backups/delete-NAME-<time>/` (database snapshots, `foci.toml`, the crontab, the removed `secrets.toml` lines, and the sessions tree itself):

- its `[[agents]]` block (and sub-tables) in `foci.toml`;
- its `[agents.NAME.*]` tables and `allowed_agents`/`denied_agents` entries in `secrets.toml` (bot tokens under `[telegram]`/`[discord]` stay);
- its `foci … -a NAME` crontab lines, and lines naming its workspace;
- its rows in `state.db`, the app replay store, `deferred-sends.db` and `jit_memory.db`;
- its sessions tree (moved into the backup);
- its workspace and Claude Code transcript folders, moved to the trash of the user foci runs as (`~/.local/share/Trash`, or `~/.Trash` on macOS).

Kept: its rows in the cost and usage ledgers (`api.db`, `api-shadow.db`, `usage-history.db`), so past spend stays in the totals. A workspace that is shared with another agent, or holds foci's data, config or sessions directory, is kept too; its databases then lose only NAME's rows.

Refused, with nothing changed: from NAME's own chat (send it from another agent's chat), for the last agent, from a shell or an agent (`foci command`), and while `master_agent`, `[askgw] default_agent` or a Slack `default_agent`/channel names NAME (point it at another agent first). If a step fails, the delete stops there and says why; while `foci.toml` still names NAME, NAME runs again. Sending the same command again resumes it.

## Coding Agent Backends

Instead of calling an LLM API directly (the default `"api"` backend), an agent can delegate entire turns to a coding agent subprocess. The coding agent handles inference, tool execution, and context management; Foci handles platform delivery, prompt enrichment (metadata, reminders, nudges), and command dispatch.

For a conceptual overview of the two paths and how to choose between them, see [BACKENDS.md](BACKENDS.md).

Set `backend` on an `[[agents]]` entry to enable:

```toml
[[agents]]
id = "coder"
backend = "claude-code"
workspace = "/home/coder/projects/myapp"

[agents.backend_config]
# model = "sonnet"            # CC model name (optional — omit for CC default)
# skip_permissions = true     # --dangerously-skip-permissions (no approval prompts)
# allowed_tools = ["Bash(git:*)", "Read"]  # --allowedTools: per-agent CC permission rules
# sandbox = "workspace-write" # Codex only: read-only, workspace-write, danger-full-access
# approvals_reviewer = "auto_review" # Codex only: auto_review (default) or user
# binary = ""                 # Override path to backend executable (default: $PATH)
# idle_timeout = "3h"         # Session idle shutdown duration; overrides [sessions] idle_timeout (default 3h). Must parse as a positive duration or config load fails
# batch_model = "haiku"       # Model for foci's own small background jobs (see below)
# claude_ai_skills = false    # Claude Code only: list the claude.ai account's skills (see below)
# add_dirs = ["/srv/shared"]  # Claude Code only: extra working directories, passed as --add-dir (see below)

# Environment variables passed to the backend subprocess (restart required):
# [agents.backend_config.env]
# CLAUDE_CODE_EMIT_SESSION_STATE_EVENTS = "1"
# CLAUDE_CONFIG_DIR = "/home/foci/.claude-second"  # this agent's own CC config folder
```

`env` is read when the agent is set up, so a change needs a foci restart. For a Claude Code agent, `CLAUDE_CONFIG_DIR` in `env` gives the agent its own Claude Code config folder: its transcripts (`projects/`) and `settings.json` live there, separate from the other agents on the host. foci reads that agent's Claude Code state in that folder: session files, delivery and cost tracking, compaction summaries, subagent transcripts, branches, transcript retention (`cleanupPeriodDays`) and `foci rename-agent`. An agent without it uses the host's folder (`~/.claude`, or `<install root>/.claude` on a separate-root install), unless the operator's shell rc file exports `CLAUDE_CONFIG_DIR`: then that folder, which is the one Claude Code is given. When an agent's `CLAUDE_CONFIG_DIR` changes, its existing chats cannot resume (their transcripts stay in the old folder) and start fresh on their next message; foci keeps their session records and moves or copies nothing. The folder must be an absolute path: a relative one is ignored, with one warning at startup. The agent also has its own Claude Code login (an account is a login location, so two folders are two accounts): its re-login, startup login check and sign-in expiry warnings apply to that account only, and agents on other accounts are not paused by its login. See [A second Claude Code account](AUTH.md#a-second-claude-code-account) for the one-time setup.

`claude_ai_skills` (Claude Code only, default `false`) decides whether the agent's Claude Code sessions list the skills Claude Code syncs from the claude.ai account (`anthropic-skills:pdf`, `docx`, `xlsx`, `computer-use`, ... — 13 skills, about 10k characters of skill listing on CC 2.1.314). foci passes `syncClaudeAiSkills` with this value in the `--settings` of every Claude Code launch, so the skills are hidden on every host, whatever `~/.claude/settings.json` says. A `false` in any settings source wins (probed on CC 2.1.314): `true` lists the skills only on a host whose `~/.claude/settings.json` does not set `syncClaudeAiSkills = false` itself. Plugin skills (for example Cloudflare's) and Claude Code's bundled skills are not affected. The value is read from the config file at each Claude Code launch, so a change (by `/config set`, the app editor or a hand edit) reaches the next new or resumed session; a running session keeps its listing.

`add_dirs` (Claude Code only, default none) is a list of absolute paths that the agent's Claude Code sessions treat as working directories, in addition to the workspace. foci passes each entry as `--add-dir <path>` to every Claude Code launch of the agent: chat sessions, branches, forks and spawns. A restricted spawn (raw mode) and explore do not get them: they stay confined to their own folder. Claude Code then lets its Bash, Read, Edit and Write tools work in those folders as in the workspace. Use it when the agent works in a folder outside its workspace, for example a folder that a workspace symlink points into: Claude Code resolves the symlink and asks for permission for a path outside the working directories. An entry that is not an absolute path (including `~/...`) is ignored, with one warning at startup. The list is read from the config file at each Claude Code launch, so a change (by `/config set`, the app editor or a hand edit) reaches the next new or resumed session; a running session keeps the folders it started with. It does the same job as `additionalDirectories` in a Claude Code `settings.json`, but in foci.toml.

#### Extra writable paths — `[sandbox]`

`sandbox.writable_roots` is a list of **absolute paths**, default `[]`, available
for every agent. `[agents.sandbox] writable_roots` replaces the global list; an
unset per-agent list inherits, and an explicit `[]` removes inherited grants.
Paths need not exist when the config is loaded. Relative paths, `~` and empty
entries are rejected: supply full paths. Changes require a Foci restart.

```toml
[sandbox]
writable_roots = ["/home/rich/.config/gcloud", "/home/rich/git/project/.git"]

[[agents]]
id = "restricted"
[agents.sandbox]
writable_roots = []
```

Codex applies these **additional** grants only in `workspace-write`, at app-server
launch and on thread creation/fork (including removal of inherited parent
grants). **Codex 0.166.0 can retain saved roots on resume**, even after restarting
Foci. Foci logs an INFO when those roots differ from the current setting; start
a new thread or fork to apply changed grants. A fork of an older session gets
the current roots. Cold resume can add current grants to saved grants, but does
not remove saved grants; an already-loaded resume keeps its loaded roots.
The workspace and Codex's default temporary directories remain writable.
To grant git metadata access, list the actual `.git` directory, not just its
parent repository; worktree metadata is under the main repository's git dir.
Forced read-only exploration gets no writable roots. `read-only` and
`danger-full-access` keep their existing meanings. Nothing here changes network
policy, approval/reviewer settings, or Foci's command permission rules.

Foci launches Claude Code and opencode without a filesystem sandbox; neither
needs or consumes this setting. Their own tool permission checks still apply.
This does not override any independently configured sandbox in those tools.
The API backend is likewise unaffected. The setting belongs to `[sandbox]`,
**not** `[backend_config]`.

Example approval request for all agents (replaces the whole global list):

```sh
foci config set sandbox.writable_roots '["/home/rich/.config/gcloud", "/home/rich/git/project/.git"]'
foci config set 'agents[restricted].sandbox.writable_roots' '[]'
```

Codex launches in **Approve for me** mode by default: the `workspace-write` sandbox with `on-request` approvals routed to Codex automatic review. `backend_config.approvals_reviewer` accepts `auto_review` (the default when unset or empty) or `user` (human review). The same resolved reviewer is explicitly sent on app-server launch, thread creation and resume, so saved thread settings cannot override it. Foci refuses to start/resume if Codex returns a different or missing reviewer. `backend_config.sandbox` can override the sandbox; read-only exploration still forces `read-only`, independently of reviewer selection. These per-agent backend settings require a Foci restart to rebuild the shared backend instances; they do not modify `~/.codex/config.toml`.

For `backend = "claude-code"`, `backend_config.model` is a Claude Code model
name (`"opus"`, `"sonnet"`) or an exact id (`"claude-opus-5-5"`). A name follows
the installed Claude Code release: an upgrade can make `opus` mean a newer
model. New chats, and chats after `/reset`, start on what the name means then.
An open chat stays on the exact model it last ran on, also across a foci
restart, because its prompt cache is per model; it moves to what the name means
at its next compaction (#3508). If that model is no longer available, the chat
goes on under the name with its history. Changing `backend_config.model` moves
open chats at their next launch. To keep every chat on one model, set its exact
id.

For `backend = "codex"`, `model` may be either an exact app-server catalogue
ID or a case-insensitive substring alias:

```toml
[[agents]]
id = "coder"
backend = "codex"
backend_config.model = "luna"
```

After the Codex app-server initializes, Foci resolves the value against
`model/list`. Exact IDs always win; otherwise matching IDs are ranked by their
numeric version components, so the newest/highest matching model is selected
(for example, `luna` prefers `gpt-5.7-luna` over `gpt-5.6-luna`). The canonical
ID is sent in `thread/start`. `/model` uses the same resolver for per-session
overrides and persists the canonical `codex/<id>` value; resumed sessions apply
that override in their next `turn/start`.

`batch_model` is the model foci's own small background jobs run on — the `foci_summary` tool and the `/prompts diff` summary — named as the agent's backend names models (`haiku` for Claude Code, `provider/model` for opencode) and passed to the backend as written. It wins over the global `[cc_backend]` / `[opencode_backend]` `batch_model`; `""` runs those jobs on the agent's own model. With none set (#3440, Dick 2026-12-12: internal-use model keys default to the fast model), the jobs leave the backend and foci's fast model answers them directly (the fast-summary target: `[platforms.app] pin_summary_model`, unset the `[groups]` fast model), booked on the calling session; only when no fast model can be called (no fast or powerful group, `pin_summary_model = "off"`, the app provider not running) do they run as a batch on the old default: `haiku` on Claude Code, the agent's own model elsewhere. Live: a change applies to the next job. Nudge extraction follows the same rule with `nudge_extraction_model`. Consolidation and the spawn tool's one-shot modes (unless the spawn names a `model`) run on the agent's own model.

Per-agent `allowed_tools` accepts either a comma-separated string (`"Bash(git:*), Read"`) or a TOML array (`["Bash(git:*)", "Read"]`). It is merged with the global `[cc_backend] default_allowed_tools` list (see below) before launch — you don't need to repeat the defaults here.

### Global CC backend defaults — `[cc_backend]`

Applies to every agent whose `backend` is `claude-code`:

```toml
[cc_backend]
# default_allowed_tools — permission rules that every CC agent receives via
# --allowedTools, merged with per-agent backend_config.allowed_tools. Uses the
# same rule syntax as settings.json permissions.allow.
#
# Factory default (applied when the key is not set in TOML):
#   ["Read(/tmp/**)", "Edit(/tmp/**)", "MultiEdit(/tmp/**)"]
#
# Set to an empty list to disable, or override with your own rules:
# default_allowed_tools = ["Edit(/tmp/**)", "Bash(git:*)"]

# binary — path or name of the `claude` executable spawned for CC agents.
# Empty (the default) → "claude", resolved via $PATH. A per-agent
# backend_config.binary overrides this.
# binary = "/usr/local/bin/claude"

# background_task_max_age — how long a spawned background task (an Agent-tool
# subagent or a run_in_background Bash) stays tracked without a completion
# signal before it is pruned. The tracker holds system injections (reflection,
# keepalive, memory) while background work is outstanding so their output can't
# poison the resulting autonomous run's delivery; the prune is the backstop that
# unwedges the gate if a completion notification is ever missed. Empty → 2h.
# Raise it above your longest background job's runtime so a genuinely-long job
# isn't pruned (and its injections released) while still running.
# background_task_max_age = "2h"

# batch_model — model for foci's own small background jobs (foci_summary, the
# /prompts diff summary) on every CC agent, passed to Claude Code as written.
# Unset: foci's fast model answers them directly, outside Claude Code
# (pin_summary_model, unset the [groups] fast model); haiku only when no fast
# model can be called. Set "" to run them on each agent's own model. A
# per-agent backend_config.batch_model overrides this. Live.
# batch_model = "haiku"
```

The factory default grants CC agents free read/write access to `/tmp` so they can use the system scratch directory without a permission round-trip. Override if your deployment uses a different scratch path or wants a tighter default.

`background_task_max_age` only needs raising if you routinely background jobs (subagents or `run_in_background` Bash) that run longer than 2 hours; the default is well beyond any typical run.

`[cc_backend]` also takes `[[cc_backend.pretool_rules]]` and `[[cc_backend.stop_rules]]` (below): rules for every `claude-code` agent, merged by name with each agent's own. The pretool rules also apply to every `codex` agent, through codex's PreToolUse hook (#3491): there only rules for `Bash` (keyed on `command`), `apply_patch` (its `command` is the patch text) and any-tool rules can deny a call; foci logs at each codex app-server launch which rules can and cannot apply.

#### PreToolUse rules — `[[cc_backend.pretool_rules]]`

`claude-code` agents run every call to a named tool past a set of deny rules before it executes. A matching rule stops the call, and the agent gets the rule's `reason` as the tool's error result, so the reason should say what to do instead. Rules can only deny. There is no allow action, because a hook allow would bypass foci's permission prompts.

These rules ship preinstalled:

| name | tool | why |
|---|---|---|
| `ask_user_question` | `AskUserQuestion` | Redirects to the `foci_ask` shell function. |
| `cron_create` | `CronCreate` | CC's cron jobs are session-only and are lost on restart, reload or compaction. Redirects repeating events to crontab and one-shots to `foci_remind`. |
| `schedule_wakeup` | `ScheduleWakeup` | CC's `/loop` dynamic-mode wakeups are session-only and are lost on restart, reload or compaction. Redirects one-shot wakeups to `foci_remind --wake` (restored at startup) and repeating events to crontab. |
| `kill_by_pattern` | `Bash` | Denies killing by full command line: `pkill -f`, `kill $(pgrep -f ...)`, `pgrep -f ... \| xargs kill`. The pattern is in the calling shell's own command line, so the match kills that shell (exit 144) and leaves the target half-dead. Allowed with `-A` (`--ignore-ancestors`), which excludes the shell; a `pgrep -f` that only lists is never denied. A `when` check decides, so the hook spawns bash once per `pkill`/`pgrep` call. |
| `grep_option_after_dashdash` | `Bash` | Denies grep/egrep/fgrep/zgrep/rg/ugrep with an option-shaped word after the pattern that follows a standalone `--`, e.g. `grep -rqw -- "$n" DIR --include=*.go`. `--` ends option parsing, so that word is read as a file: the filter is silently not applied, and the missing-file error can turn the exit status into "no match". The pattern itself may start with `-`. |

Rules merge by `name` in three layers: the preinstalled rules, then `[[cc_backend.pretool_rules]]`, then the agent's `[[agents.backend_config.pretool_rules]]`. A later layer only needs to give the fields it changes:

```toml
# Global: add a rule.
[[cc_backend.pretool_rules]]
name = "no_force_push"
tool = "Bash"                                  # exact tool name
command = 'git (\S+ )*push (\S+ )*--force'      # Bash only; see below
reason = "Force-pushing is not allowed. Push normally, or ask the user."
# action = "deny"                              # the default, and the only action

# Per agent: switch a preinstalled rule off, or reword it.
[[agents]]
id = "coder"
[[agents.backend_config.pretool_rules]]
name = "ask_user_question"
enabled = false
```

An unknown key in a rule (a typo, or a key newer than the running binary) is a config load error, not the usual unknown-key warning: ignored, it would leave the rule with fewer constraints than written, and a rule whose only constraint is dropped denies every call of its tool. `foci pretool list` and `foci check config` report it; a gateway that hits it on a rule re-read keeps its last good rules.

A rule matches a call to its `tool` when every constraint it gives holds. Each constraint takes one regex or a list of them, and any one of a list may match:

| key | matched against |
|---|---|
| `command` | `Bash` only. Each simple command in the script, separately. See below. |
| `input.<field>` | The raw value of that tool-input field, e.g. `input.command` or `input.file_path`. A string is matched as-is; any other value against its JSON text. A missing field means no match. |
| `cwd` | The session's working directory when the call is made. It follows a `cd` from an earlier Bash call, but not a `cd` earlier in the same command. |
| `background`, `subshell`, `output` | `Bash` only. `true` or `false`: the rule applies only to commands with that fact. See "Shell facts" below. |

**`command` patterns.** The command is parsed as a bash script and split into its simple commands: `cd /r && git add .` is `cd /r` and `git add .`, and commands inside `( )`, `$( )`, `if` and loops count too. Each pattern is matched from the start of each command, so `git add` matches `git add x` but not `echo git add`. The text a pattern sees is the command's words joined by single spaces, with quotes removed and whitespace inside a quoted word shown as `␣`. `git commit -m "fix merge; add -A"` is seen as `git commit -m fix␣merge;␣add␣-A`, so `\S+` is always exactly one word and a pattern cannot match text inside a message or a quoted argument. Leading `VAR=x` assignments and redirections, including heredoc bodies, are left out. Expansions keep their `$` form (`"$HOME/x"` is seen as `$HOME/x`). A command that does not parse as bash matches no `command` pattern. `(\S+ )*` is the idiom for "any words", e.g. to skip git's global options: `git (\S+ )*worktree add`.

**Shell facts (#2040).** Do not regex the raw command text (`input.command`, or `$TOOL_INPUT_COMMAND` in a `when` check) for shell structure. Raw text cannot tell an operator from data: an `&` or a `cd` line inside a heredoc body or a quoted string reads the same as a real one. The parser already knows the difference, so rules can use what it found instead. For each simple command:

| fact | true when | rule key | `when` input |
|---|---|---|---|
| background | It runs asynchronously: its statement ends in `&`, or it is inside one that does, so the call can return before it finishes. `&&`, `&>`, `>&2` and `\|&` are not backgrounding. | `background` | |
| subshell | It runs in a child shell: inside `( )`, `$( )` or `<( )`, in a pipeline, or backgrounded. A `cd` or variable it sets does not persist. `{ }`, `if`/loop bodies and `&&` chains run in the main shell. | `subshell` | |
| output | Its stdout reaches the tool result: not redirected (`>&2` still counts), not piped into another command, not captured by `$( )`. A redirect on an enclosing `{ }` or loop applies to what is inside it. | `output` | |
| directory | The absolute directory it runs in, after any `cd`/`pushd` before it in the same shell. `~` and `$HOME` are resolved; any other expansion (`cd "$W"`), `cd -` or `popd` makes it unknown (empty). A `cd` in a branch is assumed to happen. | | `$CMD_DIR` |
| operator | What joins it to the command before it: `&&`, `\|\|`, `;` (also a newline), `&`, `\|`, `\|&`, or empty for the first. The first command in a group, subshell or body takes the operator in front of that group; an `if`'s then-branch counts as `&&` and its else-branch as `\|\|`. | | `$CMD_OP` |
| pipe | The commands downstream of it in its pipeline (`make \| tee l \| tail` gives `make` the pipe `tee l`, `tail`). | | `$CMD_PIPE`, one per line |

And for the whole call: `$TOOL_COMMANDS` (every simple command, one per line, in the form `command` patterns see) and `$TOOL_END_DIR` (the main shell's directory after the call, which is where the next call starts; empty if unknown). `foci pretool test -v` prints each command's facts.

A rule that sets `background`, `subshell` or `output` applies to the commands that have those values and match its `command` patterns, if it has any. With no patterns it applies to any command with those values. A `when` check then runs once for each such command, with that command's `$CMD_*`:

```toml
[[agents.backend_config.pretool_rules]]
name = "no_background"
tool = "Bash"
background = true              # a real &, not one in a heredoc, a quote or &&
reason = "Use the Bash tool's run_in_background parameter instead of &."

[[agents.backend_config.pretool_rules]]
name = "no_persisted_cd"
tool = "Bash"
command = '(cd|pushd)( |$)'
subshell = false               # (cd /x && make) is fine: it doesn't persist
reason = "Do not cd in the main shell; use make -C / git -C, or a subshell."

[[agents.backend_config.pretool_rules]]
name = "worktree_remove_gated"
tool = "Bash"
command = 'git (\S+ )*worktree remove( |$)'
when = '''
case $CMD_OP in ';'|'||') ;; *) exit 1 ;; esac          # not chained with &&...
printf '%s\n' "$TOOL_COMMANDS" | grep -Eq '^(git (\S+ )*merge|make (\S+ )*land)( |$)'   # ...after a merge
'''
reason = "Chain the cleanup on the merge with &&."
```

A raw `input.command` pattern still works, for text that is not shell structure.

**`when`: checking live state (#2034).** Patterns only see the call's text. For a rule that depends on state (the branch a repo is on, whether a file has uncommitted edits, what a file's head says), add a `when` bash script. It runs only after every other constraint holds, and the rule denies **iff it exits 0**. Exit 1 is the ordinary "no". Anything else (another exit status, a timeout, bash failing to start) **fails open**: the call is not denied, and the failure is logged at WARN as `pretool_when_error` (and shown by `foci pretool test`). Each run is limited to 2 s, and all the checks for one call to 5 s, well inside CC's 10 s hook timeout.

The script gets:

| | |
|---|---|
| `$1`, `$2`, ... | For a `Bash` rule with `command` patterns or a shell-fact key, the words of the matched command (`git -C /r checkout -- f` gives `$1=git $2=-C $3=/r ...`). Quotes are removed; expansions arrive in their `$` form, unexpanded. If several commands match, the script runs once for each until one exits 0. |
| `$0` | The rule name. |
| `$TOOL_INPUT_<FIELD>` | Each top-level string field of the tool input, upper-cased, other characters as `_`: `$TOOL_INPUT_FILE_PATH`, `$TOOL_INPUT_COMMAND`. |
| `$TOOL_INPUT`, stdin | The whole tool input as JSON. |
| `$TOOL_NAME`, `$TOOL_CWD` | The tool, and the session's working directory. The script also runs in that directory. |
| `$CMD_DIR`, `$CMD_OP`, `$CMD_PIPE` | For a `Bash` rule with `command` patterns or a shell-fact key, the matched command's directory, operator and pipe (see "Shell facts" above). |
| `$TOOL_COMMANDS`, `$TOOL_END_DIR` | For any `Bash` rule, the script's commands and the main shell's final directory. |

The rest of its environment is the CC session's, minus `BASH_ENV` and `ENV`. It runs as the agent's user, so it sees what the agent sees. Keep checks fast and read-only: one runs for every call the patterns match. A check that makes an exit status other than 0 or 1 mean "no" (for example `git diff --quiet`, which exits 1 when there ARE changes) must map it explicitly, since `!` would turn an error into a deny:

```toml
[[agents.backend_config.pretool_rules]]
name = "golden_skill_edit"
tool = "Edit"
input.file_path = '^/home/foci/shared/skills/'
when = 'head -n 5 -- "$TOOL_INPUT_FILE_PATH" 2>/dev/null | grep -q "GOLDEN:"'
reason = "This skill file ships with foci and is overwritten on restart. Edit it in the foci repo."

[[agents.backend_config.pretool_rules]]
name = "commit_on_main"
tool = "Bash"
command = 'git (\S+ )*commit( |$)'
when = '''
shift; repo=$CMD_DIR                   # after any cd earlier in the command
while [ $# -gt 0 ]; do
  case $1 in
    -C) case $2 in /*) repo=$2 ;; *) [ -n "$repo" ] && repo=$repo/$2 ;; esac; shift 2 ;;
    -c) shift 2 ;;
    *) break ;;
  esac
done
[ -n "$repo" ] || exit 1               # cd "$W": directory unknown
top=$(git -C "$repo" rev-parse --show-toplevel 2>/dev/null) || exit 1
[ "$top" = /home/rich/git/foci ] || exit 1
[ "$(git -C "$repo" symbolic-ref --short -q HEAD)" = main ]
'''
reason = "Do not commit on main in the foci main checkout. Work in a worktree."
```

A `cd` earlier in the same command is not reflected in `$TOOL_CWD` (see `cwd` above), nor in the directory the check runs in. A check that resolves a path or repo for the matched command should start from `$CMD_DIR` (and treat an empty one as unknown), then honour `git -C`/`make -C`.

**Test examples (#2039).** A rule can carry its own test cases, so a rule that stops matching what it was written for is caught automatically. Two optional keys, each a list:

```toml
[[cc_backend.pretool_rules]]
name = "no_rm"
tool = "Bash"
command = '(sudo (\S+ )*)?rm( |$)'
deny_examples  = ["rm -rf /tmp/x", "sudo rm /x"]
allow_examples = ["trash /tmp/x", { cmd = "git rm --cached f", cwd = "/tmp" }]
reason = "..."
```

An entry is either:

- a string: a bash command for a `Bash` rule, the tool's input object as JSON for any other tool (`'{"file_path":"/etc/passwd"}'`), or
- a table `{ cmd = "...", cwd = "/abs/path" }` — `Bash` rules only — when the working directory the call is made from matters (`when` checks and `cwd` patterns).

Examples merge like every other field (a later layer that sets them replaces the earlier layer's list) and are checked against the agent's **resolved** rule set with the same matching the gateway uses:

- A **deny** example passes only if the resolved set's matching rule is this rule. If a different rule matches first, it fails and the report names the rule that matched instead — that rule may not deny for the reason this one was written for.
- An **allow** example passes if this rule is not the matching rule. Another rule matching is fine, but the report notes which one.
- A disabled rule's examples are not run.

Malformed examples are config load errors naming the rule: a table without `cmd`, an unknown table key, a table on a non-`Bash` rule, or a non-`Bash` rule's string example that is not valid JSON. An error is also reported when an override layer misshapes an example only after the merge.

Run them with `foci pretool test --all --agent <id>` (see CLI.md). `foci check config` runs them for every agent too, but **never evaluates a `when` script** (it runs as root during deploys, and the scripts come from a config file the foci user can write): a failing example of a rule without a `when` fails the check, while a rule with a `when` gets its examples checked against its patterns only and one WARN line (`when not evaluated`).

Check rules offline with `foci pretool list --agent <id>` and `foci pretool test --agent <id> --bash '<command>' [--cwd <dir>] [-v]` (see CLI.md). Rules are read from the config file each time foci launches a CC process (a new session, or a session resumed after an idle shutdown or a foci restart), so an edit applies from the next launch without a restart. A CC process already running keeps the rules it was launched with. If the file does not load at that moment, the session keeps the last rules that did. Each deny is logged as `pretool_rule_deny`.

#### Stop rules — `[[cc_backend.stop_rules]]` and `[[agents.backend_config.stop_rules]]`

`claude-code` agents can check the end of each turn. If the turn's final reply matches a rule's `text`, foci blocks the stop. The agent gets the rule's `reason` and carries on with the same turn. A rule can also have a `when` check, a bash script that decides whether the match counts. foci adds no condition of its own: a rule with no `when` blocks on the text alone (#3454).

A turn is blocked at most once. After a block, the next stop in that turn is always allowed.

No rules ship preinstalled. Rules come from two layers, merged by name the same way as `pretool_rules`: `[[cc_backend.stop_rules]]` applies to every `claude-code` agent, then each agent's `[[agents.backend_config.stop_rules]]`. An agent entry with the same `name` as a global rule gives only the fields it changes; an agent entry with a new name adds a rule for that agent. An agent with no rules after the merge gets no Stop hook.

```toml
[[cc_backend.stop_rules]]   # or [[agents.backend_config.stop_rules]] for one agent
name = "no_shall_i"
# Regexes matched against the final reply; any one may match. Use (?i) for case-insensitive.
# ''' strings keep backslashes literal and may contain a single quote.
text = ['(?i)\bshall I (go ahead|proceed)\?', '(?i)\bwant me to (go ahead|proceed)\?']
# Optional. A bash script run only after the text matches: exit 0 = the rule applies.
when = '[ ! -e /tmp/ask-first ]'
# Optional. {match} is replaced by the text that matched, and {name} by the rule's name.
# Without a reason, foci uses:
# 'Your reply says "{match}", which the stop rule {name} does not allow at the end of a turn.
#  Put that right, then finish.'
reason = 'You ended with "{match}". Do the work now.'
# enabled = false switches the rule off without deleting it.
```

To change a global rule for one agent, repeat its `name` in that agent's layer with only the changed fields:

```toml
[[agents.backend_config.stop_rules]]
name = "no_shall_i"
enabled = false            # this agent opts out; or set a new reason/text/when instead
```

Names must be unique within a layer. Every pattern must compile and must not be empty, and a `when` must parse as bash. A layer may leave out `text` when it overrides a rule another layer defines, but every enabled rule must have `text` after the merge, or the config does not load. An unknown key is a config load error, as it is for `pretool_rules`.

**The `when` check** has the same outcomes and time limits as a pretool rule's: exit 0 means the rule applies, exit 1 means it does not, and any other result (another exit status, a timeout after 2 s, bash not starting) **fails open**. The turn then ends normally and foci logs a warning. All checks for one stop share 5 s. The check runs once for each distinct text the rule matched, until one run exits 0. It gets:

| Name | Value |
|---|---|
| `$0` | the rule's name |
| `$STOP_MATCH` | the text that matched |
| `$STOP_TEXT`, and stdin | the whole final reply |
| `$STOP_TRANSCRIPT_PATH` | the session's Claude Code transcript (JSONL) |
| `$STOP_PROMPT_ID` | the id of the prompt that began the turn. The turn is the part of the transcript from the first line with that `promptId` |
| `$STOP_CWD`, and the working directory | the session's working directory |

It runs at the end of the turn, so keep it read-only.

**Example: work announced but not started.** `announce_start` catches a reply like "I'm starting the build now" that ends the turn with nothing started (#2089). Its `when` holds the rule's two conditions, and you can change them there. The phrase must be the agent's own words, not a quotation. And no call in the turn may have started background work: a background Bash call, a background subagent, a Monitor, or a background `foci_spawn`. It needs `jq`.

```toml
[[cc_backend.stop_rules]]
name = "announce_start"
text = [
  '''(?i)\b(I'm|I am) (now )?(starting|launching|kicking off|dispatching|sending|running|firing)\b''',
  '''(?i)\bI'll (now|immediately) (start|launch|kick off|dispatch|send|run|fire)\b''',
  '''(?i)\b(I'm|I am) (starting|launching|kicking off|dispatching|firing) .{1,40} now\b''',
]
reason = 'Your reply says you are starting something ("{match}"), but nothing is running. Start it now, or say plainly that it is deferred.'
when = '''
# Exit 0 (block) only if the reply says it in its own words and the turn launched nothing.
set -o pipefail

# 1. Is the phrase still there once quoted text is cut out: code blocks,
#    blockquotes, `code`, and text in double, curly or single quotes?
own=$(jq -n '
  def cut(re): gsub(re; "\u0001");
  env.STOP_TEXT
  | cut("(?:\\A|(?<=\n))[ \t]*(?<f>```+|~~~+)[\\s\\S]*?(?:\n[ \t]*\\k<f>|\\z)")
  | cut("(?:\\A|(?<=\n))[ \t]*>[^\n]*")
  | cut("(?<t>`+)(?:[^`\n]|\n(?![ \t]*\n))+?\\k<t>")
  | cut("(?<!\\w)\"(?:[^\"\n]|\n(?![ \t]*\n))+\"(?!\\w)")
  | cut("“[^”]*”")
  | cut("(?<!\\w)‘[^\n]*?’(?!\\w)")
  | cut("(?<!\\w)\u0027[^\n]*?\u0027(?!\\w)")
  | contains(env.STOP_MATCH)') || exit 2
[ "$own" = true ] || exit 1

# 2. Did a call in this turn report background work? The turn runs from the
#    first transcript line with its prompt id to the end.
[ -n "$STOP_PROMPT_ID" ] || { echo "no prompt id" >&2; exit 2; }
from=$(grep -n -m1 -F "\"promptId\":\"$STOP_PROMPT_ID\"" "$STOP_TRANSCRIPT_PATH" | cut -d: -f1) ||
  { echo "turn not found in the transcript" >&2; exit 2; }
launched=$(tail -n "+$from" "$STOP_TRANSCRIPT_PATH" | jq -nR '
  [inputs | fromjson? | select(.isSidechain != true)] as $turn
  | ([$turn[] | select(.type == "assistant") | .message.content | arrays[] | select(.type == "tool_use")
      | {(.id): (if .name == "Bash" and (.input.command // "" | test("(^|[\\s;&|(])foci_spawn\\s")) then "spawn" else .name end)}]
     | add // {}) as $call
  | any($turn[] | select(.type == "user") | (.toolUseResult | objects // {}) as $r
        | .message.content | arrays[] | select(.type == "tool_result")
        | $call[.tool_use_id] as $name | (.content | tostring) as $out
        # Background Bash; a background subagent; Monitor.
        | ($r.backgroundTaskId // "") != "" or $r.isAsync == true or $r.status == "async_launched"
          or ($name == "Monitor" and ($r.taskId // "") != "")
          # foci_spawn: any line of its start message, as its output is often piped through head or tail.
          or ($name == "spawn" and ($out | test("started in background\\.|QUEUED, not started|Spawn: spawn-|Background ID: ")));
        .)') || exit 2
[ "$launched" = false ]
'''
```

The patterns are a heuristic, so expect false positives. Every evaluation is logged as `stop_rule_eval`: one line for each rule whose text matched, with the outcome, the rule, whether it blocked and a short excerpt, or one `pass` line when no rule matched. The outcomes are `fire` (blocked), `pass` (no rule matched), `pass_when` (the text matched, but the `when` check said no), `pass_active` (the text matched, but the turn was already blocked once) and `pass_error` (the text matched, but the `when` check failed; this one logs at WARN, with the error). Grep for them to measure a rule before tightening it. Rules are re-read from the config file at each CC launch, the same way as `pretool_rules`.

### Available backends

| Backend | Description |
|---|---|
| `"api"` (default) | Traditional agent loop — Foci calls LLM API, executes tools, manages sessions. |
| `"claude-code"` | Claude Code via stream-json protocol (ccstream). Structured NDJSON stdin/stdout; no tmux. |
| `"codex"` | OpenAI Codex via the app-server JSON-RPC protocol. Model catalogue, aliases, effort levels, and per-session model overrides are resolved through `model/list`. |
| `"opencode"` | OpenCode via HTTP/SSE server protocol. One `opencode serve` subprocess per agent, shared across sessions. |

### Global OpenCode backend defaults — `[opencode_backend]`

Applies to every agent whose `backend` is `opencode`:

```toml
[opencode_backend]
# binary — path to the opencode executable. Default "" → "opencode"
# resolved via $PATH. Per-agent backend_config.binary overrides.
# binary = "/usr/local/bin/opencode"

# hostname — bind address for the opencode serve subprocess.
# Default "127.0.0.1" (loopback only — never exposed to the network).
# hostname = "127.0.0.1"

# port — TCP port for the opencode server. 0 = pick a free port per
# Server. Non-zero pins the port (useful for debugging).
# port = 0

# server_auth — HTTP basic auth password for the opencode server.
# Empty = no auth (safe on loopback). Non-empty = requires password.
# Passed to opencode via OPENCODE_SERVER_PASSWORD env var.
# server_auth = ""

# default_permission — opencode permission mode applied at Start to the
# session's own ruleset (PATCH /session/:id: per session, enforced by
# opencode; a /mode in one session no longer touches any other).
# "ask" = prompt for every tool; "allow" = auto-approve; "deny" = block.
# "allow" also drops opencode's built-in .env read guard for that
# session — allow means allow ("/mode plan" keeps it: its read-allow
# re-states the guard, so secret files still prompt).
# Precedence: opencode resolves each ask over its agent defaults
# followed by the session rules (last match wins), so the rules foci
# applies outrank the agent's own config — a "deny" in the workspace's
# opencode.json does not beat a session "allow" from default_permission
# or /mode.
# A failed apply logs a WARN and Start continues; the session then runs
# under opencode's own permissive defaults, so check the log when a
# lock-down ("ask"/"deny") matters.
# Unset (as above) = no permission request at Start at all. This global
# is folded into every opencode agent's backend_config;
# [[agents]].backend_config.default_permission wins.
# default_permission = "deny"

# batch_model — model for foci's own small background jobs (foci_summary, the
# /prompts diff summary) on every opencode agent, as opencode names it
# (provider/model). Unset: foci's fast model answers them directly (as for
# [cc_backend]); each agent's own model only when no fast model can be
# called. Set "" for each agent's own model. A per-agent
# backend_config.batch_model overrides this. Live.
# batch_model = "zai-coding-plan/glm-4.6"
```

### See also

For protocol details, what runs on the delegated path vs. what's skipped, command passthrough behaviour, and choosing between flavours, see [BACKENDS.md](BACKENDS.md). For the wiring (process spawn, JSONL watcher, paste-buffer mechanism, permission flow), see [WIRING.md](WIRING.md).

---

## Path Resolution

All path config fields are resolved at startup. Throughout this document,
`$HOME` in a path default means foci's **install root**: `$FOCI_HOME` when set
(the macOS LaunchAgent sets it to `~/foci` and leaves `HOME` as your real home,
see [INSTALL.md](INSTALL.md#macos)), else `$HOME`, which on Linux is `/home/foci`.

1. **Absolute paths** are used as-is
2. **Relative paths** resolve against `$HOME` (not the config directory, not CWD)
3. **`data_dir`** controls data file placement — DB, state, and session files resolve against it. `""` defaults to `$HOME/data/`

### Default zero-config layout

With no path fields set, files auto-organize under `$HOME`:

```
$HOME/
  logs/foci.log          ← event log
  logs/api.jsonl         ← API call log (JSONL)
  logs/api-payload.jsonl ← full payload log (if enabled)
  data/api.db            ← API call log (SQLite)
  data/sessions/         ← session JSONL files
  data/state.db          ← persistent state
  data/memory.db         ← memory FTS index (shared mode only)
  data/WELCOME.md        ← welcome/changelog file
  <agent-workspace>/
    .data/
      conversation.db    ← conversation SQLite log
      reminders.db       ← reminder store
      scratchpad.db       ← scratchpad store
      todo.db            ← todo store
      tasklist.db        ← task list store
      memory.db          ← memory FTS index (per-agent mode)
      search.bleve       ← bleve search index (per-agent mode)
```

Per-agent databases are automatically migrated from the old shared `data_dir` layout on first startup.

### Overriding with `data_dir`

```toml
data_dir = "/opt/foci/data"
```

All data files (`*.db`, `sessions/`) resolve under `/opt/foci/data/`. Log files are unaffected — they use their own paths.

A relative `data_dir` resolves against `$HOME`:

```toml
data_dir = "myapp/data"   # → $HOME/myapp/data/
```

### Explicit absolute paths

Any field set to an absolute path overrides all resolution:

```toml
[logging]
event_file = "/var/log/foci/foci.log"
api_file = "/var/log/foci/api.jsonl"
conversation_log = true

[sessions]
dir = "/var/data/foci/sessions"
```

---

## Runtime Environment Variables

| Variable | Description |
|----------|-------------|
| `FOCI_TMPDIR` | Overrides the canonical temp root (default `/tmp/foci`, falling back to `/tmp/foci-<uid>` then the OS temp dir if unwritable). All foci temp state — exec-bridge sockets, spawn sandboxes, session-env files — lives under this root (app blobs live under `data_dir`, not here). At startup each gateway wipes orphaned state from this root, but it skips the wipe (logging `temp cleanup skipped: <why>`) while any other living foci gateway uses the same root, or when it cannot check the root's lock file (`.gateway.lock`, held by every gateway for its whole life); a crashed or restarted gateway's leftovers are wiped by the next start. Set it to run two foci instances on one host without sharing temp state (two instances on one root no longer wipe each other's state, but one that starts while the other runs reclaims nothing); the Makefile test targets set it (alongside `TMPDIR`) to a per-run directory so tests never touch a live install's temp state. An unusable value falls through to the default ladder. **Ad-hoc manual debug runs** (a one-off `go test` invocation with a custom scratch dir, outside `make test`/`make integration`) should point this at `/tmp/fgw/<name>`, never `/tmp/foci/<name>`: `/tmp/fgw` gets a daily cron sweep of anything older than 24h (`find /tmp/fgw -mindepth 1 -maxdepth 1 -mmin +1440 -exec rm -rf {} +`), while `/tmp/foci` — the live server root — has no age-based sweep at all, so an override that lands there survives forever if the run is killed before its own cleanup runs (confirmed: #1507 found 260 such abandoned directories, 2.6GB, in `/tmp/foci`). |

---

## Recommended Directory Layout

For new installs, `setup.sh` creates this structure:

```
/home/foci/
  config/            — foci.toml, secrets.toml
  data/              — api.db, state.db, sessions/, WELCOME.md (shared databases)
  logs/              — foci.log, api.jsonl, api-payload.jsonl
  shared/            — skills/, scripts/
  <agent-id>/        — agent workspace (IDENTITY.md, SOUL.md, memory/, etc.)
    .data/           — per-agent databases (conversation.db, reminders.db, etc.)
```

The key config fields that wire this up:

```toml
data_dir = "/home/foci/data"

[sessions]
dir = "/home/foci/data/sessions"

[logging]
event_file = "/home/foci/logs/foci.log"
api_file = "/home/foci/logs/api.jsonl"
conversation_log = true

[skills]
dir = "/home/foci/shared/skills"

welcome_file = "/home/foci/data/WELCOME.md"
```

Existing flat-layout installs continue to work unchanged. To migrate, run `scripts/migrate-homedir.sh`.

---

## `secrets.toml`

Credentials file. Lives alongside `foci.toml`. Protected at the OS level by the `foci-secrets` group — see [SECRETS.md](SECRETS.md) for the full security model and setup instructions.

```toml
[anthropic]
api_key = "sk-ant-api03-..."

[telegram]
bot_token = "123456:ABC..."
primary = "123456:ABC..."
secondary = "789012:DEF..."

[brave]
api_key = "BSA..."

[openai]
api_key = "sk-..."

[groq]
api_key = "gsk_..."

[openrouter]
api_key = "sk-or-..."

[custom]
github_token = "ghp_..."
allowed_hosts = ["api.github.com"]
```

All secrets override their corresponding `foci.toml` values.

### `allowed_hosts`

Each section can include an `allowed_hosts` array restricting which hosts that section's secrets can be sent to via the `http_request` tool. Secrets without `allowed_hosts` can only be used in exec commands.

```toml
[myapi]
token = "sk-..."
allowed_hosts = ["api.example.com", "api.backup.example.com"]
```

Host matching is case-insensitive (per RFC 4343). Ports are ignored — `api.example.com:8443` matches `api.example.com`. See [SECRETS.md](SECRETS.md) for the full security model.

### `allowed_agents` / `denied_agents`

Each global section can restrict which agents may access it using a whitelist (`allowed_agents`) or blacklist (`denied_agents`). Restrictions are optional — by default all agents see all global sections.

```toml
[shared_api]
token = "shared_token"
allowed_agents = ["alice", "bob"]    # only these agents see this section

[internal]
token = "internal_token"
denied_agents = ["untrusted"]        # everyone except these agents
```

Rules:
- `allowed_agents` — only listed agents can access the section (whitelist)
- `denied_agents` — listed agents are excluded, all others can access (blacklist)
- A section **cannot** have both `allowed_agents` and `denied_agents` — this is a load error
- Restrictions apply to global sections only. Agent-specific `[agents.ID.section]` values are always visible to that agent, even if the global section denies them
- When multiple agents exist but no sections have any agent restrictions, a startup warning is logged

For agent-specific secret values (rather than restricting a shared section), use per-agent overrides instead — see below.

### Per-agent overrides

Agents can have their own secret values via `[agents.ID.section]` tables. Agent-specific values override globals for the same key; keys not overridden fall back to globals. Each agent only sees its own overrides.

```toml
[custom]
github_token = "ghp_default"
allowed_hosts = ["api.github.com"]

[agents.fotini.custom]
github_token = "ghp_fotini_account"

[agents.fotini.myapi]
token = "sk-fotini-api"
allowed_hosts = ["api.fotini.com"]
```

In this example, agent `fotini` sees `custom.github_token = "ghp_fotini_account"` (override) and inherits `custom.allowed_hosts` from the global section. It also gets the additional `myapi.token` secret. Other agents see the global `ghp_default` value and do not see `myapi.token`.

Per-agent scoping applies to: exec `{{secret:NAME}}` templates, `http_request` secret resolution, and system prompt secret names. Built-in credential resolution (anthropic.api_key, telegram bot tokens, brave API key) remains global — these are process-wide settings. Output redaction is not scoped: it has one list for all agents (see [SECRETS.md](SECRETS.md#where-output-is-redacted)).

---

## Minimal Example

```toml
[agent]
id = "main"
model = "anthropic/claude-haiku-4-5"
workspace = "/home/foci/character"

[[platforms]]
id = "telegram"
[platforms.access]
allowed_users = ["123456789"]

[sessions]
dir = "/home/foci/sessions"

[memory]
dir = "/home/foci/character/memory"

[logging]
level = "INFO"
```

With `secrets.toml`:
```toml
[anthropic]
api_key = "sk-ant-api03-..."

[telegram]
bot_token = "123456:ABC..."
```

---

## Full Example

```toml
[agent]
id = "main"
workspace = "/home/foci/character"

[agent.system]
system_files = ["IDENTITY.md", "SOUL.md", "AGENTS.md", "TOOLS.md", "USER.md", "MEMORY.md", "KEEPALIVE.md"]

[[platforms]]
id = "telegram"
[platforms.access]
allowed_users = ["123456789"]

[sessions]
dir = "/home/foci/sessions"
compaction_threshold = 0.8

[memory]
dir = "/home/foci/character/memory"
reindex_debounce = "500ms"

[http]
port = 18791
bind = "127.0.0.1"

[logging]
level = "INFO"
event_file = "/home/foci/foci.log"
api_file = "/home/foci/api.jsonl"
conversation_log = true
full_payload = true
payload_file = "/home/foci/api-payload.jsonl"

[[tts]]
id = "openrouter"
format = "openai"
endpoint = "https://openrouter.ai/api/v1/audio/speech"
model = "openai/tts-1-mini"
voice = "alloy"
rate = 1.2
secret = "openrouter.api_key"

[[stt]]
id = "groq-whisper"
format = "openai"
endpoint = "https://api.groq.com/openai/v1/audio/transcriptions"
model = "whisper-large-v3"
secret = "groq.api_key"

[tools]
tmux_cols = 300
tmux_rows = 30

[skills]
dir = "/home/foci/skills"

[[commands]]
name = "reheat"
description = "Clear API cooldowns"
script = "/home/foci/scripts/reheat.sh"
timeout = 10
```
