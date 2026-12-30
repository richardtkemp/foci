<!-- GOLDEN: ships with foci (shared/skills/foci-debugging/). Overwritten on restart — edit in the foci repo, not the deployed ~/shared/skills copy. -->

# App delivery: autonomous runs and subagent output

Two delivery faults that start in background work. Read `app-delivery.md` first for the frame store (`app-frames.db`), its query traps and the general sink-vs-replay test.

## Autonomous ("orphan") CC runs: text lost or sent twice

When background work (a CC Agent-tool subagent, a background Bash) finishes, CC **resumes the session on its own** to process the results. Foci adopts that run as a turn (`OpenAutonomousTurn`); its text goes out through the session-scoped `SessionEvents` and the session router.

- **A quiet foci.log does NOT prove the session idle.** An adopted run logs `turn_lifecycle event=session_state … autonomous_open=true`, but the authoritative artifact is the CC transcript, `~/.claude/projects/-home-foci-<agent>/<uuid>.jsonl` (UTC):

```
jq -rc 'select(.timestamp>="…" and .timestamp<="…")|{ts:.timestamp[11:19],t:.type,
  tool:([.message.content[]?|select(.type=="tool_use")|.name]|join(",")),
  txt:([.message.content[]?|select(.type=="text")|.text]|join(" ")|.[0:60])}' <transcript>
```

- **`in_flight=false` in the `Inject:` log is a half-truth.** It reports only `b.turnActive`. The system-inject gate `tryBeginTurn` also refuses while background work is pending and for a 5s grace after an autonomous run. A reflection that logs `in_flight=false` and keeps retrying is correctly blocked, not the bug.
- **Three "turn active" flags disagree during an autonomous run:** `inb.turnActive` (the inbox worker's own turn), `b.turnActive` (backend: CC is mid-run), `a.inFlight` (agent counter, `markInFlight`). An adopted run sets the last two, not the inbox flag.
- **When you change a steer/in-flight gate, OR in the BACKEND flag** (`DelegatedManager.BackendTurnInFlight`, as `sessionTurnActive` does), NOT the agent counter: the counter leads at primary-written and reopens the header-stripping reorder race (#777).

### Past failure shapes

Both are fixed; the fingerprints still identify a regression.

- **Drop** (#1068): a reflection turn with no sink rebound the shared session delivery to the NopSink, so a concurrent autonomous run's text vanished. Fingerprint: block 1 delivered, blocks 2..N missing, and the drop window = the reflection's wait window.
- **Duplicate** (#1274): a follow-up during an adopted run started a fresh `RunTurn` whose router `Register`/`Clear` clobbered the run's sink, so the rest went through late delivery. Fingerprint: intermediate blocks as `message` frames on distinct disposable `SessionSink`s, plus a final aggregate ≈ the sum of the pieces.

### Locate the loss

- **Prove the drop is after `se.OnText`:** `handlers.go` logs `OnAssistant: text_blocks=N … text_bytes=B` for every assistant message. Match the transcript's text blocks (timestamp, length) 1:1 to these lines. A matched block missing from `app-frames.db` = loss downstream (router/sink dispatch), not the stdout reader.
- **Settle drop-vs-duplicate by instrumenting and reproducing**, not from archived logs: logs from before the instrumentation cannot refute a hypothesis. Put a DEBUG line at the `RunTurn`, `OpenAutonomousTurn` and orchestrator router `Register`/release sites, and deploy.
- **Repro:** spawn a background Agent-tool subagent and fold user messages into the autonomous run. A lone quiet trigger adopts cleanly; the bug needs a follow-up folding into an ACTIVE run.

## Subagent output in the MAIN chat instead of a collapsible chit

A subagent's text (or a SendMessage follow-up prompt) shows as a plain `role="agent"`/`role="user"` bubble. Do NOT chase the server `SessionSubagentDeliverer` fallback first. Find the frame and tally the group:

```
# (a) which frame kind carried the leaked text?
sqlite3 -readonly -safe ~/data/app-frames.db "SELECT seq,datetime(sent_ms/1000,'unixepoch'),visible,
  json_extract(wire,'\$.t'), json_extract(wire,'\$.d.groupKey'), json_extract(wire,'\$.d.runIndex')
  FROM app_frames WHERE wire LIKE '%<distinctive substring>%' ORDER BY sent_ms"
# (b) start/text/end tally per group: a MISSING subagent.start is the smoking gun
sqlite3 -readonly -safe ~/data/app-frames.db "SELECT substr(gk,1,26), SUM(t='subagent.start') starts,
  SUM(t='subagent.text') texts, SUM(t='subagent.end') ends FROM (SELECT json_extract(wire,'\$.d.groupKey') gk,
  json_extract(wire,'\$.t') t FROM app_frames WHERE conv_id='<convID>' AND json_extract(wire,'\$.t') LIKE 'subagent%')
  GROUP BY gk HAVING texts>0 ORDER BY starts"
```

- `t="subagent.text"` with a valid groupKey/runIndex = the server framed it correctly; the leak is client-side.
- `InboundFrameDispatcher.kt` orphans `subagent.text`/`subagent.prompt` when no base chit row (`db.messages().get(subagentId(groupKey))`) exists, i.e. no `subagent.start` arrived. Block size and start/end order are red herrings.
- Run 1's start is hook-driven, and the hook drops ~7% under bursty dispatch (#1423). The server now sends a fallback start on `task_started` (#1425), and the client provisions a chit for an orphan and adopts a late start (#1422/#1424). So a plain bubble today means an old client or a regression.
