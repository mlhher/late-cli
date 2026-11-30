package common

import (
	"context"
	"encoding/json"
	"sort"
	"sync"
)

// Tool represents a primitive tool that the agent can execute.
type Tool interface {
	Name() string
	Description() string
	Parameters() json.RawMessage
	Execute(ctx context.Context, args json.RawMessage) (string, error)
	RequiresConfirmation(args json.RawMessage) bool
	CallString(args json.RawMessage) string
}

// ToolOrigin optionally reports where a registered tool originated so
// subagent allowlists (e.g. "mcp:*", "plugin:*", "external:*", "skills")
// match reliably.
type ToolOrigin interface {
	ToolSource() string // "builtin", "mcp", "plugin", "external", "skill"
}

// ToolRegistry stores available tools.
//
// It is safe for concurrent use: tool registration and lookups can occur
// concurrently while orchestrator goroutines execute tool calls.
type ToolRegistry struct {
	mu    sync.RWMutex
	tools map[string]Tool
}

func NewToolRegistry() *ToolRegistry {
	return &ToolRegistry{
		tools: make(map[string]Tool),
	}
}

func (r *ToolRegistry) Register(t Tool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tools[t.Name()] = t
}

// Unregister removes a tool from the registry by name. Used when a plugin
// is removed or disabled at runtime so its tools stop being advertised.
func (r *ToolRegistry) Unregister(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.tools, name)
}

func (r *ToolRegistry) Get(name string) Tool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.tools[name]
}

func (r *ToolRegistry) All() []Tool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	all := make([]Tool, 0, len(r.tools))
	for _, t := range r.tools {
		all = append(all, t)
	}
	sort.Slice(all, func(i, j int) bool {
		return all[i].Name() < all[j].Name()
	})
	return all
}

// TodoItem represents a single item in a todo list.
type TodoItem struct {
	Text string
	Done bool
}

// TodoProvider provides a read-only snapshot of current todos.
type TodoProvider interface {
	GetTodos() []TodoItem
}

// ConversationResetter clears tool state that must not carry into a new
// conversation.
type ConversationResetter interface {
	ResetConversationState()
}
