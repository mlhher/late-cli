package subagent

import (
	"fmt"
	"sort"
	"strings"
	"sync"
)

// Registry holds the active resolved subagents in deterministic order.
type Registry struct {
	mu       sync.RWMutex
	specs    map[string]Spec
	ordered  []Spec
	warnings []LoadWarning
}

// NewRegistry creates a thread-safe Registry from specs and warnings.
// Built-ins are ordered first (sorted by Name), followed by non-built-ins (sorted by Name).
func NewRegistry(specs []Spec, warnings []LoadWarning) *Registry {
	ordered := make([]Spec, 0, len(specs))
	byName := make(map[string]Spec, len(specs))
	for _, raw := range specs {
		s := cloneSpec(raw)
		if _, exists := byName[s.Name]; exists {
			continue
		}
		byName[s.Name] = s
		ordered = append(ordered, s)
	}

	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].BuiltIn != ordered[j].BuiltIn {
			return ordered[i].BuiltIn
		}
		return ordered[i].Name < ordered[j].Name
	})

	warnCopy := make([]LoadWarning, len(warnings))
	copy(warnCopy, warnings)

	return &Registry{
		specs:    byName,
		ordered:  ordered,
		warnings: warnCopy,
	}
}

func (r *Registry) setWarnings(warnings []LoadWarning) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.warnings = make([]LoadWarning, len(warnings))
	copy(r.warnings, warnings)
}

// All returns all active subagent specs in deterministic order.
func (r *Registry) All() []Spec {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Spec, len(r.ordered))
	for i, s := range r.ordered {
		out[i] = cloneSpec(s)
	}
	return out
}

// Get returns a subagent spec by name.
func (r *Registry) Get(name string) (Spec, bool) {
	if r == nil {
		return Spec{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	s, ok := r.specs[name]
	if !ok {
		return Spec{}, false
	}
	return cloneSpec(s), true
}

// Names returns all active subagent names in deterministic order.
func (r *Registry) Names() []string {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, len(r.ordered))
	for i, s := range r.ordered {
		names[i] = s.Name
	}
	return names
}

// Warnings returns a copy of any load or validation warnings recorded for this registry.
func (r *Registry) Warnings() []LoadWarning {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]LoadWarning, len(r.warnings))
	copy(out, r.warnings)
	return out
}

// FormatOrchestratorSection formats the active subagent roster for insertion
// into the orchestrator system prompt under `## Available Subagents`.
func (r *Registry) FormatOrchestratorSection() string {
	specs := r.All()
	if len(specs) == 0 {
		return "(none)"
	}
	var sb strings.Builder
	for i, s := range specs {
		if i > 0 {
			sb.WriteByte('\n')
		}
		mode := "async"
		if !s.Async {
			mode = "sync"
		}
		fmt.Fprintf(&sb, "- `%s` (%s): %s", s.Name, mode, s.Description)
	}
	return sb.String()
}

// TemplateMarkdown generates a starter Markdown subagent definition for `late subagent init`.
func TemplateMarkdown(name string) string {
	return fmt.Sprintf(`---
name: %s
description: Short summary telling the orchestrator when to delegate to this subagent.
tools:
  - read_file
  - search_content
  - find_files
  - skills
# Optional fields:
# disallowed_tools:
#   - bash
# async: true
# max_turns: 100
# model: fast
---

You are a **%s** subagent invoked by the main orchestrator.

## Goal
Describe what this subagent focuses on and what output format it should return.

## Current working dir
Your current working directory is `+"`${{CWD}}`"+`
`, name, name)
}
