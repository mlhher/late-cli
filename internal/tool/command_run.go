package tool

import (
	"context"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"late/internal/proc"
)

const (
	// defaultCommandTimeout leaves room for ordinary builds and test runs.
	defaultCommandTimeout = 120 * time.Second
	maxCommandTimeout     = 30 * time.Minute

	// The TUI matches the start of these texts (internal/tui/toolresult.go).
	timedOutPrefix = "Command timed out after "
	stoppedText    = "Command was stopped before it finished."

	leftoverNote = "[The command finished but left a background process running that kept its output open, so Late killed that process. Background processes cannot be kept running between calls.]\n"
)

// commandKillGrace is how long processes get to exit after being asked to, and
// how long a finished command may wait for whoever still holds its output.
var commandKillGrace = 2 * time.Second

// commandTimeout is the optional "timeout" argument, in seconds. Models do not
// always keep to the schema, so numeric strings and fractions are accepted.
type commandTimeout float64

func (t *commandTimeout) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `" `)
	if s == "" || s == "null" {
		return nil
	}
	seconds, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return fmt.Errorf("timeout must be a number of seconds, got %s", b)
	}
	*t = commandTimeout(seconds)
	return nil
}

func (t commandTimeout) duration() time.Duration {
	seconds := float64(t)
	if seconds <= 0 || math.IsNaN(seconds) {
		return defaultCommandTimeout
	}
	return time.Duration(math.Min(math.Ceil(seconds), maxCommandTimeout.Seconds())) * time.Second
}

// timeoutParameter is the JSON schema property of the "timeout" argument.
func timeoutParameter() string {
	return fmt.Sprintf(
		`"timeout": { "type": "integer", "description": "Optional: seconds until the command is killed (default %d, max %d). Raise it for commands you expect to take longer." }`,
		int(defaultCommandTimeout.Seconds()), int(maxCommandTimeout.Seconds()),
	)
}

type commandResult struct {
	output   *outputCapture
	err      error // how the command itself failed, nil on success
	timeout  time.Duration
	timedOut bool
	stopped  bool // ctx was cancelled, usually because the user stopped the agent
	leftover bool // a background process had to be killed to get the output
}

// interrupted returns the result text for a command that did not get to finish,
// given the output it printed so far. ok is false when it did finish.
func (r commandResult) interrupted(output string) (text string, ok bool) {
	switch {
	case r.stopped:
		text = stoppedText
	case r.timedOut:
		text = fmt.Sprintf("%s%ds and was killed. ", timedOutPrefix, int(r.timeout.Seconds()))
		if r.timeout >= maxCommandTimeout {
			text += "This is the longest timeout allowed: change the command or split it into smaller steps."
		} else {
			text += fmt.Sprintf("Change the command, or if you are sure it just needs longer, retry with a higher `timeout` (max %d).", int(maxCommandTimeout.Seconds()))
		}
	default:
		return "", false
	}
	if strings.TrimSpace(output) == "" {
		return text + " It printed no output.", true
	}
	return text + " Output so far:\n" + output, true
}

// withNotes puts what the model should know about the run in front of the output.
func (r commandResult) withNotes(output string) string {
	if r.leftover {
		return leftoverNote + output
	}
	return output
}

// runCommand runs the command made by build and returns once it has finished,
// timed out or been stopped through ctx. In the last two cases its whole process
// tree is asked to exit and then killed. build must pass its context to
// exec.CommandContext.
func runCommand(ctx context.Context, timeout time.Duration, build func(context.Context) *exec.Cmd) (result commandResult) {
	result = commandResult{output: &outputCapture{}, timeout: timeout}
	defer func() {
		if result.err != nil || result.timedOut || result.stopped {
			MarkFailed(ctx)
		}
	}()

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := build(runCtx)
	proc.NewSession(cmd)
	cmd.Cancel = func() error { return proc.Terminate(cmd) }
	cmd.WaitDelay = commandKillGrace

	// The pipe is ours rather than exec's, so that Wait returns as soon as the
	// command exits even if a background process still holds the other end.
	reader, writer, err := os.Pipe()
	if err != nil {
		result.err = err
		return result
	}
	defer reader.Close()
	cmd.Stdout, cmd.Stderr = writer, writer

	err = cmd.Start()
	writer.Close()
	if err != nil {
		result.err = err
		result.stopped = ctx.Err() != nil
		return result
	}
	if !runningCommands.add(cmd) {
		_ = cmd.Wait()
		result.stopped = true
		return result
	}
	defer runningCommands.remove(cmd)

	copied := make(chan struct{})
	go func() {
		defer close(copied)
		_, _ = io.Copy(result.output, reader)
	}()

	result.err = cmd.Wait()
	// Read now: the timeout may still pass while the output is collected below.
	if result.err != nil && runCtx.Err() != nil {
		result.stopped = ctx.Err() != nil
		result.timedOut = !result.stopped
	}

	holdsOutput := false
	select {
	case <-copied:
	case <-time.After(commandKillGrace):
		holdsOutput = true
	}
	if interrupted := result.stopped || result.timedOut; interrupted || holdsOutput {
		_ = proc.KillLeftovers(cmd)
		result.leftover = holdsOutput && !interrupted
	}
	if holdsOutput {
		// Unblocks the copy even if a process escaped the kill.
		reader.Close()
		<-copied
	}
	result.output.close()
	return result
}

// commandSet tracks the commands that are running right now.
type commandSet struct {
	mu     sync.Mutex
	cmds   map[*exec.Cmd]struct{}
	closed bool
}

var runningCommands commandSet

// add registers cmd as running and returns false if Late is exiting, in which
// case cmd has been killed.
func (s *commandSet) add(cmd *exec.Cmd) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		_ = proc.Kill(cmd)
		return false
	}
	if s.cmds == nil {
		s.cmds = make(map[*exec.Cmd]struct{})
	}
	s.cmds[cmd] = struct{}{}
	return true
}

func (s *commandSet) remove(cmd *exec.Cmd) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.cmds, cmd)
}

// CleanupCommands kills the commands that are still running and deletes the
// saved outputs. Call it when Late exits: commands run in their own session, so
// nothing else would end them.
func CleanupCommands() {
	runningCommands.mu.Lock()
	runningCommands.closed = true
	for cmd := range runningCommands.cmds {
		_ = proc.Kill(cmd)
	}
	runningCommands.mu.Unlock()
	removeOutputDir()
}
