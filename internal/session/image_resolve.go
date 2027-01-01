package session

import (
	"encoding/base64"
	"fmt"
	"net/http"

	"late/internal/client"
	"late/internal/common"
)

// ResolveImageRefs returns a request-ready copy of msgs. It is stage 2 of request
// assembly: after SanitizeForRequest and before the body is marshalled.
//
// A ref carried by a role:"tool" message is hoisted: it is removed from that
// message and replaced by an image_url data part in ONE synthesized
// role:"user" message appended after that turn's tool results, in tool-call
// order. The hoist is what buys the invariant that no tool message ever
// carries an image_url. A ref in a message of any other role is resolved in
// place instead: the message keeps its image parts inline and no user message
// is synthesized for it. Either way, a rewritten message left with text only
// collapses back to a plain string.
//
// The function is pure, total and capability-blind: no vision branch, and no
// error return — an unreadable or missing blob becomes a text placeholder rather
// than a failure. It never mutates or aliases its input: every rewritten message
// gets freshly allocated parts and a fresh *client.ImageURL. (SanitizeForRequest
// shallow-copies and aliases Content.Parts, so writing in place here would
// corrupt the saved history.)
func ResolveImageRefs(msgs []client.ChatMessage, dir string) []client.ChatMessage {
	out := make([]client.ChatMessage, 0, len(msgs))

	// pending holds the caption and image parts queued by the current contiguous
	// run of tool messages. It is flushed as one synthesized user message after
	// the last tool message of the run, never between two tool messages of the
	// same group. It is always a freshly allocated slice: a flushed message keeps
	// its own backing array and pending is reset to nil so the next run allocates
	// a new one.
	var pending []client.ContentPart

	flushPending := func() {
		if len(pending) == 0 {
			return
		}
		out = append(out, client.ChatMessage{
			Role:    "user",
			Content: client.MessageContent{Parts: pending},
		})
		pending = nil
	}

	for _, m := range msgs {
		if !messageHasImageRef(m) {
			// A non-tool message ends an open tool run, so the run's queued parts
			// are flushed before it. A tool message without refs is still part of
			// its group: the pending parts stay queued until the run ends.
			if m.Role != "tool" {
				flushPending()
			}
			// Untouched message: its Parts slice is shared but never written.
			out = append(out, m)
			continue
		}

		if m.Role != "tool" {
			// A non-tool message does not hoist its image parts: they stay in
			// place inside the rebuilt message. Any preceding tool run still
			// ends here, so its pending parts are flushed first.
			flushPending()
		}

		rebuilt := make([]client.ContentPart, 0, len(m.Content.Parts))
		for _, p := range m.Content.Parts {
			if p.Type != client.ContentPartImageRef {
				// Copied by value into the fresh slice; the input is never
				// written and the input slice is never reused.
				rebuilt = append(rebuilt, p)
				continue
			}
			if m.Role == "tool" {
				pending = resolveRefInto(pending, dir, p)
			} else {
				rebuilt = resolveRefInto(rebuilt, dir, p)
			}
		}

		m.Content = contentAfterRefResolution(rebuilt)
		out = append(out, m)
	}
	flushPending()

	return out
}

// mimeForImageName picks the MIME type for an image data URL from the blob name
// ("<sha256>.<ext>"), not from the display caption. The extension is
// authoritative because PutImage derived it from the delivered bytes, so it
// matches the blob's actual content; the bytes are sniffed only when the
// extension is unrecognised (a ".bin" blob).
func mimeForImageName(name string, blob []byte) string {
	if m := common.ImageExtToMime(name); m != "" {
		return m
	}
	return http.DetectContentType(blob)
}

// messageHasImageRef reports whether m carries a late_image_ref part.
func messageHasImageRef(m client.ChatMessage) bool {
	for _, p := range m.Content.Parts {
		if p.Type == client.ContentPartImageRef {
			return true
		}
	}
	return false
}

// resolveRefInto appends what one late_image_ref resolves to: a caption text
// part, then either the image_url data part (a freshly allocated
// *client.ImageURL per part) or, when the blob cannot be read, an "unavailable"
// text placeholder. A ref is never an error, and a dir of "" skips the read so
// every blob is reported missing.
func resolveRefInto(dst []client.ContentPart, dir string, p client.ContentPart) []client.ContentPart {
	// The caption carries the whole label: display name (falling back to the
	// blob name) plus the delivered dimensions when known. A part with neither
	// a name nor a ref (corrupt history) has no label at all, so the bare word
	// stands in rather than leaving the model a dangling "[image: ]".
	label := p.ImageLabel()
	if label == "" {
		label = "image"
	}
	caption := fmt.Sprintf("[image: %s]", label)
	dst = append(dst, client.ContentPart{Type: client.ContentPartText, Text: caption})

	var blob []byte
	loaded := false
	if dir != "" {
		if data, err := GetImage(dir, p.ImageRef); err == nil {
			blob = data
			loaded = true
		}
	}

	if !loaded {
		// The placeholder names the image by its display name only, without
		// dimensions: the blob name is a SHA-256 the model can do nothing with,
		// while the label is what the user knows. Unlike the caption it
		// deliberately does not fall back to the blob name: in a corrupt or
		// hand-edited history the blob name is the only thing that tells two
		// unnamed images apart, while a missing-blob marker has nothing to
		// distinguish. A part with no label degrades to the bare marker.
		placeholder := "[image unavailable]"
		if p.ImageName != "" {
			placeholder = fmt.Sprintf("[image unavailable: %s]", p.ImageName)
		}
		return append(dst, client.ContentPart{Type: client.ContentPartText, Text: placeholder})
	}

	return append(dst, client.ContentPart{
		Type: client.ContentPartImageURL,
		ImageURL: &client.ImageURL{
			URL: "data:" + mimeForImageName(p.ImageRef, blob) + ";base64," + base64.StdEncoding.EncodeToString(blob),
		},
	})
}

// contentAfterRefResolution builds the Content of a rewritten message. A message
// that still carries an image_url part keeps its rebuilt parts; otherwise it
// collapses back to a plain string joined from its text parts. A message left
// with no parts at all collapses to the empty string rather than being dropped,
// so a tool result keeps its tool_call_id answered.
func contentAfterRefResolution(parts []client.ContentPart) client.MessageContent {
	for _, p := range parts {
		// Only an image_url is tested: parts arrives from the caller's rebuilt
		// slice, which never copies a late_image_ref, so a ref cannot reach
		// here.
		if p.Type == client.ContentPartImageURL {
			return client.MessageContent{Parts: parts}
		}
	}
	// Delegated to client.MessageContent.String() so the request-time text of a
	// rewritten message cannot drift from the text of any other message content.
	return client.TextContent(client.MessageContent{Parts: parts}.String())
}
