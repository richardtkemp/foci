package agent

import (
	"context"
	"encoding/base64"
	"fmt"
	"unicode/utf8"

	"foci/internal/platform"
	"foci/internal/provider"
)

// consumeFirstRunMessage atomically returns and clears the first-run onboarding
// message, firing OnFirstRunConsumed exactly once when a non-empty message is
// actually consumed. Returns "" if there is no pending onboarding.
//
// Both turn paths call this: the API path (prepareUserMessage) and the
// delegated/claude-code path (ComposePrompt). Previously only the API path
// consumed it, so onboarding was silently dropped on every claude-code agent —
// and first_run_completed was marked anyway by a generic OnActivity callback,
// losing the onboarding for good. Tying the completion marker to the actual
// consumption (this method) keeps the two in lockstep regardless of backend.
//
// The CompareAndSwap makes consumption exactly-once under concurrent turns.
func (a *Agent) consumeFirstRunMessage() string {
	frm, ok := a.FirstRunMessage.Load().(string)
	if !ok || frm == "" {
		return ""
	}
	if !a.FirstRunMessage.CompareAndSwap(frm, "") {
		return "" // another turn consumed it first
	}
	// The addendum is decided at delivery, not at arming: the gateway's hook
	// claims the install-level import marker, so of several fresh agents only
	// the first one actually delivered gets the import (#3049).
	if a.FirstRunAddendum != nil {
		if add := a.FirstRunAddendum(); add != "" {
			frm += "\n\n" + add
		}
	}
	if a.OnFirstRunConsumed != nil {
		a.OnFirstRunConsumed()
	}
	return frm
}

// prepareUserMessage builds the user message with separate content blocks for
// metadata, reminders, state dashboard, attachments, orientation, and user text.
// Multiple texts produce separate content blocks: texts[0] gets the full
// annotation treatment; texts[1:] each become a "[follow-up]" block.
// If orientation is non-empty, it is included as a content block before the
// user text — this is how branch orientation is delivered on the first turn
// instead of being a separate user message (which would cause consecutive users).
func (a *Agent) prepareUserMessage(ctx context.Context, sessionKey string, texts []string, turnModel string, attachments []platform.Attachment, duplicateMessages bool, orientation string) provider.Message {
	trigger := TriggerFromContext(ctx)

	// Shared prompt composition (metadata, reminders, state, attachment paths).
	// Nudges are NOT included — handled separately by InjectNudges / lines 484-501.
	tp := a.composeTurnText(ctx, sessionKey, turnModel, texts, attachments)

	// Build content blocks: attachments first
	var contentBlocks []provider.ContentBlock
	for _, pa := range a.prepareAttachments(sessionKey, attachments) {
		switch {
		case pa.Text != "":
			contentBlocks = append(contentBlocks, provider.ContentBlock{Type: "text", Text: pa.Text})
		case pa.MimeType == "application/pdf":
			contentBlocks = append(contentBlocks, provider.DocumentBlock(pa.MimeType, base64.StdEncoding.EncodeToString(pa.Data)))
		default:
			contentBlocks = append(contentBlocks, provider.ImageBlock(pa.MimeType, base64.StdEncoding.EncodeToString(pa.Data)))
		}
	}

	// First-run onboarding: prepend as a separate content block, then clear.
	if frm := a.consumeFirstRunMessage(); frm != "" {
		contentBlocks = append(contentBlocks, provider.ContentBlock{Type: "text", Text: frm})
	}

	// Common text parts as separate content blocks.
	contentBlocks = append(contentBlocks, provider.ContentBlock{Type: "text", Text: tp.MetaPrefix})
	if tp.LateNote != "" {
		contentBlocks = append(contentBlocks, provider.ContentBlock{Type: "text", Text: tp.LateNote})
	}
	if tp.Reminders != "" {
		contentBlocks = append(contentBlocks, provider.ContentBlock{Type: "text", Text: tp.Reminders})
	}
	if tp.StateDashboard != "" {
		contentBlocks = append(contentBlocks, provider.ContentBlock{Type: "text", Text: tp.StateDashboard})
	}
	if tp.AttachmentPaths != "" {
		contentBlocks = append(contentBlocks, provider.ContentBlock{Type: "text", Text: tp.AttachmentPaths})
	}

	// Branch orientation (first turn only).
	if orientation != "" {
		contentBlocks = append(contentBlocks, provider.ContentBlock{Type: "text", Text: orientation})
	}

	// Primary user text
	userText := texts[0]
	if duplicateMessages && isUserTrigger(trigger) {
		userText = texts[0] + "\n\n" + texts[0]
	}
	contentBlocks = append(contentBlocks, provider.ContentBlock{Type: "text", Text: userText})

	// Follow-up texts from batched messages
	for _, t := range texts[1:] {
		contentBlocks = append(contentBlocks, provider.ContentBlock{Type: "text", Text: "[follow-up] " + t})
	}

	return provider.Message{
		Role:    "user",
		Content: contentBlocks,
	}
}

// preparedAttachment is one attachment normalised for the model. Exactly one
// of Text (a convertible document, already converted) or Data (a binary image
// or PDF, sent as a base64 block of MimeType) is set.
type preparedAttachment struct {
	Text     string
	MimeType string
	Data     []byte
}

// maxPDFSize is the Anthropic API limit for a document block.
const maxPDFSize = 32 * 1024 * 1024

// prepareAttachments normalises a turn's attachments for the model, in order.
// Both turn paths use it — the API path (prepareUserMessage) and the delegated
// path (DelegatedTransport.ComposePrompt) — so a document reaches the model
// the same way whichever backend runs the agent. Before it was shared, the
// delegated path passed every attachment through raw, and ccstream sent a
// .csv/.docx/.txt as a base64 document block the API rejects (#2095).
//
//   - convertible documents (docx/xlsx/pptx/html/csv/txt) become text; a
//     conversion that yields no text is dropped
//   - a PDF over maxPDFSize is dropped: composeTurnText's saved-to-disk
//     annotation already points the model at the file
//   - a supported image (isImageBlockMIME) is downscaled to maxImagePixels
//   - anything else is logged and dropped: the API rejects an image block of
//     any other type (#2099), and the saved-to-disk annotation still points
//     the model at the file
func (a *Agent) prepareAttachments(sessionKey string, attachments []platform.Attachment) []preparedAttachment {
	var out []preparedAttachment
	for _, att := range attachments {
		data, mediaType := att.Data, att.MimeType
		switch {
		case platform.IsConvertibleDocMIME(mediaType):
			if text := a.convertAttachmentToText(sessionKey, att); text != "" {
				out = append(out, preparedAttachment{Text: text})
			}
		case mediaType == "application/pdf":
			if len(data) <= maxPDFSize {
				out = append(out, preparedAttachment{MimeType: mediaType, Data: data})
			}
		case !isImageBlockMIME(mediaType):
			a.logger().Infof("session=%s not inlining %s attachment (%d bytes): no API block type for it; the saved-file note still points the model at it", sessionKey, mediaType, len(data))
		default:
			data, mediaType = maybeDownscaleImage(a.taggedLog("image"), sessionKey, data, mediaType, a.maxImagePixels())
			out = append(out, preparedAttachment{MimeType: mediaType, Data: data})
		}
	}
	return out
}

// convertAttachmentToText converts a document attachment to text for the LLM.
// Applies the tool result size guard if the converted text is too large.
func (a *Agent) convertAttachmentToText(sessionKey string, att platform.Attachment) string {
	label := labelForMIME(att.MimeType)
	result := convertDocument(att.Data, att.MimeType, att.SavedPath)

	if result.Err != "" {
		a.logger().Warnf("session=%s document conversion failed for %s: %s", sessionKey, label, result.Err)
		msg := fmt.Sprintf("[%s document", label)
		if att.SavedPath != "" {
			msg += " saved to: " + att.SavedPath
		}
		msg += "]\n" + result.Err
		return msg
	}

	text := result.Text
	if text == "" {
		return ""
	}

	// Apply size guard: if converted text exceeds MaxResultChars, truncate with hint
	if maxResultChars := a.maxResultChars(); maxResultChars > 0 && utf8.RuneCountInString(text) > maxResultChars {
		a.logger().Infof("session=%s converted %s text too large (%d chars, limit %d), truncating", sessionKey, label, utf8.RuneCountInString(text), maxResultChars)
		text = text[:maxResultChars]
		truncNote := fmt.Sprintf("\n[... truncated — full document is on disk")
		if att.SavedPath != "" {
			truncNote += " at " + att.SavedPath
		}
		truncNote += "]"
		text += truncNote
	}

	header := fmt.Sprintf("[%s document", label)
	if att.SavedPath != "" {
		header += " from: " + att.SavedPath
	}
	header += "]\n"
	return header + text
}
