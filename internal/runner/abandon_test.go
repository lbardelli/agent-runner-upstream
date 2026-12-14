package runner

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codagent/agent-runner/internal/audit"
	"github.com/codagent/agent-runner/internal/exec"
	"github.com/codagent/agent-runner/internal/metrics"
	"github.com/codagent/agent-runner/internal/model"
	"github.com/codagent/agent-runner/internal/runlock"
	"github.com/codagent/agent-runner/internal/stateio"
)

// hookRunner runs shell steps through onShell, recording each command.
type hookRunner struct {
	mockRunner
	onShell func(cmd string)
}

func (r *hookRunner) RunShell(cmd string, capture bool, workdir string) (exec.ProcessResult, error) {
	if r.onShell != nil {
		r.onShell(cmd)
	}
	return r.mockRunner.RunShell(cmd, capture, workdir)
}

func prepareAbandonRun(t *testing.T, runner exec.ProcessRunner, hook PostFinalizationHook, commands ...string) *RunHandle {
	t.Helper()
	steps := make([]model.Step, 0, len(commands))
	for i, cmd := range commands {
		steps = append(steps, shellStep("s"+string(rune('1'+i)), cmd))
	}
	handle, err := PrepareRun(&model.Workflow{Name: "cancel", Steps: steps}, nil, &Options{
		SessionDir:           t.TempDir(),
		ProcessRunner:        runner,
		GlobExpander:         &mockGlob{},
		Log:                  &DiscardLogger{},
		PostFinalizationHook: hook,
	})
	if err != nil {
		t.Fatalf("PrepareRun: %v", err)
	}
	return handle
}

// topLevelRunEnds returns the data of every top-level run_end in audit.log.
func topLevelRunEnds(t *testing.T, sessionDir string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(sessionDir, "audit.log"))
	if err != nil {
		t.Fatal(err)
	}
	var ends []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		fields := strings.SplitN(line, " ", 3)
		if len(fields) != 3 || fields[1] != "run_end" {
			continue
		}
		var event map[string]any
		if err := json.Unmarshal([]byte(fields[2]), &event); err != nil {
			t.Fatalf("run_end data %q: %v", fields[2], err)
		}
		ends = append(ends, event)
	}
	return ends
}

func readRunState(t *testing.T, sessionDir string) model.RunState {
	t.Helper()
	state, err := stateio.ReadState(filepath.Join(sessionDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	return state
}

// assertAbandoned checks the single abandoned outcome: closed run, abandoned
// state, one top-level run_end emitted through the execution pipeline, a
// closed metrics session, and a released lock.
func assertAbandoned(t *testing.T, sessionDir string) {
	t.Helper()
	state := readRunState(t, sessionDir)
	if !state.Abandoned || state.Completed {
		t.Fatalf("state abandoned=%v completed=%v, want abandoned and not completed", state.Abandoned, state.Completed)
	}
	ends := topLevelRunEnds(t, sessionDir)
	if len(ends) != 1 {
		t.Fatalf("top-level run_end events = %v, want exactly one", ends)
	}
	if ends[0]["outcome"] != "abandoned" || ends[0]["completed"] != false {
		t.Fatalf("run_end = %v, want outcome abandoned and completed false", ends[0])
	}
	if id, _ := ends[0]["execution_session_id"].(string); id == "" {
		t.Fatalf("run_end = %v, want the execution session identity", ends[0])
	}
	var artifact metrics.Artifact
	data, err := os.ReadFile(filepath.Join(sessionDir, metrics.FileName))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &artifact); err != nil {
		t.Fatal(err)
	}
	if n := len(artifact.Sessions); n == 0 || artifact.Sessions[n-1].Status != metrics.SessionClosed || artifact.Sessions[n-1].Outcome != "abandoned" {
		t.Fatalf("run-metrics sessions = %+v, want the last one closed as abandoned", artifact.Sessions)
	}
	if closed, err := runlock.IsClosed(sessionDir); err != nil || !closed {
		t.Fatalf("closed=%v err=%v, want the run closed", closed, err)
	}
	if status := runlock.Check(sessionDir); status != runlock.LockNone {
		t.Fatalf("lock status = %v, want the run lock released", status)
	}
	if err := RefuseClosedResume(filepath.Join(sessionDir, "state.json")); !errors.Is(err, ErrRunClosed) {
		t.Fatalf("RefuseClosedResume() = %v, want ErrRunClosed for an abandoned run", err)
	}
}

// A cancel claimed mid-step is recorded where the runner is held, as the
// live-run coordinator's park hook does. That no later step runs is the
// coordinator's guarantee, covered by its own tests and the PTY test.
func TestCanceledRunRecordsOneAbandonedOutcomeWhereRunnerIsHeld(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	unpark := make(chan struct{})
	var handle *RunHandle
	runner := &hookRunner{onShell: func(cmd string) {
		if cmd != "first" {
			return
		}
		close(started)
		<-release
		// Held, as the coordinator parks the runner after a cancel, until
		// the test ends.
		handle.RecordAbandoned()
		<-unpark
	}}
	handle = prepareAbandonRun(t, runner, nil, "first", "second")
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		ExecuteFromHandle(handle, nil)
	}()
	// Registered after the session directory, so it runs before its removal.
	t.Cleanup(func() {
		close(unpark)
		<-finished
	})

	<-started
	if !handle.RequestAbandon() {
		t.Fatal("RequestAbandon() = false for a run still executing its steps")
	}
	close(release)
	select {
	case <-handle.Abandoned():
	case <-time.After(5 * time.Second):
		t.Fatal("the abandoned outcome was never recorded")
	}
	if err := handle.AbandonErr(); err != nil {
		t.Fatalf("AbandonErr() = %v", err)
	}

	assertAbandoned(t, handle.SessionDir)
}

// boundaryRunner holds the runner at step boundaries once stopped, as the
// live run's process runner does after a cancel: there it records the
// abandoned outcome, then blocks until the test ends.
type boundaryRunner struct {
	hookRunner
	handle  *RunHandle
	stopped atomic.Bool
	unpark  chan struct{}
}

func (r *boundaryRunner) BeforeStep() {
	if r.stopped.Load() {
		r.handle.RecordAbandoned()
		<-r.unpark
	}
}

// A cancel confirmed between steps holds the runner before the next step in
// any scope: a later step, even one its skip_if skips, is neither evaluated
// nor recorded.
func TestCancelRecordsNoLaterStep(t *testing.T) {
	for _, scope := range []string{"top-level", "group", "loop", "sub-workflow"} {
		t.Run(scope, func(t *testing.T) {
			maxIterations := 1
			steps := []model.Step{
				shellStep("first", "first"),
				{ID: "later-step", Command: "echo later", SkipIf: "previous_success"},
			}
			switch scope {
			case "group":
				steps = []model.Step{{ID: "group", Steps: steps}}
			case "loop":
				steps = []model.Step{{ID: "loop", Loop: &model.Loop{Max: &maxIterations}, Steps: steps}}
			case "sub-workflow":
				source := "name: child\nsteps:\n  - id: first\n    command: first\n  - id: later-step\n    command: echo later\n    skip_if: previous_success\n"
				steps = []model.Step{{ID: "child", Workflow: writeWorkflowFile(t, t.TempDir(), "child-v1.0.yaml", source)}}
			}
			w := model.Workflow{Name: "cancel", Steps: steps}
			w.ApplyDefaults()
			runner := &boundaryRunner{unpark: make(chan struct{})}
			runner.onShell = func(cmd string) {
				if cmd == "first" {
					runner.handle.RequestAbandon()
					runner.stopped.Store(true)
				}
			}
			handle, err := PrepareRun(&w, nil, &Options{
				SessionDir: t.TempDir(), ProcessRunner: runner, GlobExpander: &mockGlob{}, Log: &DiscardLogger{},
			})
			if err != nil {
				t.Fatalf("PrepareRun: %v", err)
			}
			runner.handle = handle
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				ExecuteFromHandle(handle, nil)
			}()
			// Registered after the session directory, so it runs before its removal.
			t.Cleanup(func() {
				close(runner.unpark)
				<-finished
			})

			select {
			case <-handle.Abandoned():
			case <-time.After(5 * time.Second):
				t.Fatal("the abandoned outcome was never recorded")
			}
			if err := handle.AbandonErr(); err != nil {
				t.Fatalf("AbandonErr() = %v", err)
			}
			data, err := os.ReadFile(filepath.Join(handle.SessionDir, "audit.log"))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(data), "later-step") {
				t.Fatalf("audit.log records the step after the cancel:\n%s", data)
			}
			assertAbandoned(t, handle.SessionDir)
		})
	}
}

// A run canceled just as its last step finishes, before the runner could be
// held, still ends with the single abandoned outcome.
func TestRunCanceledBeforeItFinishesEndsAbandoned(t *testing.T) {
	var handle *RunHandle
	runner := &hookRunner{onShell: func(string) {
		if !handle.RequestAbandon() {
			t.Error("RequestAbandon() = false before the run began recording its outcome")
		}
	}}
	handle = prepareAbandonRun(t, runner, nil, "only")

	if result := ExecuteFromHandle(handle, nil); result != ResultAbandoned {
		t.Fatalf("ExecuteFromHandle() = %q, want abandoned", result)
	}

	select {
	case <-handle.Abandoned():
	default:
		t.Fatal("Abandoned() not closed after the run returned")
	}
	if err := handle.AbandonErr(); err != nil {
		t.Fatalf("AbandonErr() = %v", err)
	}
	assertAbandoned(t, handle.SessionDir)
}

// A cancel confirmed after the run has written its own run_end, while it
// still holds the lock, is refused: the run keeps its own single outcome.
func TestCancelAfterRunBeganRecordingItsOutcomeKeepsIt(t *testing.T) {
	var handle *RunHandle
	refused := false
	hook := func(PostFinalizationSummary) error {
		refused = !handle.RequestAbandon()
		handle.RecordAbandoned()
		return nil
	}
	handle = prepareAbandonRun(t, &mockRunner{}, hook, "only")

	if result := ExecuteFromHandle(handle, nil); result != ResultSuccess {
		t.Fatalf("ExecuteFromHandle() = %q, want success", result)
	}

	if !refused {
		t.Fatal("RequestAbandon() = true after the run began recording its own outcome")
	}
	state := readRunState(t, handle.SessionDir)
	if !state.Completed || state.Abandoned {
		t.Fatalf("state completed=%v abandoned=%v, want the run's own completed outcome", state.Completed, state.Abandoned)
	}
	ends := topLevelRunEnds(t, handle.SessionDir)
	if len(ends) != 1 || ends[0]["outcome"] != string(ResultSuccess) {
		t.Fatalf("top-level run_end events = %v, want one success", ends)
	}
	if closed, err := runlock.IsClosed(handle.SessionDir); err != nil || closed {
		t.Fatalf("closed=%v err=%v, want the finished run left open", closed, err)
	}
}

// When the run cannot be closed, nothing else is recorded and the lock stays
// held until the process exits, so the run can still be resumed.
func TestAbandonWritesNothingWhenRunCannotBeClosed(t *testing.T) {
	var handle *RunHandle
	runner := &hookRunner{onShell: func(string) {
		handle.RequestAbandon()
		runlock.Delete(handle.SessionDir) // this process no longer holds the lock
		handle.RecordAbandoned()
	}}
	handle = prepareAbandonRun(t, runner, nil, "only")
	ExecuteFromHandle(handle, nil)

	if err := handle.AbandonErr(); err == nil {
		t.Fatal("AbandonErr() = nil, want the refused close reported")
	}
	if state := readRunState(t, handle.SessionDir); state.Abandoned || state.Completed {
		t.Fatalf("state abandoned=%v completed=%v, want neither", state.Abandoned, state.Completed)
	}
	if ends := topLevelRunEnds(t, handle.SessionDir); len(ends) != 0 {
		t.Fatalf("top-level run_end events = %v, want none", ends)
	}
	if closed, err := runlock.IsClosed(handle.SessionDir); err != nil || closed {
		t.Fatalf("closed=%v err=%v, want the run left open", closed, err)
	}
}

// When the run's state cannot be marked abandoned after it was closed, the
// close is undone and nothing else is recorded: the run stays resumable
// instead of being refused on resume while the run list offers it.
func TestAbandonUndoesCloseWhenStateCannotBeMarked(t *testing.T) {
	var handle *RunHandle
	runner := &hookRunner{onShell: func(string) {
		handle.RequestAbandon()
		if err := os.WriteFile(filepath.Join(handle.SessionDir, "state.json"), []byte("not json"), 0o600); err != nil {
			t.Fatal(err)
		}
		handle.RecordAbandoned()
	}}
	handle = prepareAbandonRun(t, runner, nil, "only")
	ExecuteFromHandle(handle, nil)

	if err := handle.AbandonErr(); err == nil {
		t.Fatal("AbandonErr() = nil, want the failed state update reported")
	}
	if ends := topLevelRunEnds(t, handle.SessionDir); len(ends) != 0 {
		t.Fatalf("top-level run_end events = %v, want none", ends)
	}
	if closed, err := runlock.IsClosed(handle.SessionDir); err != nil || closed {
		t.Fatalf("closed=%v err=%v, want the close undone", closed, err)
	}
	if err := RefuseClosedResume(filepath.Join(handle.SessionDir, "state.json")); err != nil {
		t.Fatalf("RefuseClosedResume() = %v, want the run still resumable", err)
	}
}

// When run-metrics.json cannot be published, the cancel does not report
// success: the abandoning session was never recorded closed there.
func TestAbandonReportsUnpublishedMetrics(t *testing.T) {
	var handle *RunHandle
	runner := &hookRunner{onShell: func(string) {
		handle.RequestAbandon()
		// A directory in the artifact's place makes every publication fail.
		metricsPath := filepath.Join(handle.SessionDir, metrics.FileName)
		if err := os.RemoveAll(metricsPath); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(metricsPath, "blocked"), 0o700); err != nil {
			t.Fatal(err)
		}
	}}
	handle = prepareAbandonRun(t, runner, nil, "only")
	if result := ExecuteFromHandle(handle, nil); result != ResultAbandoned {
		t.Fatalf("ExecuteFromHandle() = %q, want abandoned", result)
	}
	err := handle.AbandonErr()
	if !errors.Is(err, ErrMetricsNotRecorded) || errors.Is(err, ErrRunEndNotRecorded) {
		t.Fatalf("AbandonErr() = %v, want only ErrMetricsNotRecorded", err)
	}
	if state := readRunState(t, handle.SessionDir); !state.Abandoned {
		t.Fatal("state not abandoned: the run itself is abandoned")
	}
	if ends := topLevelRunEnds(t, handle.SessionDir); len(ends) != 1 || ends[0]["outcome"] != "abandoned" {
		t.Fatalf("top-level run_end events = %v, want one abandoned", ends)
	}
}

// A run whose state cannot be read gives the repair no way to tell whether it
// was abandoned: it reports that and changes nothing.
func TestRepairReportsUnreadableStateAsUnknown(t *testing.T) {
	sessionDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(sessionDir, "state.json"), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	repaired, err := repairUnderClose(t, sessionDir)
	if repaired || !errors.Is(err, ErrAbandonUnknown) {
		t.Fatalf("repair = %v, %v, want ErrAbandonUnknown without a repair", repaired, err)
	}
	if _, err := os.Stat(filepath.Join(sessionDir, "audit.log")); !os.IsNotExist(err) {
		t.Fatalf("audit.log stat = %v, want none written", err)
	}
}

// repairUnderClose runs RepairAbandonedRunEnd under the run lock, as
// `agent-runner close` does.
func repairUnderClose(t *testing.T, sessionDir string) (repaired bool, err error) {
	t.Helper()
	if closeErr := runlock.Close(sessionDir, func() error {
		repaired, err = RepairAbandonedRunEnd(sessionDir)
		return nil
	}); closeErr != nil {
		t.Fatalf("runlock.Close: %v", closeErr)
	}
	return repaired, err
}

// abandonWithLostAudit cancels a one-step run whose audit.log is moved away
// mid-run, so nothing the runner writes from then on reaches audit.log.
// Before the abandoned outcome is recorded, replace (when not nil) writes a
// new audit.log in its place. It returns the handle and the abandoning
// execution session.
func abandonWithLostAudit(t *testing.T, replace []byte) (handle *RunHandle, sessionID string) {
	t.Helper()
	runner := &hookRunner{onShell: func(string) {
		handle.RequestAbandon()
		auditPath := filepath.Join(handle.SessionDir, "audit.log")
		if err := os.Rename(auditPath, auditPath+".moved"); err != nil {
			t.Fatal(err)
		}
		if replace != nil {
			if err := os.WriteFile(auditPath, replace, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}}
	handle = prepareAbandonRun(t, runner, nil, "only")
	if result := ExecuteFromHandle(handle, nil); result != ResultAbandoned {
		t.Fatalf("ExecuteFromHandle() = %q, want abandoned", result)
	}
	if err := handle.AbandonErr(); !errors.Is(err, ErrRunEndNotRecorded) {
		t.Fatalf("AbandonErr() = %v, want ErrRunEndNotRecorded", err)
	}
	state := readRunState(t, handle.SessionDir)
	if !state.Abandoned || state.AbandonedExecutionSessionID == "" {
		t.Fatalf("state abandoned=%v session=%q, want abandoned with its execution session", state.Abandoned, state.AbandonedExecutionSessionID)
	}
	sessionID = state.AbandonedExecutionSessionID
	return handle, sessionID
}

// assertRepairedOnce checks that audit.log ends with exactly one abandoned
// run_end, for sessionID, and that a second repair changes nothing.
func assertRepairedOnce(t *testing.T, sessionDir, sessionID string) {
	t.Helper()
	var abandoned []map[string]any
	for _, end := range topLevelRunEnds(t, sessionDir) {
		if end["outcome"] == "abandoned" {
			abandoned = append(abandoned, end)
		}
	}
	if len(abandoned) != 1 || abandoned[0]["completed"] != false || abandoned[0]["execution_session_id"] != sessionID {
		t.Fatalf("abandoned run_end events = %v, want one for execution session %s", abandoned, sessionID)
	}
	before, err := os.ReadFile(filepath.Join(sessionDir, "audit.log"))
	if err != nil {
		t.Fatal(err)
	}
	if repaired, err := repairUnderClose(t, sessionDir); err != nil || repaired {
		t.Fatalf("second repair = %v, %v, want nothing to repair", repaired, err)
	}
	after, _ := os.ReadFile(filepath.Join(sessionDir, "audit.log"))
	if !bytes.Equal(before, after) {
		t.Fatalf("second repair changed audit.log:\n%s\nwant:\n%s", after, before)
	}
}

// A run that was already closed stays closed when its state cannot be marked
// abandoned: only a close the cancel made itself is undone.
func TestAbandonKeepsAnEarlierCloseWhenStateCannotBeMarked(t *testing.T) {
	var handle *RunHandle
	runner := &hookRunner{onShell: func(string) {
		handle.RequestAbandon()
		if err := os.WriteFile(filepath.Join(handle.SessionDir, runlock.ClosedMarkerName), []byte("closed by hand\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(handle.SessionDir, "state.json"), []byte("not json"), 0o600); err != nil {
			t.Fatal(err)
		}
		handle.RecordAbandoned()
	}}
	handle = prepareAbandonRun(t, runner, nil, "only")
	ExecuteFromHandle(handle, nil)

	if err := handle.AbandonErr(); err == nil {
		t.Fatal("AbandonErr() = nil, want the failed state update reported")
	}
	if closed, err := runlock.IsClosed(handle.SessionDir); err != nil || !closed {
		t.Fatalf("closed=%v err=%v, want the earlier close kept", closed, err)
	}
}

// When the abandoned run_end cannot be written to audit.log, the cancel
// reports it instead of succeeding, and the repair that close performs adds the
// missing event once, for the execution session that abandoned the run.
func TestAbandonReportsUnwrittenRunEndAndRepairAddsIt(t *testing.T) {
	handle, sessionID := abandonWithLostAudit(t, nil)
	if repaired, err := repairUnderClose(t, handle.SessionDir); err != nil || !repaired {
		t.Fatalf("repair = %v, %v, want the run_end added", repaired, err)
	}
	assertRepairedOnce(t, handle.SessionDir, sessionID)
}

// A run_end of an earlier execution does not stand for the abandoned one,
// even when the abandoning execution's run_start never reached audit.log.
func TestAbandonIgnoresAnEarlierExecutionsRunEnd(t *testing.T) {
	earlier := []byte("2026-07-25T00:00:00Z run_start {\"execution_session_id\":\"earlier\"}\n" +
		"2026-07-25T00:00:01Z run_end {\"outcome\":\"failed\",\"execution_session_id\":\"earlier\"}\n")
	handle, sessionID := abandonWithLostAudit(t, earlier)
	if repaired, err := repairUnderClose(t, handle.SessionDir); err != nil || !repaired {
		t.Fatalf("repair = %v, %v, want the run_end added", repaired, err)
	}
	assertRepairedOnce(t, handle.SessionDir, sessionID)
}

// A torn final record, left by a partial write, is dropped before the
// repaired run_end is appended, so the log parses and a retry adds nothing.
func TestRepairDropsATornFinalRecord(t *testing.T) {
	complete := "2026-07-25T00:00:00Z run_start {}\n"
	handle, sessionID := abandonWithLostAudit(t, []byte(complete+"2026-07-25T00:00:01Z run_end {\"outc"))
	if repaired, err := repairUnderClose(t, handle.SessionDir); err != nil || !repaired {
		t.Fatalf("repair = %v, %v, want the run_end added", repaired, err)
	}
	data, err := os.ReadFile(filepath.Join(handle.SessionDir, "audit.log"))
	if err != nil {
		t.Fatal(err)
	}
	if _, torn, err := audit.TopLevelRunEnds(data); err != nil || torn != 0 || !strings.HasPrefix(string(data), complete) || strings.Contains(string(data), `{"outc`+"\n") {
		t.Fatalf("audit.log = %q (torn=%d err=%v), want the torn record replaced by the repaired run_end", data, torn, err)
	}
	assertRepairedOnce(t, handle.SessionDir, sessionID)
}

// When a line before the end of audit.log does not parse, the repair cannot
// tell what the log records: it reports that and leaves the log unchanged,
// however often it is retried.
func TestRepairLeavesACorruptLogUnchanged(t *testing.T) {
	corrupt := []byte("2026-07-25T00:00:00Z run_start {\n2026-07-25T00:00:01Z step_start {}\n")
	handle, _ := abandonWithLostAudit(t, corrupt)
	for range 2 {
		if repaired, err := repairUnderClose(t, handle.SessionDir); err == nil || repaired {
			t.Fatalf("repair = %v, %v, want an error for the corrupt log", repaired, err)
		}
		data, _ := os.ReadFile(filepath.Join(handle.SessionDir, "audit.log"))
		if !bytes.Equal(data, corrupt) {
			t.Fatalf("audit.log = %q, want it unchanged", data)
		}
	}
}

// The repair checks and appends only under the run lock, so it cannot race
// another repair into a second run_end.
func TestRepairRefusesWithoutTheRunLock(t *testing.T) {
	handle, _ := abandonWithLostAudit(t, nil)
	if repaired, err := RepairAbandonedRunEnd(handle.SessionDir); err == nil || repaired {
		t.Fatalf("RepairAbandonedRunEnd() = %v, %v, want a refusal without the run lock", repaired, err)
	}
	if _, err := os.Stat(filepath.Join(handle.SessionDir, "audit.log")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("audit.log stat = %v, want no audit.log written", err)
	}
}

// A run that was not abandoned, or whose run_end is already recorded, is left
// alone by the repair.
func TestRepairAbandonedRunEndLeavesOtherRunsAlone(t *testing.T) {
	handle := prepareAbandonRun(t, &mockRunner{}, nil, "only")
	if result := ExecuteFromHandle(handle, nil); result != ResultSuccess {
		t.Fatalf("ExecuteFromHandle() = %q, want success", result)
	}
	before, err := os.ReadFile(filepath.Join(handle.SessionDir, "audit.log"))
	if err != nil {
		t.Fatal(err)
	}
	if repaired, err := repairUnderClose(t, handle.SessionDir); err != nil || repaired {
		t.Fatalf("repair = %v, %v, want nothing to repair", repaired, err)
	}
	after, _ := os.ReadFile(filepath.Join(handle.SessionDir, "audit.log"))
	if !bytes.Equal(before, after) {
		t.Fatal("repair changed the audit log of a run that was not abandoned")
	}
}
