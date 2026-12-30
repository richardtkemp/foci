<!-- GOLDEN: ships with foci (shared/skills/foci-debugging/). Overwritten on restart — edit in the foci repo, not the deployed ~/shared/skills copy. -->

# Debugging app (FAP) delivery gaps — "a message never reached the phone"

The transport is ack-and-replay. `close 1006` every ~15s is normal mobile churn that replay absorbs: do not anchor on it.

**Use `app-delivery-background.md`** when the text came from an autonomous run (CC resumed itself after background work), or subagent output shows in the main chat.

## First: are the sockets usable?

Flapping is benign only when the handshake completes. A connect with no `hello` delivers nothing, yet still logs `device connected`:

```
grep -c 'device connected'  ~/logs/foci.log     # sockets opened
grep -c '\[app\] hello:'    ~/logs/foci.log     # sockets that became usable
```

A large gap = the app reaches the server and gets nothing; look for the WARN `consecutive app connects from device=…`. No `hello:` line = the socket died before `hello`; `resume=0` = it resumed nothing. Both give zero `replayTo`. `resume=0` is not a corrupt client DB: a minimal hello and an empty local snapshot both send it, and only the client's own `hello=minimal` line separates them.

**Read the close reason from the code that emits it.** Client (`FapClient.kt`): `release()` sends `"backgrounded"`, an orphan connect sends `"superseded"`, and `pending.cancel()` aborts a handshake with no close frame (a sub-second `1006` on the server). Server (`hub.go`): `i/o timeout` is its own `pongWait`. If `replay GET` succeeds in the same seconds the upgrades die, suspect the upgrade path, not network or device.

## Approach: read the durable artifact, do not derive from code

1. **Query the frame store.** Every non-transient server→app frame is persisted verbatim to `~/data/app-frames.db`, `app_frames(conv_id, seq, wire, sent_ms, visible, preview)`, PK `(conv_id, seq)`:
   ```
   sqlite3 -readonly -safe ~/data/app-frames.db \
     "SELECT conv_id, count(*), datetime(max(sent_ms)/1000,'unixepoch','localtime') \
      FROM app_frames GROUP BY conv_id ORDER BY max(sent_ms) DESC LIMIT 8;"
   ```
   Then pull the active conv's window, `visible=1`, by `seq`.
2. **Read seq, not the clock.** Consecutive seqs across a long wall-clock jump = the frames were **never persisted** → sink/persistence bug. A frame in the store that the user never saw → **replay/ack bug**.
3. **Cross-check foci.log:** `[app] device connected/disconnected`; `[app:<convID>] OnReply … stream_surfaced=true` = delivered; its ABSENCE beside `deferred TurnComplete` = the turn had no live app sink.
4. If both classes are in play, test server self-heal and client over-ack separately.

**"Is the server sending frame type X at all?"** Tally:

```bash
sqlite3 -readonly -safe ~/data/app-frames.db \
  "SELECT json_extract(wire,'\$.t') t, COUNT(*) FROM app_frames \
   WHERE sent_ms>(strftime('%s','now')-7200)*1000 GROUP BY t ORDER BY 2 DESC"
```

Zero rows for a stored type = a definitive server-side break. **Transient types are never stored** (`activity`, `text.delta`…; list in `internal/app/transient.go`): zero rows there proves nothing. `visible=0` = stored, but not user-facing text (`tool.call`, `thinking`, `subagent.*`).

## Gotchas

- **App convIDs are ULIDs** (`01KWN7XZ...`), not the session key's `c<chatID>`: zero rows for `conv_id='c121886…'` does NOT mean "never delivered". Map through `chat_metadata` (`conv_id` row) in state.db, or find the active conv by `max(sent_ms)` and read `preview`.
- **Delivered-but-invisible = the conversation is ARCHIVED.** Frames are stored and sent, but the roster hides the conv. Check: `/usr/bin/sqlite3 -readonly -safe ~/data/state.db "SELECT platform,chat_id,value FROM chat_metadata WHERE agent_id='<ag>' AND key='is_archived'"`.
- Default resolution skips archived chats, and delivery mints a fresh conversation when only archived ones remain (`route.Resolver.CreateDefault`). A default-target send that lands in an archived chat is a regression.
- **A bare `strftime` comparison matches NOTHING, silently.** It returns TEXT, which SQLite orders above every INTEGER, so `sent_ms/1000 > strftime('%s','…')` is always false. Arithmetic forces numeric (as in the tally above). It also reads the string as UTC.
- Prefer `datetime(sent_ms/1000,'unixepoch','localtime') BETWEEN …`. For any zero, run the unfiltered query as a positive control.
- `convBinding.send` (`hub.go`) stores every non-transient frame **unconditionally**, then enqueues it to each attached socket, if any. "In store, not delivered" is a real state.
- `appConn.NewTurnSink` (`conn.go`) captures the session's `convBinding` **once at turn start**. A disconnected phone is fine (the binding outlives its sockets). No binding = a nil sink, and `RunTurn` skips the turn with no error.
- Replay self-heals only if the app's resume `ack` stays below the lost frame. The Android dispatcher must advance `conversations.lastSeq` **after** the content write. Grep `resume: `, `replayTo`, `replay GET` for `ack` and `fromSeq`.
- **Timezones:** CC transcripts stamp UTC (`…Z`), foci.log local time (BST `+01:00`), `sent_ms` epoch ms. A grep window one hour off finds nothing.

## The message was never emitted as text

On Opus 5.5 / Fable 5.1, text written before a tool call can come back as a progress-update THINKING block (documented; ~9% of opus-5-5 thinking responses). Foci renders only text blocks, so it is lost and the agent cannot tell.

- **Fingerprint** in the CC transcript (group lines by `message.id`): `thinking` (empty) + `thinking` (readable, a paraphrase of the lost reply) + `tool_use`, no `text`.
- **Cross-check:** `OnAssistant` shows `text_bytes=0`; `app-frames.db` has no `text.end` for it between the neighbouring seqs (match the exact distinctive string).
- **Rule** (`shared/prompts/backend-claude-code.md`): text the user must read goes in the FINAL message after the last tool call, or via `foci_send_to_chat`.
