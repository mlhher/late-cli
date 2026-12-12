package subagent

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"late/internal/assets"
	"late/internal/git"
	"late/internal/pathutil"
	"late/internal/trust"
)

// Layer represents an ordered source of subagent definitions (e.g., Phase 3 plugins).
type Layer struct {
	Source     SourceKind
	SourceName string
	Specs      []Spec
}

// LoadOptions configures layered subagent discovery and validation.
type LoadOptions struct {
	BuiltIns       []Spec
	ExtraLayers    []Layer
	UserDir        string
	ProjectDirs    []string
	KnownModelRefs map[string]bool
	KnownTools     map[string]bool
}

// BuiltInSpecs loads the embedded default subagents (`coder`, `researcher`).
func BuiltInSpecs() ([]Spec, error) {
	entries, err := assets.PromptsFS.ReadDir("subagents")
	if err != nil {
		return nil, fmt.Errorf("failed to read embedded subagents: %w", err)
	}

	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".md") {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)

	specs := make([]Spec, 0, len(names))
	for _, name := range names {
		path := "subagents/" + name
		data, err := assets.PromptsFS.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("failed to read embedded subagent %s: %w", path, err)
		}
		fallback := strings.TrimSuffix(name, ".md")
		spec, err := ParseMarkdown(data, fallback)
		if err != nil {
			return nil, fmt.Errorf("failed to parse embedded subagent %s: %w", path, err)
		}
		spec.Source = SourceBuiltIn
		spec.SourcePath = "embedded:" + path
		spec.BuiltIn = true
		specs = append(specs, *spec)
	}
	return specs, nil
}

// Load resolves subagent definitions across BuiltIns -> ExtraLayers -> UserDir -> ProjectDirs.
// Built-in specs are reserved and cannot be overridden or disabled by higher layers.
func Load(opts LoadOptions) (*Registry, []LoadWarning) {
	active := make(map[string]Spec, len(opts.BuiltIns))
	reserved := make(map[string]bool, len(opts.BuiltIns))
	var warnings []LoadWarning

	for _, raw := range opts.BuiltIns {
		s := cloneSpec(raw)
		if s.Source == "" {
			s.Source = SourceBuiltIn
		}
		s.BuiltIn = true
		active[s.Name] = s
		reserved[s.Name] = true
	}

	applySpec := func(s Spec, seenInLayer map[string]bool) {
		if seenInLayer != nil {
			if seenInLayer[s.Name] {
				warnings = append(warnings, LoadWarning{
					Path:     s.SourcePath,
					Subagent: s.Name,
					Message:  fmt.Sprintf("duplicate subagent name %q in same directory; keeping earlier entry", s.Name),
					IsError:  true,
				})
				return
			}
			seenInLayer[s.Name] = true
		}

		if reserved[s.Name] {
			warnings = append(warnings, LoadWarning{
				Path:     s.SourcePath,
				Subagent: s.Name,
				Message:  fmt.Sprintf("cannot override or disable built-in subagent %q", s.Name),
				IsError:  true,
			})
			return
		}

		if s.Disabled {
			if _, exists := active[s.Name]; exists {
				delete(active, s.Name)
			} else {
				warnings = append(warnings, LoadWarning{
					Path:     s.SourcePath,
					Subagent: s.Name,
					Message:  fmt.Sprintf("disabled subagent %q does not match any lower-precedence subagent", s.Name),
					IsError:  false,
				})
			}
			return
		}

		active[s.Name] = cloneSpec(s)
	}

	for _, layer := range opts.ExtraLayers {
		seen := make(map[string]bool)
		for _, raw := range layer.Specs {
			s := cloneSpec(raw)
			if s.Source == "" {
				s.Source = layer.Source
			}
			if s.SourceName == "" {
				s.SourceName = layer.SourceName
			}
			s.BuiltIn = false
			applySpec(s, seen)
		}
	}

	loadDir := func(dir string, source SourceKind) {
		if dir == "" {
			return
		}
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			return
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			warnings = append(warnings, LoadWarning{
				Path:    dir,
				Message: fmt.Sprintf("failed to read subagents directory: %v", err),
				IsError: true,
			})
			return
		}

		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		sort.Strings(names)

		seen := make(map[string]bool)
		for _, name := range names {
			if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".md") {
				continue
			}
			fullPath := filepath.Join(dir, name)
			fi, err := os.Stat(fullPath)
			if err != nil || fi.IsDir() {
				continue
			}
			data, err := os.ReadFile(fullPath)
			if err != nil {
				warnings = append(warnings, LoadWarning{
					Path:     fullPath,
					Subagent: strings.TrimSuffix(name, ".md"),
					Message:  fmt.Sprintf("failed to read subagent file: %v", err),
					IsError:  true,
				})
				continue
			}
			fallback := strings.TrimSuffix(name, ".md")
			spec, err := ParseMarkdown(data, fallback)
			if err != nil {
				warnings = append(warnings, LoadWarning{
					Path:     fullPath,
					Subagent: fallback,
					Message:  err.Error(),
					IsError:  true,
				})
				continue
			}
			spec.Source = source
			spec.SourcePath = fullPath
			spec.BuiltIn = false
			applySpec(*spec, seen)
		}
	}

	loadDir(opts.UserDir, SourceUser)
	for _, dir := range opts.ProjectDirs {
		loadDir(dir, SourceProject)
	}

	activeNames := make([]string, 0, len(active))
	for name := range active {
		activeNames = append(activeNames, name)
	}
	sort.Strings(activeNames)

	specs := make([]Spec, 0, len(activeNames))
	for _, name := range activeNames {
		spec := active[name]
		specs = append(specs, spec)
		warnings = append(warnings, ValidateToolSpecs(spec, opts.KnownTools)...)
		if opts.KnownModelRefs != nil && spec.Model != "" && !opts.KnownModelRefs[spec.Model] {
			warnings = append(warnings, LoadWarning{
				Path:     spec.SourcePath,
				Subagent: spec.Name,
				Message:  fmt.Sprintf("subagent %q references unknown model %q", spec.Name, spec.Model),
				IsError:  false,
			})
		}
	}

	return NewRegistry(specs, warnings), warnings
}

// ResolveProjectSubagentsDirs returns deduplicated project-local subagent directories
// in precedence order (git repo root first, then cwd if distinct).
func ResolveProjectSubagentsDirs(cwd string) []string {
	if cwd == "" {
		wd, err := os.Getwd()
		if err != nil {
			return []string{pathutil.LateProjectSubagentsDir()}
		}
		cwd = wd
	}

	var candidates []string
	if root, ok := git.RepoRoot(cwd); ok && root != "" {
		candidates = append(candidates, filepath.Join(root, ".late", "subagents"))
	}
	candidates = append(candidates, filepath.Join(cwd, ".late", "subagents"))

	var out []string
	for _, cand := range candidates {
		absCand, err := filepath.Abs(cand)
		if err == nil {
			cand = filepath.Clean(absCand)
		} else {
			cand = filepath.Clean(cand)
		}

		dup := false
		candInfo, candErr := os.Stat(cand)
		for _, prev := range out {
			if prev == cand {
				dup = true
				break
			}
			if candErr == nil {
				if prevInfo, prevErr := os.Stat(prev); prevErr == nil && os.SameFile(candInfo, prevInfo) {
					dup = true
					break
				}
			}
		}
		if !dup {
			out = append(out, cand)
		}
	}
	return out
}

// DiscoverDefault loads built-ins, user-global, and (unless project-local
// loading is disabled by the trust gate) project-local subagents.
func DiscoverDefault(cwd string, knownModelRefs, knownTools map[string]bool) (*Registry, []LoadWarning) {
	builtIns, err := BuiltInSpecs()
	var initWarnings []LoadWarning
	if err != nil {
		initWarnings = append(initWarnings, LoadWarning{
			Path:    "embedded:subagents",
			Message: err.Error(),
			IsError: true,
		})
	}

	userDir, _ := pathutil.LateSubagentsDir()

	// Project-local subagents are only discovered when project-local loading
	// is enabled (see trust.ProjectLocalDisabled): a project's definitions
	// set a subagent's system prompt, tool allowlist and model route, and
	// their descriptions reach the orchestrator prompt, so an untrusted
	// folder must not contribute any. Built-in and user-level subagents are
	// the user's own state and are always loaded.
	var projectDirs []string
	if !trust.ProjectLocalDisabled() {
		var trustWarnings []LoadWarning
		projectDirs, trustWarnings = trustedProjectSubagentsDirs(cwd)
		initWarnings = append(initWarnings, trustWarnings...)
	}

	reg, warnings := Load(LoadOptions{
		BuiltIns:       builtIns,
		UserDir:        userDir,
		ProjectDirs:    projectDirs,
		KnownModelRefs: knownModelRefs,
		KnownTools:     knownTools,
	})
	if len(initWarnings) > 0 {
		allWarnings := append(initWarnings, warnings...)
		reg.setWarnings(allWarnings)
		return reg, allWarnings
	}
	return reg, warnings
}

func cloneSpec(s Spec) Spec {
	if s.Tools != nil {
		toolsCopy := make([]string, len(s.Tools))
		copy(toolsCopy, s.Tools)
		s.Tools = toolsCopy
	}
	if s.DisallowedTools != nil {
		disCopy := make([]string, len(s.DisallowedTools))
		copy(disCopy, s.DisallowedTools)
		s.DisallowedTools = disCopy
	}
	return s
}

// trustedProjectSubagentsDirs resolves the project subagent directories and
// keeps only those whose owning folder is trusted. The current folder's
// directory is covered by the startup trust gate, which is only passed when
// project-local loading is enabled. The git repo root's directory, when it
// differs from the current folder, was never shown in that gate (trust is
// per folder), so it is loaded only if the repo root itself is on the
// trusted-folders allowlist; otherwise it is skipped with a warning naming
// the folder to trust. Errors reading the allowlist fail closed.
func trustedProjectSubagentsDirs(cwd string) ([]string, []LoadWarning) {
	if cwd == "" {
		if wd, err := os.Getwd(); err == nil {
			cwd = wd
		}
	}
	cwdDir := filepath.Join(cwd, ".late", "subagents")
	if abs, err := filepath.Abs(cwdDir); err == nil {
		cwdDir = filepath.Clean(abs)
	}

	var dirs []string
	var warnings []LoadWarning
	for _, dir := range ResolveProjectSubagentsDirs(cwd) {
		if sameDir(dir, cwdDir) {
			dirs = append(dirs, dir)
			continue
		}
		if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
			// Nothing the repo root could contribute.
			continue
		}
		root := filepath.Dir(filepath.Dir(dir))
		trusted, err := repoRootTrusted(root)
		if err != nil {
			warnings = append(warnings, LoadWarning{
				Path:    dir,
				Message: fmt.Sprintf("skipped: could not check whether repo root %s is trusted: %v", root, err),
			})
			continue
		}
		if !trusted {
			warnings = append(warnings, LoadWarning{
				Path:    dir,
				Message: fmt.Sprintf("skipped: repo root %s is not a trusted folder; run late there once and trust it to use its subagents", root),
			})
			continue
		}
		dirs = append(dirs, dir)
	}
	return dirs, warnings
}

// sameDir reports whether a and b name the same directory, by spelling or,
// when both exist, by identity (symlinked spellings).
func sameDir(a, b string) bool {
	if a == b {
		return true
	}
	ai, errA := os.Stat(a)
	bi, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(ai, bi)
}

// repoRootTrusted reports whether root is on the trusted-folders allowlist.
func repoRootTrusted(root string) (bool, error) {
	storePath, err := trust.StorePath()
	if err != nil {
		return false, err
	}
	return trust.IsTrusted(storePath, root)
}
