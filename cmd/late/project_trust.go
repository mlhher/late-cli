package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/term"

	"late/internal/trust"
	"late/internal/tui"
)

// trustOptions carries the explicit trust intent for a single run: the two
// command-line switches that can settle the decision without asking anyone,
// plus whether a terminal UI is available to ask.
//
// interactive is deliberately part of the options rather than something
// resolveProjectTrust infers on its own from the process state, so the
// decision stays a pure function of (cwd, opts) and can be exercised by tests
// without a controlling terminal. main() derives it from isPluginSubcommand()
// (`late plugin ...` never reaches the TUI) and resolveProjectTrust then
// additionally verifies stdin is a terminal, because a subcommand launched
// from a script can still inherit a tty.
type trustOptions struct {
	// safeMode is -safe-mode: never load any project-local `.late` source
	// and never prompt, even when the folder is already trusted.
	safeMode bool
	// trustFolder is -trust-folder: record the folder as trusted, load
	// `.late` normally and never prompt.
	trustFolder bool
	// ephemeral makes -trust-folder trust this run only, without writing
	// the trust store (set by late-podman, whose config mount is read-only).
	// It has no effect without trustFolder, so it can never grant trust on
	// its own.
	ephemeral bool
	// interactive reports whether this run was started in a mode that has a
	// terminal UI to ask the user with (false for `late plugin ...`).
	interactive bool
	// vteCompat applies the VTE screen workaround to the trust gate, as
	// resolved for the main TUI (--vte-compat / LATE_VTE_COMPAT / config).
	vteCompat bool
}

// errTrustGateQuit is returned by resolveProjectTrust when the user picked
// "Quit" (or pressed q/Esc/Ctrl+C) on the trust gate. It is not a failure:
// main() exits cleanly instead of starting the session.
var errTrustGateQuit = errors.New("trust gate: user quit")

// resolveProjectTrust decides, before anything under `.late` is touched,
// whether this run may load project-local extensions, and returns that
// decision plus an optional human-readable notice explaining an automatic or
// degraded outcome.
//
// WHY this exists and WHY it runs first: a repository's `.late` directory is
// not inert data. Everything late loads from it — plugins, their inline
// tools, their hooks (which are executed), their skills, their MCP servers,
// and the project-local approval allowlists that suppress future
// confirmation prompts — is code running with the user's full privileges.
// Cloning a stranger's repository must never be equivalent to executing it,
// so the decision has to be settled before the FIRST consumer of `.late`
// runs, not lazily partway through startup. Once one plugin manifest has
// been parsed there is no "unloaded" state left to fall back to.
//
// The ordering below is a fail-closed ladder, and every rung returns
// immediately:
//
//  1. An explicit switch always wins and never prompts.
//  2. A folder with no `.late` at all needs no answer at all (no prompt, no
//     UI), which keeps the trust machinery invisible for the overwhelming
//     majority of runs.
//  3. A `.late` that holds nothing late can act on (no plugins/, no skills/,
//     no mcp_config.json, no allowlists) also needs no answer: a stray
//     `build-hash` or `podman-image` cache file must not trigger a security
//     prompt, or users would learn to press "trust" without reading.
//  4. Only then is the trust store consulted; an already-trusted folder
//     proceeds silently.
//  5. Anything else requires a human, and only a real terminal can provide
//     one. Non-interactive runs (subcommands, pipes, CI) resolve to safe
//     mode rather than guessing.
//  6. An unreadable or corrupt store is an error, never an empty allowlist:
//     ambiguity about trust state resolves to safe mode.
//
// The notice is non-empty exactly when the outcome is automatic or degraded,
// so the caller can tell the user why the run looks different; callers must
// surface it (or drop it deliberately) rather than swallow it silently.
func resolveProjectTrust(cwd string, opts trustOptions) (trust.Decision, string, error) {
	storePath, err := trust.StorePath()
	if err != nil {
		// Without the store there is nothing to consult and nothing to
		// remember a decision in. This is a hard error for the caller to
		// degrade on: the only safe reading is "this folder is not trusted".
		return trust.DecisionSafe, "", fmt.Errorf("resolving the trusted-folders store: %w", err)
	}

	// 1. -trust-folder: the user has told us the answer outright.
	if opts.trustFolder {
		if opts.ephemeral {
			// Trust this run only; the config is read-only by design here,
			// so not saving is the expected outcome, not a degraded one.
			return trust.DecisionTrust, "", nil
		}
		if err := trust.Trust(storePath, cwd); err != nil {
			// Trust the folder for THIS run — the user asked for it — but say
			// plainly that the choice will have to be made again next time.
			return trust.DecisionTrust, fmt.Sprintf("could not remember this folder: %v", err), nil
		}
		return trust.DecisionTrust, "", nil
	}

	// 2. -safe-mode outranks even an existing trust entry: asking for a
	// session that ignores project code must not silently load project code.
	if opts.safeMode {
		return trust.DecisionSafe, "", nil
	}

	// 3./4. Nothing prompt-worthy under `.late` -> no decision needed.
	lateDir := filepath.Join(cwd, trust.ProjectLocalDirName)
	fi, statErr := os.Stat(lateDir)
	switch {
	case statErr != nil:
		if os.IsNotExist(statErr) {
			return trust.DecisionNone, "", nil
		}
		// The directory exists but cannot be inspected (permissions, an
		// unresolvable link). Assume it might hold extensions.
	case !fi.IsDir():
		// `.late` exists as a plain file. Nothing under it can be loaded, so
		// this is arguably not an attack surface — but it is a shape late
		// cannot reason about, and an unexpected shape must never be read as
		// "nothing worth asking about". Fail closed instead.
		return trust.DecisionSafe, fmt.Sprintf("the project-local %s entry is not a directory; defaulting to safe mode", trust.ProjectLocalDirName), nil
	case !hasActionableProjectLocalEntries(lateDir):
		return trust.DecisionNone, "", nil
	}

	// 5. The folder is on the allowlist: load everything, say nothing.
	trusted, err := trust.IsTrusted(storePath, cwd)
	if err != nil {
		// A corrupt or unreadable store must not be read as "empty".
		return trust.DecisionSafe, fmt.Sprintf("could not read the trusted-folders store: %v", err), nil
	}
	if trusted {
		return trust.DecisionTrust, "", nil
	}

	// 6. Somebody has to decide. `late plugin ...` has no UI, and neither
	// does a run whose stdin is a pipe: both resolve to safe mode instead of
	// blocking forever on a prompt nobody can answer.
	if !isInteractiveTerminal(opts.interactive) {
		if isPluginSubcommand() {
			return trust.DecisionSafe, "project-local .late plugins, skills, subagents, MCP servers and allowlists are hidden because this folder is not trusted yet; open late interactively in this folder to choose", nil
		}
		return trust.DecisionSafe, "non-interactive stdin; defaulting to safe mode", nil
	}

	// 7. Ask, on a full-screen gate that has not loaded anything yet.
	choice, err := tui.RunTrustGate(cwd, opts.vteCompat)
	if err != nil {
		// A gate that could not run is not an approval. Propagate the error
		// with no decision so the caller can degrade loudly.
		return trust.DecisionSafe, "", err
	}
	switch choice {
	case trust.ChoiceTrust:
		if err := trust.Trust(storePath, cwd); err != nil {
			return trust.DecisionTrust, fmt.Sprintf("could not remember this folder: %v", err), nil
		}
		return trust.DecisionTrust, "", nil
	case trust.ChoiceQuit:
		// Quit means quit: nothing is loaded and the session never starts.
		return trust.DecisionSafe, "", errTrustGateQuit
	default:
		// ChoiceSafe and the zero ChoiceAsk both mean "don't load it": an
		// unanswered or unrecognized answer must never mean "run it".
		return trust.DecisionSafe, "", nil
	}
}

// isInteractiveTerminal reports whether the trust gate may prompt. It needs
// BOTH halves: opts.interactive says the process was started as an
// interactive session rather than a positional subcommand, and term.IsTerminal
// says a human is actually attached to stdin. Either one alone is not enough:
// `late plugin install` run from a login shell has a terminal, and a
// piped `late` under a tty-holding parent does not.
func isInteractiveTerminal(optsInteractive bool) bool {
	if !optsInteractive {
		return false
	}
	return term.IsTerminal(int(os.Stdin.Fd()))
}

// hasActionableProjectLocalEntries reports whether a `.late` directory holds
// anything late would actually load and act on:
//
//   - a `plugins` subdirectory,
//   - a `skills` subdirectory,
//   - a `subagents` subdirectory,
//   - an `mcp_config.json` file,
//   - an `allowed_commands.json` file,
//   - an `allowed_tools.json` file.
//
// Every candidate is inspected with os.Lstat first, so a candidate that is
// itself a symlink is judged by what it POINTS at rather than by the link
// inode: a dangling link resolves to nothing and stays uncounted (it cannot be
// loaded), while a link into a real directory is loadable content and must
// count — late's loaders follow symlinks, so a repository could otherwise hide
// executable plugins behind a link that the gate ignores. The point of the
// check is to keep the trust prompt meaningful: a repository whose `.late`
// only holds a build cache or a container image marker must not interrupt the
// user with a security question.
func hasActionableProjectLocalEntries(lateDir string) bool {
	for _, name := range []string{"plugins", "skills", "subagents"} {
		if isActionableProjectLocalEntry(filepath.Join(lateDir, name), true) {
			return true
		}
	}
	for _, name := range []string{"mcp_config.json", "allowed_commands.json", "allowed_tools.json"} {
		if isActionableProjectLocalEntry(filepath.Join(lateDir, name), false) {
			return true
		}
	}
	return false
}

// isActionableProjectLocalEntry inspects one candidate under `.late` and
// reports whether it is loadable content of the wanted kind (wantDir: a
// subdirectory, otherwise a file). A missing entry, an unreadable entry and a
// dangling symlink are all simply "not content".
func isActionableProjectLocalEntry(path string, wantDir bool) bool {
	fi, err := os.Lstat(path)
	if err != nil {
		return false
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		// Follow the link exactly once; a broken target yields an error and
		// is therefore not counted.
		if fi, err = os.Stat(path); err != nil {
			return false
		}
	}
	if wantDir {
		return fi.IsDir()
	}
	return !fi.IsDir()
}

// isPluginSubcommand reports whether this process was launched as
// `late plugin ...`, the only positional subcommand that is still running
// when the trust gate is resolved and never reaches the TUI, so the gate
// cannot prompt it; it resolves non-interactively instead.
//
// `late session ...` and `late worktree ...` are deliberately NOT matched:
// their exiting forms (list, delete, create, ...) return before the gate
// runs, and the forms that get this far (`late session load <id>`, a bare
// `late worktree`) go on to start the interactive TUI, so they must be
// prompted like a plain `late`.
func isPluginSubcommand() bool {
	return flag.NArg() > 0 && flag.Arg(0) == "plugin"
}

// validateTrustFlags rejects contradictory trust flags. -safe-mode says "run
// nothing from this folder", -trust-folder says "run everything from this
// folder and remember it"; passing both is ambiguous, exactly like the
// --continue/--continue-project pair. The messaging mirrors that error.
func validateTrustFlags(opts trustOptions) error {
	if opts.safeMode && opts.trustFolder {
		return fmt.Errorf("trust flags are mutually exclusive; pass at most one of -safe-mode, -trust-folder")
	}
	return nil
}
