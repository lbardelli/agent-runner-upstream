package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/codagent/agent-runner/internal/audit"
	"github.com/codagent/agent-runner/internal/model"
	"github.com/codagent/agent-runner/internal/runlock"
	"github.com/codagent/agent-runner/internal/runner"
	"github.com/codagent/agent-runner/internal/stateio"
	"github.com/codagent/agent-runner/internal/textfmt"
)

func TestCloseCommand(t *testing.T) {
	// Same isolation as the metrics recover test: an isolated project under the
	// real home, removed on cleanup.
	project := t.TempDir()
	t.Chdir(project)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	projectDir := filepath.Join(home, ".agent-runner", "projects", audit.EncodePath(project))
	t.Cleanup(func() { _ = os.RemoveAll(projectDir) })
	newRun := func(id string) string {
		dir := filepath.Join(projectDir, "runs", id)
		state := model.RunState{RunID: id, WorkflowName: "missing-workflow", CurrentStep: model.CurrentStep{Nested: &model.NestedStepState{StepID: "step"}}}
		if err := stateio.WriteState(&state, dir); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	t.Run("closes an interrupted run", func(t *testing.T) {
		dir := newRun("close-interrupted")
		if code := dispatchRunCommand([]string{"close", "close-interrupted"}, &commandFlags{}); code != 0 {
			t.Fatalf("close exit = %d", code)
		}
		if closed, err := runlock.IsClosed(dir); err != nil || !closed {
			t.Fatalf("closed=%v err=%v", closed, err)
		}
		origStderr := os.Stderr
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		os.Stderr = w
		code := handleResume("close-interrupted")
		_ = w.Close()
		os.Stderr = origStderr
		out, _ := io.ReadAll(r)
		if code == 0 || !strings.Contains(string(out), "run is closed and cannot be resumed: close-interrupted") {
			t.Fatalf("--resume of a closed run: exit=%d stderr=%q", code, out)
		}
	})
	t.Run("audit-completed closed run is not refused", func(t *testing.T) {
		dir := newRun("close-audit-completed")
		auditLog := "2026-07-25T00:00:00Z run_end {\"outcome\":\"success\"}\n"
		if err := os.WriteFile(filepath.Join(dir, "audit.log"), []byte(auditLog), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := runlock.Close(dir, nil); err != nil {
			t.Fatal(err)
		}
		origStderr := os.Stderr
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		os.Stderr = w
		_ = handleResume("close-audit-completed")
		_ = w.Close()
		os.Stderr = origStderr
		out, _ := io.ReadAll(r)
		if strings.Contains(string(out), "run is closed") {
			t.Fatalf("completed closed run was refused instead of opening for inspection: %q", out)
		}
	})
	newAbandonedRun := func(id string) string {
		dir := newRun(id)
		state, err := stateio.ReadState(filepath.Join(dir, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		state.Abandoned = true
		state.AbandonedExecutionSessionID = "abandoning-session"
		if err := stateio.WriteState(&state, dir); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "audit.log"), []byte("2026-07-25T00:00:00Z run_start {\"execution_session_id\":\"abandoning-session\"}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	assertOneAbandonedRunEnd := func(t *testing.T, dir string) {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, "audit.log"))
		if err != nil {
			t.Fatal(err)
		}
		ends, torn, err := audit.TopLevelRunEnds(data)
		if err != nil || torn != 0 || len(ends) != 1 || ends[0]["outcome"] != "abandoned" || ends[0]["execution_session_id"] != "abandoning-session" {
			t.Fatalf("audit.log = %q, want one abandoned run_end for the abandoning session", data)
		}
	}
	t.Run("adds the missing run_end of an abandoned run", func(t *testing.T) {
		dir := newAbandonedRun("close-abandoned")
		for range 2 {
			if code := dispatchRunCommand([]string{"close", "close-abandoned"}, &commandFlags{}); code != 0 {
				t.Fatalf("close exit = %d", code)
			}
		}
		assertOneAbandonedRunEnd(t, dir)
	})
	t.Run("closes a run with unreadable state", func(t *testing.T) {
		dir := newRun("close-malformed")
		if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte("not json"), 0o600); err != nil {
			t.Fatal(err)
		}
		if code := dispatchRunCommand([]string{"close", "close-malformed"}, &commandFlags{}); code != 0 {
			t.Fatalf("close exit = %d, want 0: the run was closed", code)
		}
		if closed, err := runlock.IsClosed(dir); err != nil || !closed {
			t.Fatalf("closed=%v err=%v", closed, err)
		}
	})
	t.Run("the cancel's repair command reaches a custom session dir", func(t *testing.T) {
		// A run started with --session-dir, outside the project's runs.
		dir := filepath.Join(t.TempDir(), "custom run")
		state := model.RunState{RunID: "custom-run", WorkflowName: "missing-workflow", Abandoned: true, AbandonedExecutionSessionID: "abandoning-session"}
		if err := stateio.WriteState(&state, dir); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "audit.log"), []byte("2026-07-25T00:00:00Z run_start {\"execution_session_id\":\"abandoning-session\"}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var message bytes.Buffer
		reportAbandonFailure(&message, runner.ErrRunEndNotRecorded, dir)
		_, command, found := strings.Cut(message.String(), "Add the missing run_end with: ")
		quoted := textfmt.ShellQuote(dir)
		if !found || strings.TrimSpace(command) != "agent-runner close "+quoted {
			t.Fatalf("cancel message = %q, want the close command for %s", message.String(), quoted)
		}
		// The command, run as printed (its one argument unquoted), from the
		// project directory, which does not hold the run.
		if code := dispatchRunCommand([]string{"close", dir}, &commandFlags{}); code != 0 {
			t.Fatalf("close exit = %d", code)
		}
		assertOneAbandonedRunEnd(t, dir)
	})
	t.Run("refuses an active run", func(t *testing.T) {
		dir := newRun("close-active")
		before, _ := os.ReadFile(filepath.Join(dir, "state.json"))
		if pid, err := runlock.Acquire(dir); err != nil || pid != 0 {
			t.Fatalf("acquire: pid=%d err=%v", pid, err)
		}
		defer runlock.Delete(dir)
		if code := dispatchRunCommand([]string{"close", "close-active"}, &commandFlags{}); code == 0 {
			t.Fatal("close of an active run exited 0")
		}
		if closed, _ := runlock.IsClosed(dir); closed {
			t.Fatal("close wrote the marker on an active run")
		}
		after, _ := os.ReadFile(filepath.Join(dir, "state.json"))
		if !bytes.Equal(before, after) {
			t.Fatal("close changed the active run's state")
		}
	})
	t.Run("rejects missing run", func(t *testing.T) {
		if code := dispatchRunCommand([]string{"close", "no-such-run"}, &commandFlags{}); code == 0 {
			t.Fatal("close of a missing run exited 0")
		}
	})
}
