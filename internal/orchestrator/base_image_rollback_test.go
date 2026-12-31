package orchestrator

import (
	"late/internal/client"
	"testing"
)

// userImageMessage builds a role:"user" message carrying an inline image part,
// the shape a pasted/attached image takes once the session has resolved it.
func userImageMessage(text string) client.ChatMessage {
	return client.ChatMessage{
		Role: "user",
		Content: client.MessageContent{
			Parts: []client.ContentPart{
				{Type: client.ContentPartText, Text: text},
				{
					Type:     client.ContentPartImageURL,
					ImageURL: &client.ImageURL{URL: "data:image/png;base64,AAAA"},
				},
			},
		},
	}
}

// TestLastMessageCarriesImage pins the guard behind the unsupported-image
// rollback: only a user message on top of history that actually carries an
// image_url part may be popped. A tool-sourced image (late_image_ref) is left
// alone, so the rollback no longer fires for it and the session instead needs
// /rewind or /new.
func TestLastMessageCarriesImage(t *testing.T) {
	tests := []struct {
		name    string
		history []client.ChatMessage
		want    bool
	}{
		{
			// (a) tool-sourced image: nothing can be removed here, so the
			// rollback must not fire.
			name: "tool message with late_image_ref",
			history: []client.ChatMessage{
				{Role: "user", Content: client.TextContent("describe this")},
				{Role: "assistant", Content: client.TextContent("let me look")},
				imageRefMessage("shot.png", "abc123.png", "shot.png"),
			},
			want: false,
		},
		{
			// (a') tool image already in history, but a plain user prompt on
			// top: popping it would delete the prompt and keep the image.
			name: "plain user message above a tool image",
			history: []client.ChatMessage{
				imageRefMessage("shot.png", "abc123.png", "shot.png"),
				{Role: "user", Content: client.TextContent("why did that fail?")},
			},
			want: false,
		},
		{
			// (b) user-sourced image on top: this is the one case to pop.
			name: "user message with image_url",
			history: []client.ChatMessage{
				{Role: "user", Content: client.TextContent("hi")},
				{Role: "assistant", Content: client.TextContent("hello")},
				userImageMessage("what is this?"),
			},
			want: true,
		},
		{
			// (c) plain text user message: no image to remove.
			name: "plain user message",
			history: []client.ChatMessage{
				{Role: "assistant", Content: client.TextContent("hello")},
				{Role: "user", Content: client.TextContent("just text")},
			},
			want: false,
		},
		{
			name: "user message with a non-image part set",
			history: []client.ChatMessage{
				{
					Role: "user",
					Content: client.MessageContent{
						Parts: []client.ContentPart{
							{Type: client.ContentPartImageRef, ImageRef: "abc123.png"},
						},
					},
				},
			},
			want: false,
		},
		{
			name: "assistant message carrying an image_url",
			history: []client.ChatMessage{
				{Role: "assistant", Content: userImageMessage("echo").Content},
			},
			want: false,
		},
		{
			name:    "empty history",
			history: nil,
			want:    false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := lastMessageCarriesImage(tc.history); got != tc.want {
				t.Errorf("lastMessageCarriesImage(%d msgs) = %v, want %v", len(tc.history), got, tc.want)
			}
		})
	}
}

// TestImageUnsupportedError pins the sentinel the unsupported-image rollback
// emits. image_unsupported is only truthful when the offending message is a
// user message that the rollback actually pops; anything else (a tool-sourced
// image, an image already buried under a plain prompt, or a plain prompt with
// no image at all) cannot be fixed by the pop, so the session is left with the
// image still in history and the TUI must be told to suggest /rewind or /new.
func TestImageUnsupportedError(t *testing.T) {
	tests := []struct {
		name    string
		history []client.ChatMessage
		want    string
	}{
		{
			name: "user message ending in an image_url part",
			history: []client.ChatMessage{
				{Role: "user", Content: client.TextContent("hi")},
				{Role: "assistant", Content: client.TextContent("hello")},
				userImageMessage("what is this?"),
			},
			want: "image_unsupported",
		},
		{
			name: "tool message ending in a late_image_ref part",
			history: []client.ChatMessage{
				{Role: "user", Content: client.TextContent("describe this")},
				{Role: "assistant", Content: client.TextContent("let me look")},
				imageRefMessage("shot.png", "abc123.png", "shot.png"),
			},
			want: "image_unsupported_in_history",
		},
		{
			name: "plain user text message",
			history: []client.ChatMessage{
				{Role: "assistant", Content: client.TextContent("hello")},
				{Role: "user", Content: client.TextContent("just text")},
			},
			want: "image_unsupported_in_history",
		},
		{
			name: "plain user message above a tool image",
			history: []client.ChatMessage{
				imageRefMessage("shot.png", "abc123.png", "shot.png"),
				{Role: "user", Content: client.TextContent("why did that fail?")},
			},
			want: "image_unsupported_in_history",
		},
		{
			name:    "empty history",
			history: nil,
			want:    "image_unsupported_in_history",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := imageUnsupportedError(tc.history)
			if err == nil {
				t.Fatalf("imageUnsupportedError(%d msgs) = nil, want error %q", len(tc.history), tc.want)
			}
			if err.Error() != tc.want {
				t.Errorf("imageUnsupportedError(%d msgs) = %q, want %q", len(tc.history), err.Error(), tc.want)
			}
		})
	}
}
