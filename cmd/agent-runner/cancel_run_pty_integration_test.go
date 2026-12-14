//go:build darwin || linux

package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	gopty "github.com/creack/pty"

	"github.com/codagent/agent-runner/internal/metrics"
	"github.com/codagent/agent-runner/internal/runlock"
	"github.com/codagent/agent-runner/internal/stateio"
)

// The script starts a child that ignores SIGTERM, so only the forced
// process-group cleanup can stop it, then waits for it.
const cancelScript = `#!/bin/sh
(trap '' TERM; exec sleep 60) &
echo $! > "$CANCEL_PID_DIR/child.pid"
echo $$ > "$CANCEL_PID_DIR/script.pid.tmp"
mv "$CANCEL_PID_DIR/script.pid.tmp" "$CANCEL_PID_DIR/script.pid"
wait
`

const cancelWorkflow = `name: cancel-script
description: runs a script with a child process
steps:
  - id: work
    script: work.sh
  - id: after
    command: touch after-step-ran
`

// Setup is not completed, so a return to the run list through first-run
// setup would show provider discovery instead of the list.
const cancelSettings = `theme: dark
splash:
  dismissed: "2026-01-01T00:00:00Z"
`

// Canceling a live run from the run view stops the running script and its
// child, starts no later step, records one abandoned outcome, and reopens the
// run list without first-run setup.
func TestLiveRunCancelStopsScriptAndReturnsToRunList(t *testing.T) {
	buildDir := t.TempDir()
	runnerBin := filepath.Join(buildDir, "agent-runner")
	buildAgentRunner(t, findRepoRoot(t), runnerBin)

	project, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	pidDir := t.TempDir()
	workflowDir := filepath.Join(project, ".agent-runner", "workflows")
	writeShutdownFixture(t, filepath.Join(workflowDir, "cancel-script-v1.0.yaml"), cancelWorkflow, 0o600)
	writeShutdownFixture(t, filepath.Join(workflowDir, "work.sh"), cancelScript, 0o755)
	writeShutdownFixture(t, filepath.Join(home, ".agent-runner", "settings.yaml"), cancelSettings, 0o600)

	cmd := exec.Command(runnerBin, "cancel-script")
	cmd.Dir = project
	cmd.Env = smokeCommandEnv(os.Environ(),
		"HOME="+home,
		"TERM=xterm-256color",
		"CANCEL_PID_DIR="+pidDir,
		"AGENT_RUNNER_NO_TUI=",
		returnToRunListEnv+"=",
	)
	ptmx, err := gopty.StartWithSize(cmd, &gopty.Winsize{Rows: 40, Cols: 120})
	if err != nil {
		t.Fatalf("start runner: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = ptmx.Close()
		_ = cmd.Wait()
	})
	output := make(chan string, 64)
	go scanPTYText(ptmx, output)

	scriptPID := readCancelPID(t, filepath.Join(pidDir, "script.pid"))
	childPID := readCancelPID(t, filepath.Join(pidDir, "child.pid"))
	t.Cleanup(func() {
		_ = syscall.Kill(-scriptPID, syscall.SIGKILL)
		_ = syscall.Kill(childPID, syscall.SIGKILL)
	})
	waitForPTYText(t, output, "cancel run", 30*time.Second)

	if _, err := ptmx.WriteString("x"); err != nil {
		t.Fatal(err)
	}
	waitForPTYText(t, output, "Cancel the run?", 10*time.Second)
	if _, err := ptmx.WriteString("y"); err != nil {
		t.Fatal(err)
	}
	waitForPTYText(t, output, "All runs for", 30*time.Second)

	for name, pid := range map[string]int{"script": scriptPID, "child": childPID} {
		if !cancelProcessGone(pid) {
			t.Fatalf("%s process %d survived the cancel", name, pid)
		}
	}
	if _, err := os.Stat(filepath.Join(project, "after-step-ran")); !os.IsNotExist(err) {
		t.Fatal("the step after the canceled one ran")
	}
	assertCanceledRunRecorded(t, home)
}

func readCancelPID(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if data, err := os.ReadFile(path); err == nil {
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil {
				t.Fatalf("parse %s: %v", path, err)
			}
			return pid
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", path)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// cancelProcessGone polls briefly: a killed process can stay visible as a
// zombie until its new parent reaps it.
func cancelProcessGone(pid int) bool {
	deadline := time.Now().Add(2 * time.Second)
	for {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// assertCanceledRunRecorded checks the run's single abandoned outcome: closed,
// abandoned state, one top-level run_end with the execution session identity,
// a closed metrics session, and no lock.
func assertCanceledRunRecorded(t *testing.T, home string) {
	t.Helper()
	runs, err := filepath.Glob(filepath.Join(home, ".agent-runner", "projects", "*", "runs", "cancel-script-*"))
	if err != nil || len(runs) != 1 {
		t.Fatalf("run directories = %v, %v; want one", runs, err)
	}
	sessionDir := runs[0]
	state, err := stateio.ReadState(filepath.Join(sessionDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !state.Abandoned || state.Completed {
		t.Fatalf("state abandoned=%v completed=%v, want abandoned only", state.Abandoned, state.Completed)
	}
	data, err := os.ReadFile(filepath.Join(sessionDir, "audit.log"))
	if err != nil {
		t.Fatal(err)
	}
	var ends []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		fields := strings.SplitN(line, " ", 3)
		if len(fields) == 3 && fields[1] == "run_end" {
			var event map[string]any
			if err := json.Unmarshal([]byte(fields[2]), &event); err != nil {
				t.Fatal(err)
			}
			ends = append(ends, event)
		}
	}
	if len(ends) != 1 || ends[0]["outcome"] != "abandoned" || ends[0]["execution_session_id"] == nil {
		t.Fatalf("top-level run_end events = %v, want one abandoned with an execution session", ends)
	}
	var artifact metrics.Artifact
	metricsData, err := os.ReadFile(filepath.Join(sessionDir, metrics.FileName))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(metricsData, &artifact); err != nil {
		t.Fatal(err)
	}
	if n := len(artifact.Sessions); n == 0 || artifact.Sessions[n-1].Status != metrics.SessionClosed {
		t.Fatalf("run-metrics sessions = %+v, want the last one closed", artifact.Sessions)
	}
	if closed, err := runlock.IsClosed(sessionDir); err != nil || !closed {
		t.Fatalf("closed=%v err=%v, want the run closed", closed, err)
	}
	if status := runlock.Check(sessionDir); status != runlock.LockNone {
		t.Fatalf("lock status = %v, want released", status)
	}
}
