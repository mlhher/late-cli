package common

import (
	"late/internal/client"
	"testing"

	"github.com/pkoukk/tiktoken-go"
)

// canonicalTokens returns the true cl100k_base token count for text, used as
// the ground truth the package's EstimateTokenCount must match.
func canonicalTokens(t *testing.T, text string) int {
	t.Helper()
	if text == "" {
		return 0
	}
	enc, err := tiktoken.GetEncoding("cl100k_base")
	if err != nil {
		t.Fatalf("failed to load canonical encoder: %v", err)
	}
	return len(enc.Encode(text, nil, nil))
}

func TestReplacePlaceholders(t *testing.T) {
	tests := []struct {
		text         string
		placeholders map[string]string
		expected     string
	}{
		{
			text:         "Hello ${{CWD}}",
			placeholders: map[string]string{"${{CWD}}": "/tmp"},
			expected:     "Hello /tmp",
		},
		{
			text:         "No placeholder here",
			placeholders: map[string]string{"${{CWD}}": "/tmp"},
			expected:     "No placeholder here",
		},
		{
			text:         "Multiple ${{CWD}} in ${{CWD}}",
			placeholders: map[string]string{"${{CWD}}": "/home"},
			expected:     "Multiple /home in /home",
		},
	}

	for _, tt := range tests {
		result := ReplacePlaceholders(tt.text, tt.placeholders)
		if result != tt.expected {
			t.Errorf("ReplacePlaceholders(%q, %v) = %q; want %q", tt.text, tt.placeholders, result, tt.expected)
		}
	}
}

func TestEstimateTokenCount(t *testing.T) {
	tests := []string{
		"",
		"a",
		"abcd",
		"12345678",
		"this is a test",
		"Hello, world!",
		"def main():\n    return 42",
		"The quick brown fox jumps over the lazy dog.",
	}

	for _, tt := range tests {
		got := EstimateTokenCount(tt)
		want := canonicalTokens(t, tt)
		if got != want {
			t.Errorf("EstimateTokenCount(%q) = %d; want %d", tt, got, want)
		}
	}
}

func TestEstimateMessageTokens(t *testing.T) {
	msg := client.ChatMessage{
		Role:             "assistant",
		Content:          client.TextContent("Hello"),
		ReasoningContent: "Thinking...",
		ToolCalls: []client.ToolCall{
			{
				Function: client.FunctionCall{
					Name:      "test_tool",
					Arguments: `{"arg1": "val1"}`,
				},
			},
		},
	}

	// Expected = sum of real BPE counts for each text field + 4 msg overhead.
	want := EstimateTokenCount("Hello") +
		EstimateTokenCount("Thinking...") +
		EstimateTokenCount("test_tool") +
		EstimateTokenCount(`{"arg1": "val1"}`) + 4

	if got := EstimateMessageTokens(msg); got != want {
		t.Errorf("EstimateMessageTokens() = %d; want %d", got, want)
	}
}

func TestEstimateEventTokens(t *testing.T) {
	event := ContentEvent{
		Content:          "Part1",
		ReasoningContent: "Reason",
	}

	want := EstimateTokenCount("Part1") + EstimateTokenCount("Reason")
	if got := EstimateEventTokens(event); got != want {
		t.Errorf("EstimateEventTokens() = %d; want %d", got, want)
	}
}

func TestCalculateHistoryTokens(t *testing.T) {
	tests := []struct {
		name         string
		history      []client.ChatMessage
		systemPrompt string
		tools        []client.ToolDefinition
		want         int
	}{
		{
			name:         "empty history with system prompt",
			history:      []client.ChatMessage{},
			systemPrompt: "You are an assistant",
			tools:        nil,
			want:         EstimateTokenCount("You are an assistant") + 10,
		},
		{
			name: "single user message",
			history: []client.ChatMessage{
				{
					Role:    "user",
					Content: client.TextContent("Hello"),
				},
			},
			systemPrompt: "",
			tools:        nil,
			want:         10 + EstimateMessageTokens(client.ChatMessage{Role: "user", Content: client.TextContent("Hello")}),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := CalculateHistoryTokens(tt.history, tt.systemPrompt, tt.tools)
			if got != tt.want {
				t.Errorf("CalculateHistoryTokens() = %d; want %d", got, tt.want)
			}
		})
	}
}

func TestEstimateImageTokens(t *testing.T) {
	const (
		// fallback cost when the image dimensions are unknown
		unknownDimsTokens = 1000
		// per-image clamp bounds: Anthropic-style min/max of roughly w*h/750
		minImageTokens = 85
		maxImageTokens = 1600
	)
	// Guard the table's coverage: the small/large cases must actually hit the
	// clamps and the mid case must land strictly inside the clamp range, so a
	// change to the formula cannot silently make a row vacuous.
	small, mid, large := (100*100)/750, (1200*900)/750, (4000*4000)/750
	if small >= minImageTokens {
		t.Fatalf("small case raw=%d should be below the %d clamp", small, minImageTokens)
	}
	if large <= maxImageTokens {
		t.Fatalf("huge case raw=%d should exceed the %d clamp", large, maxImageTokens)
	}
	if mid <= minImageTokens || mid >= maxImageTokens {
		t.Fatalf("mid case raw=%d should be strictly inside [%d, %d]", mid, minImageTokens, maxImageTokens)
	}

	tests := []struct {
		name string
		w, h int
		want int
	}{
		{name: "unknown dims both zero", w: 0, h: 0, want: unknownDimsTokens},
		{name: "unknown width zero", w: 10, h: 0, want: unknownDimsTokens},
		{name: "unknown height zero", w: 0, h: 10, want: unknownDimsTokens},
		{name: "small image clamps up to minimum", w: 100, h: 100, want: 85},
		{name: "huge image clamps down to maximum", w: 4000, h: 4000, want: 1600},
		{name: "mid image is not clamped", w: 1200, h: 900, want: 1440},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := EstimateImageTokens(tt.w, tt.h); got != tt.want {
				t.Errorf("EstimateImageTokens(%d, %d) = %d; want %d", tt.w, tt.h, got, tt.want)
			}
		})
	}
}

const (
	// Dimensions of the image_ref fixture: inside the clamp range, so the image
	// cost is w*h/750 rather than a clamp bound.
	fixtureImageW = 1200
	fixtureImageH = 900
	// Inline attachment fixture: an image_url part whose dimensions are never
	// persisted by design.
	fixtureDataURL = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUg=="
)

// userMsgWithPart returns the shared "hello" user message carrying one extra
// image part of the given kind, so the image cost is the only thing that
// separates it from userMsgTextOnly.
func userMsgWithPart(kind client.ContentPartType) client.ChatMessage {
	part := client.ContentPart{Type: kind}
	switch kind {
	case client.ContentPartImageRef:
		part.ImageRef = "abc123"
		part.ImageName = "photo.jpg"
		part.ImageWidth = fixtureImageW
		part.ImageHeight = fixtureImageH
	case client.ContentPartImageURL:
		part.ImageURL = &client.ImageURL{URL: fixtureDataURL}
	}
	return client.ChatMessage{
		Role: "user",
		Content: client.MessageContent{Parts: []client.ContentPart{
			{Type: client.ContentPartText, Text: "hello"},
			part,
		}},
	}
}

// userMsgTextOnly is the same message without any image part, so comparing it
// with userMsgWithPart isolates the image cost.
func userMsgTextOnly() client.ChatMessage {
	return client.ChatMessage{
		Role: "user",
		Content: client.MessageContent{Parts: []client.ContentPart{
			{Type: client.ContentPartText, Text: "hello"},
		}},
	}
}

func TestEstimateMessageTokens_CountsImageRefParts(t *testing.T) {
	msgWithRef := userMsgWithPart(client.ContentPartImageRef)
	msgWithoutRef := userMsgTextOnly()

	imageCost := EstimateImageTokens(fixtureImageW, fixtureImageH)
	wantWithRef := EstimateTokenCount("hello") + imageCost + 4
	if got := EstimateMessageTokens(msgWithRef); got != wantWithRef {
		t.Errorf("EstimateMessageTokens(message with image ref) = %d; want %d (text %d + image %d + 4)",
			got, wantWithRef, EstimateTokenCount("hello"), imageCost)
	}

	wantWithoutRef := EstimateTokenCount("hello") + 4
	if got := EstimateMessageTokens(msgWithoutRef); got != wantWithoutRef {
		t.Errorf("EstimateMessageTokens(message without image ref) = %d; want %d", got, wantWithoutRef)
	}
}

func TestCalculateHistoryTokensFast_CountsImageRefParts(t *testing.T) {
	withRef := userMsgWithPart(client.ContentPartImageRef)
	withoutRef := userMsgTextOnly()

	// The fast path adds the system-prompt overhead (+10) and a per-message
	// overhead (+4) to both variants, so assert on the difference: it must be
	// exactly the image cost, independent of whether BPE has finished loading.
	gotWithRef := CalculateHistoryTokensFast([]client.ChatMessage{withRef}, "", nil)
	gotWithoutRef := CalculateHistoryTokensFast([]client.ChatMessage{withoutRef}, "", nil)

	imageCost := EstimateImageTokens(fixtureImageW, fixtureImageH)
	if delta := gotWithRef - gotWithoutRef; delta != imageCost {
		t.Errorf("CalculateHistoryTokensFast image ref delta = %d (with-ref %d, without-ref %d); want EstimateImageTokens(%d, %d) = %d",
			delta, gotWithRef, gotWithoutRef, fixtureImageW, fixtureImageH, imageCost)
	}
}

// TestEstimateMessageTokens_CountsImageURLParts guards the attachment cost: a
// user-attached image is an inline image_url part whose dimensions are never
// persisted, so it must cost the unknown-dimensions fallback instead of zero.
func TestEstimateMessageTokens_CountsImageURLParts(t *testing.T) {
	msgWithImage := userMsgWithPart(client.ContentPartImageURL)
	msgWithoutImage := userMsgTextOnly()

	imageCost := EstimateImageTokens(0, 0)
	wantWithImage := EstimateTokenCount("hello") + imageCost + 4
	if got := EstimateMessageTokens(msgWithImage); got != wantWithImage {
		t.Errorf("EstimateMessageTokens(message with image_url) = %d; want %d (text %d + image %d + 4)",
			got, wantWithImage, EstimateTokenCount("hello"), imageCost)
	}

	wantWithoutImage := EstimateTokenCount("hello") + 4
	if got := EstimateMessageTokens(msgWithoutImage); got != wantWithoutImage {
		t.Errorf("EstimateMessageTokens(message without image_url) = %d; want %d", got, wantWithoutImage)
	}
}

func TestCalculateHistoryTokensFast_CountsImageURLParts(t *testing.T) {
	withImage := userMsgWithPart(client.ContentPartImageURL)
	withoutImage := userMsgTextOnly()

	// Assert on the difference so the result is independent of whether BPE has
	// finished loading: the fast path must charge the flat attachment fallback.
	gotWithImage := CalculateHistoryTokensFast([]client.ChatMessage{withImage}, "", nil)
	gotWithoutImage := CalculateHistoryTokensFast([]client.ChatMessage{withoutImage}, "", nil)

	imageCost := EstimateImageTokens(0, 0)
	if delta := gotWithImage - gotWithoutImage; delta != imageCost {
		t.Errorf("CalculateHistoryTokensFast image_url delta = %d (with-image %d, without-image %d); want EstimateImageTokens(0, 0) = %d",
			delta, gotWithImage, gotWithoutImage, imageCost)
	}
}
