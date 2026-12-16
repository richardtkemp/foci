# Live voice calls: the app ⇄ foci wire contract

Live voice calls (#3465 server, #3470 app) let the user talk with an agent in
real time from a chat. A realtime speech-to-speech model (Fish Audio's
Realtime1-Mini) is the agent in the call: it answers simple things itself with
a few quick foci tools, and hands slower work to the chat's normal agent. The
app streams the microphone to foci; foci holds the one realtime connection and
streams the agent's voice back. The realtime service's key never leaves the
server.

This document is the contract between the app and foci. The server half owns
it; change it only together with the app.

## Is the feature there?

`hello.caps.features` contains `"liveCall"` when at least one agent can take a
call (the realtime key is configured). Show the call button only then. Any
agent can take a call; there is no per-agent switch. A chat has at most one
call at a time.

## The call socket

```
GET /app/call?agentId=<agent>&conversationId=<conversation>&rate=<hz>
Authorization: Bearer <device token>
```

A WebSocket, authenticated exactly like `/app/stt/stream` (the device token;
a revoked device is refused).

- `agentId`, `conversationId`: the chat the call belongs to. The transcript
  and every handoff land in that conversation. A conversation the server has
  not seen yet is created, as a first message would.
- `rate`: the microphone's sample rate in Hz, 8000 to 48000. Default 16000
  (the rate the hands-free voice capture already uses).

Refusals come **before** the upgrade, as plain HTTP statuses:

| Status | Meaning |
| - | - |
| 400 | `agentId` or `conversationId` missing, `rate` out of range, or the conversation belongs to another agent |
| 401 | bad or revoked device token |
| 404 | unknown agent, or live calls are not configured for it |
| 409 | a call is already live in this conversation |
| 503 | the call could not be prepared |

### App → foci

| Frame | Meaning |
| - | - |
| binary | Microphone audio: 16-bit little-endian PCM, mono, at `rate`. Send it **continuously** for the whole call, silence included, in chunks of 20 to 100 ms: the realtime model listens all the time to decide when the caller has finished and when they interrupt. Mute = keep sending zeros. Audio sent before `ready` is dropped. |
| `{"type":"hangup"}` | The caller ended the call. Closing the socket does the same. |

### Foci → app

| Frame | Meaning |
| - | - |
| binary | The agent's voice: 16-bit little-endian PCM, mono, at `outputRate` (24000). Play each frame as it arrives through a small jitter buffer (40 to 100 ms). Frames are up to 320 ms long and arrive about 100 ms ahead of their play time. |
| `{"type":"ready","callId":"<id>","inputRate":16000,"outputRate":24000}` | The realtime conversation is up: start streaming the microphone. `callId` names the call in the transcript (below). |
| `{"type":"interrupt"}` | The caller started talking (barge-in). **Drop all buffered and queued agent audio at once.** foci has already dropped what it still had queued, and drops any audio of the interrupted answer that arrives later: the next audio is a new answer. Sent on every start of caller speech, whether the agent was talking or not. |
| `{"type":"state","state":"listening"}` / `"speaking"` | The agent is listening (idle, or the caller is talking) or speaking. |
| `{"type":"handoffs","pending":N}` | N tasks the voice agent handed to the chat's agent are still running (0 = none): drive the "agent working" indicator from it. |
| `{"type":"caption","role":"user"\|"assistant","text":"..."}` | One finished utterance, as it is written into the chat. Optional live caption; the durable transcript is the chat itself. |
| `{"type":"error","message":"..."}` | Something failed; a `closed` follows. |
| `{"type":"closed","reason":"..."}` | foci ended the call; the socket closes next. With reason `agent`, play out the agent audio already received (its goodbye) before stopping playback. |

`closed` reasons:

| Reason | Meaning |
| - | - |
| `hangup` | The app sent `hangup` or its socket closed. |
| `agent` | The voice agent hung up after the caller had finished. foci sends `closed` only once its goodbye has been sent in full; the app plays it out. |
| `silence` | No caller speech for `[voice_call] silence_timeout` (default 5 minutes). |
| `provider` | The realtime service could not start the conversation or ended it. |
| `shutdown` | foci is stopping. |

## The transcript, in the chat

Each finished utterance is written into the conversation, on the main
`/app/ws` socket, as an ordinary durable `message` frame (`fap.ServerMessage`)
with one extra field:

```json
{"t":"message","d":{"conversationId":"...","messageId":"...","role":"user","text":"what's on my calendar","callId":"<the ready message's callId>"}}
```

- `role` is `"user"` for the caller's words and `"agent"` for the voice
  agent's, as for every message of the chat. (The call socket's `caption`
  uses `"assistant"`.)
- `callId` marks the frame as a line of a call transcript, so the app can show
  the lines of one call together (a call header, a different bubble style).
  An app that predates the field shows plain messages.
- Lines are written in speaking order. The caller's words are a transcription
  that can trail the agent's answer by a moment; foci holds the agent's line
  until the caller's line before it has been written.
- The frames are stored and replayed verbatim like any others (`callId`
  included), so every device of the user shows the transcript, during and
  after the call.

## Tool calls, in the chat

Each tool the voice agent calls (a lookup, a shell check, a handoff, the
hang-up) is shown in the chat as any turn's tool calls are: `tool.call`
frames, a start and its completion, only when the chat's `show_tool_calls`
is `preview` or `full` (read when the call starts).

## Handoffs and results after hang-up

A task the voice agent hands off runs as an ordinary agent turn **in the same
chat** (normal streaming frames, normal notification), queued behind the
chat's other turns. Its reply is shown in the chat and also goes back into the
call, where the voice agent speaks the gist when it is ready. A reply that
arrives after the call has ended is simply that turn's message in the chat,
with its normal notification. When a call ends, foci also gives the chat's
agent the part of the call no handoff carried, so a typed follow-up in the
chat has the context; that turn normally answers nothing.

## What the app must do

- Echo cancellation: the agent must not hear itself on a phone speaker. Use
  the platform's acoustic echo cancellation for capture during a call.
- Stop playback promptly on `interrupt`.
- Voice mode: while a call is live in a chat, foci sends no voice-mode clips
  in that chat (a handoff's reply would otherwise play over the call).
- Treat the call like a phone call for audio focus, Bluetooth routing and
  screen-off behaviour.
