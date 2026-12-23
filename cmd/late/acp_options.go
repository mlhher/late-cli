package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"late/internal/acp"
	"late/internal/common"
	appconfig "late/internal/config"
	"late/internal/tool"
	"maps"
	"path/filepath"
	"slices"
	"strings"
)

// acpDefaultRef is the choice that follows Late's configuration.
const acpDefaultRef = "default"

// acpModelChoice is one selectable model from Late's configuration.
type acpModelChoice struct {
	ref     string
	name    string
	setting appconfig.ModelSetting
}

func (s *acpSession) initOptions(appConfig *appconfig.Config, def appconfig.ModelSetting, workerModel string) {
	s.models = acpModelChoices(appConfig, def)
	s.plannerRef = acpPlannerRef(appConfig, s.models)
	s.workerRef = acpDefaultRef
	if appConfig != nil {
		s.reasoning = appConfig.ACPReasoning
	}
	s.workerEfforts = make(map[string]string)
	if len(s.reasoning[workerModel].Levels) > 0 {
		s.workerEfforts[workerModel] = acpDefaultRef
	}
	s.plannerEffort = acpDefaultRef
	for _, choice := range s.models {
		model := s.reasoningKey(choice.setting)
		if choice.ref == s.plannerRef {
			s.plannerModel = model
		}
		if choice.ref == acpDefaultRef {
			continue
		}
		if len(s.reasoning[model].Levels) > 0 {
			s.workerEfforts[model] = acpDefaultRef
		}
	}
}

// acpModelChoices lists the configured models. The first choice is the
// top-level openai_* configuration (or its environment overrides).
func acpModelChoices(cfg *appconfig.Config, def appconfig.ModelSetting) []acpModelChoice {
	choices := []acpModelChoice{{ref: acpDefaultRef, name: acpModelName(def.Model) + " (default)", setting: def}}
	seen := map[string]bool{acpDefaultRef: true}
	if cfg != nil {
		for _, m := range cfg.Models {
			ref := m.Reference()
			if ref == "" || seen[ref] {
				continue
			}
			seen[ref] = true
			name := acpModelName(m.Model)
			if m.ID != "" && m.ID != m.Model {
				name = m.ID + " · " + name
			}
			choices = append(choices, acpModelChoice{ref: ref, name: name, setting: m})
		}
	}
	return choices
}

// acpModelName shortens file-path model names served by llama.cpp.
func acpModelName(model string) string {
	if model == "" {
		return "server default"
	}
	if strings.ContainsRune(model, '/') && strings.HasSuffix(model, ".gguf") {
		return strings.TrimSuffix(filepath.Base(model), ".gguf")
	}
	return model
}

// acpPlannerRef returns the choice the configuration routes the planner to.
func acpPlannerRef(cfg *appconfig.Config, choices []acpModelChoice) string {
	if cfg == nil {
		return acpDefaultRef
	}
	setting, ok := cfg.GetModelForAgent("orchestrator")
	if !ok {
		return acpDefaultRef
	}
	for _, c := range choices[1:] {
		if c.setting.Reference() == setting.Reference() {
			return c.ref
		}
	}
	return acpDefaultRef
}

func acpSelectOptions(choices []acpModelChoice, defaultName string) []map[string]any {
	out := make([]map[string]any, 0, len(choices))
	for i, c := range choices {
		name := c.name
		if i == 0 && defaultName != "" {
			name = defaultName
		}
		out = append(out, map[string]any{"value": c.ref, "name": name})
	}
	return out
}

func (s *acpSession) reasoningKey(setting appconfig.ModelSetting) string {
	if _, ok := s.reasoning[setting.ID]; setting.ID != "" && ok {
		return setting.ID
	}
	return setting.Model
}

func reasoningBody(cfg appconfig.ACPReasoning, level string) map[string]any {
	if level == "" || level == acpDefaultRef {
		return nil
	}
	body := map[string]any{"reasoning_effort": level}
	if !cfg.ChatTemplate {
		return body
	}
	if level == "off" {
		body = map[string]any{"enable_thinking": false}
	}
	return map[string]any{"chat_template_kwargs": body}
}

func effortChoices(cfg appconfig.ACPReasoning) []map[string]any {
	choices := []map[string]any{}
	if len(cfg.Levels) == 0 {
		return choices
	}
	for _, v := range append([]string{acpDefaultRef}, cfg.Levels...) {
		if v == "" {
			continue
		}
		name := strings.ToUpper(v[:1]) + v[1:]
		if v == "xhigh" {
			name = "XHigh"
		}
		choices = append(choices, map[string]any{"value": v, "name": name, "label": name})
	}
	return choices
}

// T3 reads per-model reasoning metadata from the ACP model catalog before the first turn.
func (s *acpSession) setupResult() map[string]any {
	result := map[string]any{"sessionId": s.id, "configOptions": s.configOptions()}
	if len(s.reasoning) == 0 {
		return result
	}
	var available []map[string]any
	for _, c := range s.models {
		choices := effortChoices(s.reasoning[s.reasoningKey(c.setting)])
		available = append(available, map[string]any{"modelId": c.ref, "name": c.name, "_meta": map[string]any{
			"supportsReasoningEffort": len(choices) > 0, "reasoningEfforts": choices, "reasoningEffort": acpDefaultRef,
		}})
	}
	result["models"] = map[string]any{"currentModelId": s.plannerRef, "availableModels": available}
	return result
}

func workerEffortID(model string) string {
	sum := sha256.Sum256([]byte(model))
	return fmt.Sprintf("worker_effort_%x", sum[:8])
}

func (s *acpSession) configOptions() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	options := []map[string]any{
		{
			"id":           "model",
			"name":         "Planner model",
			"description":  "Model for the planning agent in this thread.",
			"category":     "model",
			"type":         "select",
			"currentValue": s.plannerRef,
			"options":      acpSelectOptions(s.models, ""),
		},
		{
			"id":           "worker_model",
			"name":         "Worker model",
			"description":  "Model for coder and researcher workers in this thread.",
			"type":         "select",
			"currentValue": s.workerRef,
			"options":      acpSelectOptions(s.models, "As configured in Late"),
		},
	}

	if len(s.reasoning[s.plannerModel].Levels) > 0 {
		options = append(options, map[string]any{
			"id": "planner_effort", "name": "Planner reasoning", "category": "thought_level",
			"type": "select", "currentValue": s.plannerEffort,
			"options": effortChoices(s.reasoning[s.plannerModel]),
		})
	}
	// Worker options are independent of the planner model. Stable IDs let T3
	// restore them in any order, including before the worker model is selected.
	for _, model := range slices.Sorted(maps.Keys(s.workerEfforts)) {
		name := "Worker reasoning"
		if len(s.workerEfforts) > 1 || len(s.models) > 1 {
			name += " · " + acpModelName(model)
		}
		options = append(options, map[string]any{
			"id": workerEffortID(model), "name": name, "type": "select",
			"currentValue": s.workerEfforts[model], "options": effortChoices(s.reasoning[model]),
		})
	}
	return options
}

func (s *acpSession) setConfigOption(configID, value string) (any, error) {
	if err := s.applyConfigOption(configID, value); err != nil {
		return nil, err
	}
	return map[string]any{"configOptions": s.configOptions()}, nil
}

func (s *acpSession) applyConfigOption(configID, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.turn != nil {
		return acp.Errorf(acp.CodeInvalidRequest, "wait for the current turn to finish before changing settings")
	}
	switch configID {
	case "model", "worker_model":
		i := slices.IndexFunc(s.models, func(c acpModelChoice) bool { return c.ref == value })
		if i < 0 {
			return acp.Errorf(acp.CodeInvalidParams, "unknown model %q", value)
		}
		if configID == "model" {
			s.selectPlanner(s.models[i])
			return nil
		}
		s.workerRef, s.workerSetting = value, nil
		if value != acpDefaultRef {
			s.workerSetting = &s.models[i].setting
		}
		return nil
	case "planner_effort":
		if err := s.checkEffort(s.plannerModel, value); err != nil {
			return err
		}
		s.plannerEffort = value
		s.root.SetExtraBody(reasoningBody(s.reasoning[s.plannerModel], value))
		return nil
	}
	for model := range s.workerEfforts {
		if configID == workerEffortID(model) {
			if err := s.checkEffort(model, value); err != nil {
				return err
			}
			s.workerEfforts[model] = value
			return nil
		}
	}
	return acp.Errorf(acp.CodeInvalidParams, "unknown config option %q", configID)
}

// selectPlanner must be called with s.mu held. It does not contact the new
// backend; the next prompt probes it.
func (s *acpSession) selectPlanner(choice acpModelChoice) {
	if s.plannerRef == choice.ref {
		return
	}
	s.root.Session().SetClient(configuredModelClient(choice.setting, s.enableImages, nil))
	s.root.SetExtraBody(nil)
	s.plannerRef, s.plannerModel, s.plannerEffort = choice.ref, s.reasoningKey(choice.setting), acpDefaultRef
	s.discovered = false
}

func (s *acpSession) checkEffort(model, value string) error {
	levels := s.reasoning[model].Levels
	if len(levels) == 0 || value == "" || (value != acpDefaultRef && !slices.Contains(levels, value)) {
		return acp.Errorf(acp.CodeInvalidParams, "unsupported reasoning level %q", value)
	}
	return nil
}

// acpCommands are the slash commands that work in chat. Late answers them
// directly without calling the model.
var acpCommands = []struct{ name, description string }{
	{"help", "Show what Late supports in this client"},
	{"model", "Show the planner and worker models"},
	{"subagents", "List the workers Late can start"},
	{"todos", "Show the planner's todo list"},
}

// acpTerminalCommands exist only in Late's terminal UI.
var acpTerminalCommands = map[string]string{
	"new":            "Start a new thread instead.",
	"rewind":         "Use the thread's checkpoints to roll back instead.",
	"rewind-compose": "Use the thread's checkpoints to roll back instead.",
	"compose":        "Write the message in the composer instead.",
	"themes":         "Themes apply to Late's terminal UI only.",
	"infobar":        "The info bar exists in Late's terminal UI only.",
	"timestamps":     "Timestamps are part of Late's terminal UI only.",
	"log":            "Ask Late to show the git log instead.",
	"quit":           "Close the thread instead.",
}

// acpBuiltInCommand reports whether Late itself owns a slash command. Plugins
// cannot replace those.
func acpBuiltInCommand(name string) bool {
	_, terminal := acpTerminalCommands[name]
	return terminal || slices.ContainsFunc(acpCommands, func(c struct{ name, description string }) bool { return c.name == name })
}

func (s *acpSession) advertiseCommands() {
	cmds := make([]map[string]any, 0, len(acpCommands))
	for _, c := range acpCommands {
		cmds = append(cmds, map[string]any{"name": c.name, "description": c.description})
	}
	if s.plugins != nil {
		for _, name := range slices.Compact(s.plugins.PluginCommands()) {
			if name = strings.TrimPrefix(name, "/"); !acpBuiltInCommand(name) {
				cmds = append(cmds, map[string]any{"name": name, "description": "Plugin command"})
			}
		}
	}
	if activate, ok := s.root.Registry().Get("activate_skill").(tool.ActivateSkillTool); ok {
		for _, name := range slices.Sorted(maps.Keys(activate.Skills)) {
			cmds = append(cmds, map[string]any{
				"name":        "$" + name,
				"description": activate.Skills[name].Metadata.Description,
			})
		}
	}
	s.update(map[string]any{"sessionUpdate": "available_commands_update", "availableCommands": cmds})
}

// runCommand answers a slash command. It reports false for text that is
// not a Late command, which then goes to the model.
func (s *acpSession) runCommand(text string) (string, bool) {
	fields := strings.Fields(text)
	if len(fields) == 0 || !strings.HasPrefix(fields[0], "/") {
		return "", false
	}
	name := strings.TrimPrefix(fields[0], "/")
	if hint, ok := acpTerminalCommands[name]; ok {
		return fmt.Sprintf("`/%s` is part of Late's terminal UI. %s", name, hint), true
	}
	if len(fields) > 1 {
		// Local commands take no arguments; "/subagents find the bug" is a request for the planner.
		return "", false
	}

	var b strings.Builder
	switch name {
	case "help":
		b.WriteString("Late plans in this thread and hands edits and research to workers.\n\n")
		for _, c := range acpCommands {
			fmt.Fprintf(&b, "- `/%s`: %s\n", c.name, c.description)
		}
		b.WriteString("\nPick the planner model in the model picker and the worker model in the model options. ")
		b.WriteString("Globally installed plugins and their hooks are active. Project-local `.late` plugins, skills, subagents and MCP servers are not loaded in this client.")
	case "model":
		for _, opt := range s.configOptions() {
			current := opt["currentValue"].(string)
			for _, o := range opt["options"].([]map[string]any) {
				if o["value"] == current {
					fmt.Fprintf(&b, "- %s: %s\n", opt["name"], o["name"])
				}
			}
		}
		if len(s.models) > 1 {
			b.WriteString("\nAvailable: ")
			names := make([]string, 0, len(s.models))
			for _, m := range s.models {
				names = append(names, m.name)
			}
			b.WriteString(strings.Join(names, ", "))
		}
	case "subagents":
		for _, spec := range s.subagents.All() {
			fmt.Fprintf(&b, "- **%s**: %s", spec.Name, strings.TrimSpace(spec.Description))
			if spec.Model != "" {
				fmt.Fprintf(&b, " (model: %s)", acpModelName(spec.Model))
			}
			b.WriteString("\n")
		}
	case "todos":
		todos := s.todos()
		if len(todos) == 0 {
			b.WriteString("No todos yet.")
		}
		for i, t := range todos {
			mark := " "
			if t.Done {
				mark = "x"
			}
			fmt.Fprintf(&b, "%d. [%s] %s\n", i+1, mark, t.Text)
		}
	default:
		return "", false
	}
	return strings.TrimRight(b.String(), "\n"), true
}

// runPluginCommand runs a slash command that a plugin handles. Like runCommand,
// it reports false for text that goes to the model.
func (s *acpSession) runPluginCommand(ctx context.Context, text string) (string, bool) {
	fields := strings.Fields(text)
	if s.plugins == nil || len(fields) == 0 || !strings.HasPrefix(fields[0], "/") || acpBuiltInCommand(fields[0][1:]) {
		return "", false
	}
	out, handled, err := s.plugins.HandleCommand(ctx, fields[0], fields[1:])
	switch {
	case !handled:
		return "", false
	case err != nil:
		return err.Error(), true
	case out == "":
		return fmt.Sprintf("Ran `%s`.", fields[0]), true
	}
	return out, true
}

// todos returns the planner's todo list.
func (s *acpSession) todos() []common.TodoItem {
	if p, ok := s.root.Registry().Get("list_todos").(common.TodoProvider); ok {
		return p.GetTodos()
	}
	return nil
}

// publishPlan sends the planner's todo list as the thread's plan. Late does
// not track which item is in progress, so open items are pending.
func (s *acpSession) publishPlan() {
	todos := s.todos()
	entries := make([]map[string]any, 0, len(todos))
	for _, t := range todos {
		status := "pending"
		if t.Done {
			status = "completed"
		}
		entries = append(entries, map[string]any{"content": t.Text, "priority": "medium", "status": status})
	}
	s.update(map[string]any{"sessionUpdate": "plan", "entries": entries})
}
