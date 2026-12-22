//go:build unix

package tool

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"late/internal/common"
)

func shortKillGrace(t *testing.T) {
	t.Helper()
	old := commandKillGrace
	commandKillGrace = 300 * time.Millisecond
	t.Cleanup(func() { commandKillGrace = old })
}

func runScript(ctx context.Context, timeout time.Duration, script string) commandResult {
	return runCommand(ctx, timeout, func(ctx context.Context) *exec.Cmd {
		return exec.CommandContext(ctx, "sh", "-c", script)
	})
}

// requireDead fails the test if the process whose PID is in output is alive.
func requireDead(t *testing.T, output string) {
	t.Helper()
	pid, err := strconv.Atoi(strings.TrimSpace(output))
	if err != nil {
		t.Fatalf("expected a PID, got %q", output)
	}
	for range 100 {
		if syscall.Kill(pid, 0) != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("process %d is still running", pid)
}

func TestRunCommand_TimeoutKillsChildren(t *testing.T) {
	shortKillGrace(t)
	start := time.Now()
	run := runScript(context.Background(), time.Second, "sleep 60 & echo $!; wait")
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("returned after %v", elapsed)
	}
	if !run.timedOut || run.stopped {
		t.Fatalf("timedOut=%v stopped=%v, want only timedOut", run.timedOut, run.stopped)
	}
	requireDead(t, run.output.text())
}

func TestRunCommand_KillsWhatIgnoresTermination(t *testing.T) {
	shortKillGrace(t)
	start := time.Now()
	run := runScript(context.Background(), time.Second, "trap '' TERM; echo $$; while :; do sleep 0.1; done")
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("returned after %v", elapsed)
	}
	if !run.timedOut {
		t.Fatal("expected a timeout")
	}
	requireDead(t, run.output.text())
}

func TestRunCommand_StopIsNotATimeout(t *testing.T) {
	shortKillGrace(t)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(500*time.Millisecond, cancel)
	run := runScript(ctx, time.Minute, "sleep 60 & echo $!; wait")
	if !run.stopped || run.timedOut {
		t.Fatalf("timedOut=%v stopped=%v, want only stopped", run.timedOut, run.stopped)
	}
	requireDead(t, run.output.text())
}

func TestRunCommand_LeftoverProcessIsKilled(t *testing.T) {
	shortKillGrace(t)
	start := time.Now()
	run := runScript(context.Background(), time.Minute, "sleep 60 & echo $!")
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("returned after %v", elapsed)
	}
	if run.err != nil || !run.leftover {
		t.Fatalf("err=%v leftover=%v, want success with a leftover", run.err, run.leftover)
	}
	if !strings.HasPrefix(run.withNotes("x"), leftoverNote) {
		t.Fatal("the model is not told about the killed process")
	}
	requireDead(t, run.output.text())
}

func TestRunCommand_HasNoTerminal(t *testing.T) {
	if run := runScript(context.Background(), time.Minute, ": < /dev/tty"); run.err == nil {
		t.Fatal("the command could open the terminal")
	}
}

func TestCommandTimeout(t *testing.T) {
	for in, want := range map[string]time.Duration{
		`{}`:                  defaultCommandTimeout,
		`{"timeout":null}`:    defaultCommandTimeout,
		`{"timeout":0}`:       defaultCommandTimeout,
		`{"timeout":-5}`:      defaultCommandTimeout,
		`{"timeout":300}`:     300 * time.Second,
		`{"timeout":"300"}`:   300 * time.Second,
		`{"timeout":0.5}`:     time.Second,
		`{"timeout":9999999}`: maxCommandTimeout,
	} {
		var params struct {
			Timeout commandTimeout `json:"timeout"`
		}
		if err := json.Unmarshal([]byte(in), &params); err != nil {
			t.Errorf("%s: %v", in, err)
		} else if got := params.Timeout.duration(); got != want {
			t.Errorf("%s = %v, want %v", in, got, want)
		}
	}

	var timeout commandTimeout
	if err := json.Unmarshal([]byte(`"soon"`), &timeout); err == nil {
		t.Error("expected an error for a timeout that is not a number")
	}
}

func TestToolParametersWithTimeoutAreValidJSON(t *testing.T) {
	for name, params := range map[string]json.RawMessage{
		"bash":     ShellTool{}.Parameters(),
		"external": ExternalBinaryTool{}.Parameters(),
		"script":   ScriptTool{}.Parameters(),
	} {
		var schema struct {
			Properties map[string]any `json:"properties"`
		}
		if err := json.Unmarshal(params, &schema); err != nil {
			t.Errorf("%s: %v", name, err)
		} else if schema.Properties["timeout"] == nil {
			t.Errorf("%s has no timeout parameter", name)
		}
	}
}

func TestBashTool_TimeoutKeepsOutputAndAdvice(t *testing.T) {
	shortKillGrace(t)
	// A coder is told to abort on errors, which must not happen here.
	ctx := context.WithValue(approvedContext(), common.OrchestratorIDKey, "coder-subagent-0")
	out, err := ShellTool{HasWriteTools: true}.Execute(ctx, json.RawMessage(`{"command":"echo partial; sleep 60","timeout":1}`))
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	for _, want := range []string{"Command timed out after 1s and was killed.", "higher `timeout`", "partial"} {
		if !strings.Contains(out, want) {
			t.Errorf("output %q does not contain %q", out, want)
		}
	}
	if strings.Contains(out, "SYSTEM DIRECTIVE") {
		t.Errorf("a timeout must not tell the agent to abort: %q", out)
	}
}

func TestBashTool_BinaryOutputKeepsExitCode(t *testing.T) {
	out, err := ShellTool{}.Execute(approvedContext(), json.RawMessage(`{"command":"printf 'a\\0b'; exit 3"}`))
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if !strings.HasPrefix(out, "Command failed with exit code 3\n"+binaryOutputText) {
		t.Errorf("unexpected output %q", out)
	}
}

func TestScriptAndExternalToolsTimeOut(t *testing.T) {
	shortKillGrace(t)
	script := filepath.Join(t.TempDir(), "slow.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho partial\nsleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, tool := range map[string]common.Tool{
		"script":   ScriptTool{SkillName: "s", ScriptName: "slow.sh", ScriptPath: script},
		"external": NewExternalBinaryTool("slow", script, ""),
	} {
		out, err := tool.Execute(context.Background(), json.RawMessage(`{"timeout":1}`))
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if !strings.HasPrefix(out, timedOutPrefix) || !strings.Contains(out, "partial") {
			t.Errorf("%s: unexpected output %q", name, out)
		}
	}
}

func TestRunCommand_AfterCleanupIsKilledAndStopped(t *testing.T) {
	CleanupCommands()
	t.Cleanup(func() {
		runningCommands.mu.Lock()
		runningCommands.closed = false
		runningCommands.mu.Unlock()
	})

	start := time.Now()
	res := runScript(context.Background(), 5*time.Second, "sleep 60")
	if !res.stopped {
		t.Fatalf("stopped = false, want true (err = %v)", res.err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("runScript took %v after CleanupCommands, expected immediate kill", elapsed)
	}
}

// A caller can observe a failed command even when the model gets it as text.
func TestCommandToolsMarkFailure(t *testing.T) {
	dir := t.TempDir()
	script := func(name, body string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for name, tc := range map[string]struct {
		body   string
		failed bool
	}{
		"success":  {"exit 0", false},
		"exit":     {"exit 3", true},
		"time out": {"sleep 30", true},
	} {
		path := script(strings.ReplaceAll(name, " ", ""), tc.body)
		for kind, tool := range map[string]common.Tool{
			"external": NewExternalBinaryTool("x", path, ""),
			"script":   ScriptTool{SkillName: "s", ScriptName: "x", ScriptPath: path},
		} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				t.Parallel()
				var failed bool
				_, err := tool.Execute(WithFailureFlag(t.Context(), &failed), json.RawMessage(`{"timeout":1}`))
				if (failed || err != nil) != tc.failed {
					t.Errorf("failed = %t, err = %v, want failure %t", failed, err, tc.failed)
				}
			})
		}
	}
}
