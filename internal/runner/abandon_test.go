package runner

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/codagent/agent-runner/internal/model"
	"github.com/codagent/agent-runner/internal/runlock"
	"github.com/codagent/agent-runner/internal/stateio"
)

func writeAbandonFixture(t *testing.T) (sessionDir, firstAuditLine string) {
	t.Helper()
	sessionDir = t.TempDir()
	state := model.RunState{
		WorkflowFile: filepath.Join(t.TempDir(), "missing.yaml"),
		WorkflowName: "work",
		CurrentStep:  model.CurrentStep{Nested: &model.NestedStepState{StepID: "step"}},
	}
	if err := stateio.WriteState(&state, sessionDir); err != nil {
		t.Fatal(err)
	}
	firstAuditLine = `2026-12-14T10:00:00Z run_start {"workflow_name":"work"}`
	if err := os.WriteFile(filepath.Join(sessionDir, "audit.log"), []byte(firstAuditLine+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return sessionDir, firstAuditLine
}

func readAuditLines(t *testing.T, sessionDir string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(sessionDir, "audit.log"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func TestAbandonRunMarksStateAuditAndClosesRun(t *testing.T) {
	sessionDir, firstAuditLine := writeAbandonFixture(t)
	if pid, err := runlock.Acquire(sessionDir); err != nil || pid != 0 {
		t.Fatalf("Acquire: pid=%d err=%v", pid, err)
	}
	t.Cleanup(func() { runlock.Delete(sessionDir) })

	if err := AbandonRun(sessionDir); err != nil {
		t.Fatalf("AbandonRun() error = %v", err)
	}

	statePath := filepath.Join(sessionDir, "state.json")
	state, err := stateio.ReadState(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !state.Abandoned || state.Completed {
		t.Fatalf("state abandoned=%v completed=%v, want abandoned and not completed", state.Abandoned, state.Completed)
	}
	if state.CurrentStep.Nested == nil || state.CurrentStep.Nested.StepID != "step" {
		t.Fatalf("AbandonRun lost the recorded current step: %+v", state.CurrentStep)
	}

	lines := readAuditLines(t, sessionDir)
	if len(lines) != 2 || lines[0] != firstAuditLine {
		t.Fatalf("audit.log lines = %q, want the original event followed by run_end", lines)
	}
	fields := strings.SplitN(lines[1], " ", 3)
	if len(fields) != 3 || fields[1] != "run_end" {
		t.Fatalf("last audit line = %q, want a top-level run_end", lines[1])
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(fields[2]), &data); err != nil {
		t.Fatalf("run_end data %q: %v", fields[2], err)
	}
	if data["outcome"] != "abandoned" || data["completed"] != false {
		t.Fatalf("run_end data = %v, want outcome abandoned and completed false", data)
	}

	if closed, err := runlock.IsClosed(sessionDir); err != nil || !closed {
		t.Fatalf("closed=%v err=%v, want the run closed", closed, err)
	}
	if status := runlock.Check(sessionDir); status != runlock.LockNone {
		t.Fatalf("lock status = %v, want the run lock released", status)
	}
	if err := RefuseClosedResume(statePath); !errors.Is(err, ErrRunClosed) {
		t.Fatalf("RefuseClosedResume() = %v, want ErrRunClosed for an abandoned run", err)
	}
}

func TestAbandonRunRefusesRunThisProcessDoesNotHold(t *testing.T) {
	sessionDir, firstAuditLine := writeAbandonFixture(t)

	if err := AbandonRun(sessionDir); err == nil {
		t.Fatal("AbandonRun() error = nil, want a refusal without the run lock")
	}

	state, err := stateio.ReadState(filepath.Join(sessionDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if state.Abandoned {
		t.Fatal("AbandonRun marked state abandoned without the run lock")
	}
	if lines := readAuditLines(t, sessionDir); len(lines) != 1 || lines[0] != firstAuditLine {
		t.Fatalf("audit.log lines = %q, want it unchanged", lines)
	}
	if closed, err := runlock.IsClosed(sessionDir); err != nil || closed {
		t.Fatalf("closed=%v err=%v, want the run left open", closed, err)
	}
}
