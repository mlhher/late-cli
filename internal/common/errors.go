package common

import "errors"

// ErrIncompleteReasoningResponse is returned when a model ends a turn after
// emitting only reasoning with no visible content and no tool calls, and
// retries do not recover a complete response.
var ErrIncompleteReasoningResponse = errors.New("model stopped during reasoning without output or tool calls")
