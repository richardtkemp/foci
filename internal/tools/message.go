package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"foci/internal/convo"
	"foci/internal/mermaid"
	"foci/internal/platform"
	"foci/internal/session"
	"foci/internal/tempdir"
	"foci/internal/voice"
)

// NewSendToChatTool builds send_to_chat. With a mermaid renderer, a mermaid
// source file (.mmd/.mermaid) sent as a document is followed by a rendered PNG
// of it (#2195); a nil renderer sends the source alone. opts set the file
// scope (#3076): the file must lie in the agent's allowed areas and pass the
// blocklist, since the gateway reads it and uploads it to a chat platform.
func NewSendToChatTool(getSender func(sessionKey string) platform.Sender, tts func() voice.TTS, sessionTypeFn func(sessionKey string) session.SessionType, mermaidR *mermaid.Renderer, opts ...FileOpt) *Tool {
	scope := newFileScope(fileScope{}, opts)
	return &Tool{
		Name:       "send_to_chat",
		ExecExport: true,
		Positional: []string{"text"},
		StdinParam: "text",
		// description/caption are more natural flags when paired with a
		// file — "this file with this caption". Both map to the canonical
		// text field so `--description X --file Y`, `--caption X --file Y`,
		// and `--text X --file Y` are all equivalent.
		Aliases:     map[string][]string{"text": {"description", "caption"}},
		Description: "Send a rich message to the user. Can send text, files, or TTS.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"text": {
					"type": "string",
					"description": "Text message to send. Supports Markdown formatting. When piped on stdin and --text/--description/--caption is omitted, stdin populates this field, unless --file is given: then stdin is not read (the caption is optional) and piped content is ignored with a warning."
				},
				"file": {
					"type": "string",
					"format": "filepath",
					"description": "Path to a file to send as a document attachment. A mermaid diagram (.mmd/.mermaid, by display name) sent as a document is followed by a rendered PNG of it when the server can render. Relative paths are resolved against the caller's working directory; absolute paths are passed through unchanged. Pass '-' to read the attachment body from stdin (e.g. pipe a file in: cat plan.md | foci_send_to_chat 'caption' --file - ); pair with --filename to set the display name."
				},
				"filename": {
					"type": "string",
					"description": "Optional display name for the attachment (overrides the file's basename). Useful when the source path has a temp/internal name. Path components are stripped — basename only."
				},
				"send_as": {
					"type": "string",
					"description": "How to send the file: 'document' (default), 'voice', 'video', 'photo', 'audio', or 'animation' (GIF). This is Telegram/Discord DELIVERY semantics only — it picks the native attachment type. The foci app ignores it: the app renders inline images and the media gallery purely by the file's MIME type, so a PNG sent as 'document' and one sent as 'photo' render identically there. TTS mode (no file): 'voice' with 'text' and no 'file' synthesizes the text to speech and sends it as a voice note.",
					"enum": ["document", "voice", "video", "photo", "audio", "animation"]
				}
			}
		}`),
		Execute: func(ctx context.Context, params json.RawMessage) (ToolResult, error) {
			return sendToChatExecute(ctx, params, getSender, tts, sessionTypeFn, mermaidR, scope)
		},
	}
}

// messageTarget binds a Sender to a resolved chat so send sites don't each
// repeat the "if chatID != 0 { …ToChat(chatID, …) } else { …(…) }" branch.
// A zero chatID means "use the sender's default chat".
type messageTarget struct {
	bot    platform.Sender
	chatID int64
}

func (m messageTarget) text(text string) error {
	if m.chatID != 0 {
		return m.bot.SendTextToChat(m.chatID, text)
	}
	return m.bot.SendText(text)
}

// voiceData sends synthesized audio as a voice note. rate is the speech rate
// the voice applied (#3366), for a connection that can use it.
func (m messageTarget) voiceData(audioData []byte, rate float64) error {
	if rs, ok := m.bot.(platform.RatedVoiceSender); ok {
		return rs.SendVoiceDataRated(m.chatID, audioData, rate)
	}
	if m.chatID != 0 {
		return m.bot.SendVoiceDataToChat(m.chatID, audioData)
	}
	return m.bot.SendVoiceData(audioData)
}

// file sends filePath according to sendAs and returns the human label used for
// logging and the result message. Unknown kinds fall back to "document".
func (m messageTarget) file(sendAs, filePath, caption string) (string, error) {
	fs, ok := fileSenders[sendAs]
	if !ok {
		fs = fileSenders["document"]
	}
	if m.chatID != 0 {
		return fs.label, fs.chat(m.bot, m.chatID, filePath, caption)
	}
	return fs.label, fs.def(m.bot, filePath, caption)
}

// fileSenders maps a send_as kind to its label and the two Sender methods
// (default chat vs targeted chat). This is data, not control flow — it replaces
// the former six-case switch that duplicated the chatID branch in every arm.
// voice carries no caption, so its closures ignore the caption argument.
var fileSenders = map[string]struct {
	label string
	def   func(b platform.Sender, filePath, caption string) error
	chat  func(b platform.Sender, chatID int64, filePath, caption string) error
}{
	"voice": {"voice note",
		func(b platform.Sender, p, _ string) error { return b.SendVoice(p) },
		func(b platform.Sender, id int64, p, _ string) error { return b.SendVoiceToChat(id, p) }},
	"video": {"video",
		func(b platform.Sender, p, c string) error { return b.SendVideo(p, c) },
		func(b platform.Sender, id int64, p, c string) error { return b.SendVideoToChat(id, p, c) }},
	"photo": {"photo",
		func(b platform.Sender, p, c string) error { return b.SendPhoto(p, c) },
		func(b platform.Sender, id int64, p, c string) error { return b.SendPhotoToChat(id, p, c) }},
	"audio": {"audio",
		func(b platform.Sender, p, c string) error { return b.SendAudio(p, c) },
		func(b platform.Sender, id int64, p, c string) error { return b.SendAudioToChat(id, p, c) }},
	"animation": {"animation",
		func(b platform.Sender, p, c string) error { return b.SendAnimation(p, c) },
		func(b platform.Sender, id int64, p, c string) error { return b.SendAnimationToChat(id, p, c) }},
	"document": {"document",
		func(b platform.Sender, p, c string) error { return b.SendDocument(p, c) },
		func(b platform.Sender, id int64, p, c string) error { return b.SendDocumentToChat(id, p, c) }},
}

// prepareNamedFile gives filePath a custom display basename by symlinking it
// into a per-call temp dir under name, then returning the symlink path plus a
// cleanup func to remove the temp dir. Platform send methods label attachments
// via filepath.Base, so the symlink name becomes the displayed filename; the
// symlink is followed by os.Open, so size/mime detection still sees the real
// file. When name is empty this is a no-op (returns filePath and a no-op
// cleanup). The caller must defer the returned cleanup.
func prepareNamedFile(filePath, name string) (string, func(), error) {
	noop := func() {}
	if name == "" {
		return filePath, noop, nil
	}
	cleanName := filepath.Base(name) // strip any path components defensively
	if cleanName == "." || cleanName == "/" || cleanName == "" {
		return "", noop, fmt.Errorf("invalid filename %q", name)
	}
	absSrc, err := filepath.Abs(filePath)
	if err != nil {
		return "", noop, fmt.Errorf("resolve source path: %w", err)
	}
	tmpDir, err := tempdir.Mkdir("foci-send-")
	if err != nil {
		return "", noop, fmt.Errorf("create temp dir: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(tmpDir) }
	linkPath := filepath.Join(tmpDir, cleanName)
	if err := os.Symlink(absSrc, linkPath); err != nil {
		cleanup()
		return "", noop, fmt.Errorf("create filename symlink: %w", err)
	}
	return linkPath, cleanup, nil
}

func sendToChatExecute(ctx context.Context, params json.RawMessage, getSender func(sessionKey string) platform.Sender, ttsFn func() voice.TTS, sessionTypeFn func(sessionKey string) session.SessionType, mermaidR *mermaid.Renderer, fs fileScope) (ToolResult, error) {
	p, err := UnmarshalParams[struct {
		Text     string `json:"text"`
		FilePath string `json:"file"`
		Filename string `json:"filename"`
		SendAs   string `json:"send_as"`
	}](params)
	if err != nil {
		return ToolResult{}, err
	}
	if p.Text == "" && p.FilePath == "" {
		return ToolResult{}, fmt.Errorf("at least one of text or file is required")
	}
	if p.Filename != "" && p.FilePath == "" {
		return ToolResult{}, fmt.Errorf("filename requires file")
	}
	if p.SendAs == "" {
		p.SendAs = "document"
	}

	// The name the user sees; decides whether the file is a mermaid diagram.
	displayName := p.Filename
	if displayName == "" {
		displayName = p.FilePath
	}

	// Confine the file before anything reads it (#3076). The canonical path
	// is what gets opened; when it is a symlink's target with another
	// basename, the name the agent gave stays the displayed one.
	sendName := p.Filename
	if p.FilePath != "" {
		resolved, err := fs.resolveFileArg(p.FilePath)
		if err != nil {
			return ToolResult{}, err
		}
		if sendName == "" && filepath.Base(resolved) != filepath.Base(p.FilePath) {
			sendName = filepath.Base(p.FilePath)
		}
		p.FilePath = resolved
	}

	// Custom display filename via a per-call symlink (no-op when unset).
	sendPath, cleanup, err := prepareNamedFile(p.FilePath, sendName)
	if err != nil {
		return ToolResult{}, err
	}
	defer cleanup()
	p.FilePath = sendPath

	sessionKey := SessionKeyFromContext(ctx)
	// A spawn run as this agent for another one (#2662) belongs to no chat of
	// this agent's: its send_to_chat goes to the caller's chat (Dick
	// 2026-10-30), headed with who sent it.
	crossHeader := ""
	if session.IsCrossAgentSpawnKey(sessionKey) {
		caller, ok := crossAgentChatSession(ctx, sessionKey)
		if !ok {
			return ToolResult{}, fmt.Errorf("send_to_chat: this spawn's caller is gone; put what you have to say in your final answer")
		}
		crossHeader = "[[ message from " + session.AgentIDFromKey(sessionKey) + "'s spawn ]]\n"
		sessionKey = caller
	}
	bot := getSender(sessionKey)
	if bot == nil {
		return ToolResult{}, fmt.Errorf("messaging not configured")
	}
	chatID := ChatIDFromSessionKey(sessionKey)

	// A session with a conversation of its own (a facet, an open depth leaf)
	// sends there: chatID 0 = the sender's own session. Other branches (spawn,
	// cron, etc.) carry the root's chat id in their key and send to the root.
	if sessionTypeFn != nil && ownsConversation(sessionKey, sessionTypeFn(sessionKey)) {
		chatID = 0
	}

	target := messageTarget{bot: bot, chatID: chatID}

	// TTS synthesis: send_as="voice" + text + no file.
	if p.SendAs == "voice" && p.Text != "" && p.FilePath == "" {
		var tts voice.TTS
		if ttsFn != nil {
			tts = ttsFn()
		}
		if tts == nil {
			return ToolResult{}, fmt.Errorf("tts not configured")
		}
		audioData, rate, err := voice.SynthesizeRated(ctx, tts, p.Text)
		if err != nil {
			return ToolResult{}, fmt.Errorf("tts: %w", err)
		}
		if err := target.voiceData(audioData, rate); err != nil {
			return ToolResult{}, fmt.Errorf("send voice note: %w", err)
		}
		logToolSend(sessionKey, target.chatID, "[voice note]")
		return TextResult("Sent: voice note"), nil
	}

	// If the message originates from a different session than the bot's own
	// session, prepend a header so the user knows which session sent it.
	// Placed after the TTS early-return so the header isn't spoken.
	if p.Text != "" && crossHeader != "" {
		p.Text = crossHeader + p.Text
	} else if p.Text != "" && sessionKey != "" {
		botSession := bot.SessionKey()
		if botSession != "" && sessionKey != botSession {
			p.Text = "[[ message from " + sessionKey + " ]]\n" + p.Text
		}
	}

	// Decide whether text rides along as a caption on the file or goes as a
	// separate text message. send_as=voice doesn't caption (foci's voice path
	// is for raw voice notes, no caption param plumbed); long text falls back
	// to a separate message because Telegram caps captions at 1024 chars and
	// Discord at 2000.
	canCaption := p.FilePath != "" &&
		p.SendAs != "voice" &&
		p.Text != "" &&
		len(p.Text) <= platform.MaxCaptionLen
	caption := ""
	if canCaption {
		caption = p.Text
	}

	var sent []string

	// Standalone text — only when not riding as caption.
	if p.Text != "" && !canCaption {
		if err := target.text(p.Text); err != nil {
			return ToolResult{}, fmt.Errorf("send text: %w", err)
		}
		logToolSend(sessionKey, target.chatID, p.Text)
		sent = append(sent, "text")
	}

	if p.FilePath != "" {
		label, err := target.file(p.SendAs, p.FilePath, caption)
		if err != nil {
			return ToolResult{}, fmt.Errorf("send %s: %w", label, err)
		}
		summary := filepath.Base(p.FilePath)
		if caption != "" {
			logToolSend(sessionKey, target.chatID, fmt.Sprintf("[%s %s + caption: %s]", label, p.FilePath, caption))
			sent = append(sent, summary+"+caption")
		} else {
			logToolSend(sessionKey, target.chatID, fmt.Sprintf("[%s %s]", label, p.FilePath))
			sent = append(sent, summary)
		}

		// A mermaid diagram is unreadable as source in a chat: follow it with
		// a picture. The source has already gone, so a failed render does not
		// fail the call; the note tells the agent why no picture followed.
		if mermaidR != nil && p.SendAs == "document" && mermaid.IsSourceFile(displayName) {
			png, err := sendMermaidRender(ctx, target, mermaidR, p.FilePath, displayName)
			if err != nil {
				return TextResult(fmt.Sprintf("Sent: %s (image not sent: %v)", joinWords(sent), err)), nil
			}
			logToolSend(sessionKey, target.chatID, fmt.Sprintf("[photo %s, rendered from %s]", png, filepath.Base(displayName)))
			sent = append(sent, png)
		}
	}

	return TextResult(fmt.Sprintf("Sent: %s", joinWords(sent))), nil
}

// ownsConversation reports whether send_to_chat from sessionKey goes to the
// session's own conversation rather than the root chat its key names. A facet
// does. So does a depth leaf until it is done (#3087, Dick 2026-11-13: "An
// image sent by a depth leaf arrives in the parent rather than the leaf. It
// should go to the leaf!"). A reported leaf (DepthManager.SessionLive false)
// keeps sending to the root, as before (#3087's ruling).
func ownsConversation(sessionKey string, typ session.SessionType) bool {
	switch typ {
	case session.SessionTypeFacet:
		return true
	case session.SessionTypeDepth:
		m := DepthManagerFor(sessionKey)
		return m == nil || m.SessionLive(sessionKey)
	default:
		return false
	}
}

// sendMermaidRender renders the mermaid source at srcPath and sends the PNG as
// a photo named after displayName (flow.mmd → flow.png). Light theme on opaque
// white: the image may land in a dark-mode Telegram or Discord, where the
// app's transparent render would lose its lines. Returns the photo's name, or
// an error worded for the agent.
func sendMermaidRender(ctx context.Context, target messageTarget, r *mermaid.Renderer, srcPath, displayName string) (string, error) {
	f, err := os.Open(srcPath)
	if err != nil {
		return "", fmt.Errorf("read diagram: %w", err)
	}
	b, err := io.ReadAll(io.LimitReader(f, mermaid.MaxSource+1))
	_ = f.Close()
	if err != nil {
		return "", fmt.Errorf("read diagram: %w", err)
	}
	if len(b) > mermaid.MaxSource {
		return "", fmt.Errorf("diagram too large to render (over %d KB)", mermaid.MaxSource>>10)
	}
	src := strings.TrimSpace(string(b))
	if src == "" {
		return "", fmt.Errorf("diagram is empty")
	}
	png, err := r.Render(ctx, src, "default", mermaid.White)
	var syn *mermaid.SyntaxError
	switch {
	case err == nil:
	case errors.Is(err, mermaid.ErrUnavailable):
		return "", fmt.Errorf("mermaid rendering is not available on this server (install mmdc: see docs/INSTALL.md)")
	case errors.As(err, &syn):
		return "", fmt.Errorf("the diagram did not render: %s", syn.Msg)
	default:
		return "", err
	}
	name := strings.TrimSuffix(filepath.Base(displayName), filepath.Ext(displayName)) + ".png"
	// The cache file is named by hash; the symlink gives it a readable name.
	named, cleanup, err := prepareNamedFile(png, name)
	if err != nil {
		return "", err
	}
	defer cleanup()
	// A connection that announces files (app voice mode) gets the render as part
	// of the diagram's send, so the diagram is announced once (#3048).
	if rp, ok := target.bot.(platform.RenderedPhotoSender); ok {
		err = rp.SendRenderedPhoto(target.chatID, named)
	} else {
		_, err = target.file("photo", named, "")
	}
	if err != nil {
		return "", fmt.Errorf("send rendered image: %w", err)
	}
	return name, nil
}

// logToolSend logs a conversation entry for a tool-initiated send.
func logToolSend(sessionKey string, chatID int64, text string) {
	convo.Record(convo.Entry{
		Direction: "sent",
		ChatID:    chatID,
		Text:      text,
		Session:   sessionKey,
	})
}

// ChatIDFromSessionKey extracts the chat ID from a session key.
// Delegates to session.ChatIDFromKey for the actual parsing.
func ChatIDFromSessionKey(key string) int64 {
	return session.ChatIDFromKey(key)
}

func joinWords(words []string) string {
	switch len(words) {
	case 0:
		return "nothing"
	case 1:
		return words[0]
	default:
		return strings.Join(words, " + ")
	}
}
