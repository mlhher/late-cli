package client

import (
	"encoding/json"
	"fmt"
	"strings"
)

// CompletionRequest represents a standard prompt to llama.cpp
type CompletionRequest struct {
	Prompt      string   `json:"prompt"`
	Temperature float64  `json:"temperature,omitempty"`
	N_Predict   int      `json:"n_predict,omitempty"`
	Stop        []string `json:"stop,omitempty"`
	Stream      bool     `json:"stream,omitempty"`
}

// CompletionResponse represents the response
type CompletionResponse struct {
	Content string `json:"content"`
	Stop    bool   `json:"stop"`
}

type ChatMessage struct {
	Role             string         `json:"role"`
	Content          MessageContent `json:"content"`
	ReasoningContent string         `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCall     `json:"tool_calls,omitempty"`
	ToolCallID       string         `json:"tool_call_id,omitempty"` // For tool responses
	AttachedFiles    []string       `json:"-"`                      // Purely for UI display
	// Timestamp records when the session appended the message to history
	// (RFC3339). Optional: legacy history entries predate the field and
	// render without a time prefix in the transcript.
	Timestamp string `json:"timestamp,omitempty"`
}

func (m *ChatMessage) UnmarshalJSON(data []byte) error {
	type Alias ChatMessage
	aux := struct {
		*Alias
		Reasoning string `json:"reasoning,omitempty"`
	}{
		Alias: (*Alias)(m),
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	if m.ReasoningContent == "" && aux.Reasoning != "" {
		m.ReasoningContent = aux.Reasoning
	}
	return nil
}

type MessageContent struct {
	Text  string
	Parts []ContentPart
}

func (c MessageContent) MarshalJSON() ([]byte, error) {
	if len(c.Parts) > 0 {
		return json.Marshal(c.Parts)
	}
	return json.Marshal(c.Text)
}

func (c *MessageContent) UnmarshalJSON(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	if data[0] == '"' {
		return json.Unmarshal(data, &c.Text)
	}
	return json.Unmarshal(data, &c.Parts)
}

func (c MessageContent) String() string {
	if len(c.Parts) > 0 {
		var sb strings.Builder
		for i, p := range c.Parts {
			if p.Type == ContentPartText {
				if i > 0 {
					sb.WriteString(" ")
				}
				sb.WriteString(p.Text)
			}
		}
		return sb.String()
	}
	return c.Text
}

// UIString returns the text content excluding parts marked as attachments.
func (c MessageContent) UIString() string {
	if len(c.Parts) > 0 {
		var sb strings.Builder
		first := true
		for _, p := range c.Parts {
			if p.Type == ContentPartText && !p.IsAttachment {
				if !first {
					sb.WriteString(" ")
				}
				sb.WriteString(p.Text)
				first = false
			}
		}
		return sb.String()
	}
	return c.Text
}

func TextContent(s string) MessageContent {
	return MessageContent{Text: s}
}

type ContentPartType string

const (
	ContentPartText     ContentPartType = "text"
	ContentPartImageURL ContentPartType = "image_url"
	// ContentPartImageRef is a history-only reference to a blob in the session's
	// images directory. It never appears in a request body: ResolveImageRefs
	// strips it and hoists a real image_url part into an injected user message.
	ContentPartImageRef ContentPartType = "late_image_ref"
)

type ContentPart struct {
	Type         ContentPartType `json:"type"`
	Text         string          `json:"text,omitempty"`
	ImageURL     *ImageURL       `json:"image_url,omitempty"`
	IsAttachment bool            `json:"-"` // Purely for UI filtering
	// Persisted ref to a blob in the session's images directory. History-only
	// metadata: the resolver removes the late_image_ref part carrying it from
	// the request copy and rebuilds the message (see ResolveImageRefs).
	ImageRef    string `json:"late_ref,omitempty"`  // blob name "<sha256>.<ext>"
	ImageName   string `json:"late_name,omitempty"` // caption label, e.g. "photo.jpg"
	ImageWidth  int    `json:"late_w,omitempty"`    // dims as delivered to the model
	ImageHeight int    `json:"late_h,omitempty"`
}

// ImageLabel is the human- and model-facing label of an image part: the display
// name (falling back to the blob name) plus the delivered dimensions when they
// are known. Both the request-time caption and the TUI transcript label use it,
// so the two cannot drift apart.
func (p ContentPart) ImageLabel() string {
	name := p.ImageName
	if name == "" {
		name = p.ImageRef
	}
	if p.ImageWidth > 0 && p.ImageHeight > 0 {
		return name + fmt.Sprintf(" (%dx%d)", p.ImageWidth, p.ImageHeight)
	}
	return name
}

type ImageURL struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"`
}

type ToolCall struct {
	Index    int          `json:"index"`
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type ToolDefinition struct {
	Type     string             `json:"type"`
	Function FunctionDefinition `json:"function"`
}

type FunctionDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type StreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type ChatCompletionRequest struct {
	Model         string           `json:"model,omitempty"`
	Messages      []ChatMessage    `json:"messages"`
	Temperature   float64          `json:"temperature,omitempty"`
	Stream        bool             `json:"stream,omitempty"`
	StreamOptions *StreamOptions   `json:"stream_options,omitempty"`
	Stop          []string         `json:"stop,omitempty"`
	Tools         []ToolDefinition `json:"tools,omitempty"`
	ToolChoice    any              `json:"tool_choice,omitempty"`
	LogitBias     map[string]int   `json:"logit_bias,omitempty"`
	ExtraBody     map[string]any   `json:"extra_body,omitempty"`
	OnConnect     func()           `json:"-"`
	// SessionID identifies the conversation this request belongs to. It is
	// never part of the JSON body; when the model config names a session
	// header (Config.SessionIDHeaderName), it is sent there instead (see
	// applySessionHeader). OpenCode hosts default to x-opencode-session.
	SessionID string `json:"-"`
}

type ChatCompletionResponse struct {
	ID      string                 `json:"id"`
	Object  string                 `json:"object"`
	Created int64                  `json:"created"`
	Choices []ChatCompletionChoice `json:"choices"`
	Usage   Usage                  `json:"usage,omitempty"`
}

type ChatCompletionChoice struct {
	Index        int         `json:"index"`
	Message      ChatMessage `json:"message"`
	FinishReason string      `json:"finish_reason"`
}

// Chunk types for streaming
type ChatCompletionChunk struct {
	ID      string                      `json:"id"`
	Object  string                      `json:"object"`
	Created int64                       `json:"created"`
	Choices []ChatCompletionChunkChoice `json:"choices"`
	Usage   Usage                       `json:"usage,omitempty"`
	Timings Timings                     `json:"timings,omitempty"`
	// PromptProgress is sent by llama.cpp while it evaluates the prompt (before
	// the first token) when the request asks for it.
	PromptProgress *PromptProgress `json:"prompt_progress,omitempty"`
}

type ChatCompletionChunkChoice struct {
	Index        int         `json:"index"`
	Delta        ChatMessage `json:"delta"`
	FinishReason string      `json:"finish_reason"`
}

// Timings is llama.cpp's own measurement of a request: how many prompt tokens
// it had to evaluate (CacheN more were reused from its KV cache) and how fast
// it evaluated and generated. It is all zero for servers that do not send it.
type Timings struct {
	CacheN             int     `json:"cache_n"`
	PromptN            int     `json:"prompt_n"`
	PromptMS           float64 `json:"prompt_ms"`
	PromptPerSecond    float64 `json:"prompt_per_second"`
	PredictedN         int     `json:"predicted_n"`
	PredictedMS        float64 `json:"predicted_ms"`
	PredictedPerSecond float64 `json:"predicted_per_second"`
}

// PromptProgress reports how far llama.cpp is into evaluating the prompt.
// Processed counts the tokens handled so far including the Cache tokens that
// were reused, so the work still to do is Total-Cache and the work done is
// Processed-Cache.
type PromptProgress struct {
	Total     int     `json:"total"`
	Cache     int     `json:"cache"`
	Processed int     `json:"processed"`
	TimeMS    float64 `json:"time_ms"`
}

type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

type PropsResponse struct {
	DefaultGenerationSettings GenerationSettings `json:"default_generation_settings"`
	Modalities                Modalities         `json:"modalities"`
}

type Modalities struct {
	Vision bool `json:"vision"`
	Audio  bool `json:"audio"`
}

type GenerationSettings struct {
	Params GenerationParams `json:"params"`
	NCtx   int              `json:"n_ctx"`
}

type GenerationParams struct {
	Seed        int64   `json:"seed"`
	Temperature float64 `json:"temperature"`
	TopK        int     `json:"top_k"`
	TopP        float64 `json:"top_p"`
}

type APIErrorResponse struct {
	Error struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    any    `json:"code"`
	} `json:"error"`
}
