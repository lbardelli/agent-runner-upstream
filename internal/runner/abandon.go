package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/codagent/agent-runner/internal/audit"
	"github.com/codagent/agent-runner/internal/metrics"
	"github.com/codagent/agent-runner/internal/model"
	"github.com/codagent/agent-runner/internal/runlock"
	"github.com/codagent/agent-runner/internal/stateio"
)

// ResultAbandoned is the run_end outcome of a run the user canceled.
const ResultAbandoned WorkflowResult = "abandoned"

// outcomeGate decides the single terminal outcome of a run that the user may
// cancel while it also finishes on its own: whichever claims it first wins.
// The zero value is ready to use.
type outcomeGate struct {
	mu        sync.Mutex
	finishing bool // the runner began recording the outcome of its steps
	abandon   bool // the user canceled the run first
	recording bool // RecordAbandoned has started
	recorded  chan struct{}
	err       error
}

// recordedLocked returns the channel closed once the abandoned outcome is
// recorded, creating it on first use. The caller holds mu.
func (g *outcomeGate) recordedLocked() chan struct{} {
	if g.recorded == nil {
		g.recorded = make(chan struct{})
	}
	return g.recorded
}

// claimFinish claims the run for the outcome of its own steps. It reports
// false when the user canceled the run first.
func (g *outcomeGate) claimFinish() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.abandon {
		return false
	}
	g.finishing = true
	return true
}

// RequestAbandon claims the run for the user's cancel, so it ends abandoned
// whatever its remaining steps would do. It reports false, changing nothing,
// when the run has already begun recording its own outcome, which then
// stands. Once it reports true, the outcome is recorded by RecordAbandoned.
func (h *RunHandle) RequestAbandon() bool {
	g := &h.gate
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.finishing {
		return false
	}
	g.abandon = true
	g.recordedLocked()
	return true
}

// RecordAbandoned records the abandoned outcome of a run RequestAbandon
// claimed: while this process still holds the run lock, it closes the run so
// it never resumes, sets abandoned in state.json, emits the top-level run_end
// with the abandoned outcome through the run's audit and metrics pipeline,
// and releases the lock. Call it only where the runner can no longer record
// anything else, such as the live-run coordinator's park hook; the runner
// calls it itself when it reaches the end of a run that was canceled. Only
// the first call records; any other call, or one without a claimed cancel,
// does nothing.
func (h *RunHandle) RecordAbandoned() {
	g := &h.gate
	g.mu.Lock()
	if !g.abandon || g.recording {
		g.mu.Unlock()
		return
	}
	g.recording = true
	g.mu.Unlock()

	err := recordAbandoned(h.rs)

	g.mu.Lock()
	g.err = err
	close(g.recordedLocked())
	g.mu.Unlock()
}

// Abandoned returns a channel closed once RecordAbandoned has recorded the
// outcome of a run RequestAbandon claimed. Call it after RequestAbandon.
func (h *RunHandle) Abandoned() <-chan struct{} {
	g := &h.gate
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.recordedLocked()
}

// AbandonErr reports why the abandoned outcome could not be fully recorded.
// It is valid once Abandoned is closed.
func (h *RunHandle) AbandonErr() error {
	g := &h.gate
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.err
}

// recordAbandoned closes the run, marks its state abandoned and finalizes it
// with the abandoned outcome. When the run cannot be closed, or its state
// cannot be marked abandoned, a close this call made is undone, nothing else
// is written and the run lock stays held until the process exits, so the run
// can still be resumed.
func recordAbandoned(rs *runState) error {
	created, err := runlock.CloseHeld(rs.sessionDir)
	if err != nil {
		return fmt.Errorf("close run: %w", err)
	}
	sessionID := rs.ctx.ExecutionSessionID
	if err := updateState(rs.sessionDir, func(state *model.RunState) {
		state.Abandoned = true
		state.AbandonedExecutionSessionID = sessionID
	}); err != nil {
		err = fmt.Errorf("mark state abandoned: %w", err)
		if !created {
			return err
		}
		if reopenErr := os.Remove(filepath.Join(rs.sessionDir, runlock.ClosedMarkerName)); reopenErr != nil {
			return errors.Join(err, fmt.Errorf("undo close: %w", reopenErr))
		}
		return err
	}
	finalizeRun(rs, ResultAbandoned)
	var auditErr error
	recorded, _, _, err := abandonedRunEndRecorded(rs.sessionDir, sessionID)
	if err != nil {
		auditErr = fmt.Errorf("%w: %w", ErrRunEndNotRecorded, err)
	} else if !recorded {
		auditErr = ErrRunEndNotRecorded
	}
	return errors.Join(auditErr, abandonedMetricsSessionClosed(rs.sessionDir, sessionID))
}

// ErrMetricsNotRecorded reports an abandoned run whose run-metrics.json does
// not record the abandoning execution session as closed. The run is otherwise
// abandoned.
var ErrMetricsNotRecorded = errors.New("run-metrics.json does not record the abandoned session as closed")

// abandonedMetricsSessionClosed reads run-metrics.json and reports
// ErrMetricsNotRecorded unless it records execution session sessionID closed
// with the abandoned outcome. An empty sessionID matches any session.
func abandonedMetricsSessionClosed(sessionDir, sessionID string) error {
	data, err := os.ReadFile(filepath.Join(sessionDir, metrics.FileName)) // #nosec G304 -- path is the run's own metrics artifact
	if err != nil {
		return fmt.Errorf("%w: %w", ErrMetricsNotRecorded, err)
	}
	var artifact metrics.Artifact
	if err := json.Unmarshal(data, &artifact); err != nil {
		return fmt.Errorf("%w: %w", ErrMetricsNotRecorded, err)
	}
	for _, session := range artifact.Sessions {
		if (sessionID == "" || session.ExecutionSessionID == sessionID) && session.Status == metrics.SessionClosed && session.Outcome == string(ResultAbandoned) {
			return nil
		}
	}
	return ErrMetricsNotRecorded
}

// ErrRunEndNotRecorded reports an abandoned run whose top-level run_end is
// missing from audit.log. The run is otherwise abandoned; RepairAbandonedRunEnd,
// which `agent-runner close` runs, adds the missing event.
var ErrRunEndNotRecorded = errors.New("abandoned run_end is missing from audit.log")

// abandonedRunEndRecorded reads audit.log and reports whether it records the
// top-level abandoned run_end of execution session sessionID. A state written
// before the session was recorded has an empty sessionID, which any abandoned
// run_end matches. It also returns the log and the length of its torn final
// record (see audit.TopLevelRunEnds). A missing log records nothing.
func abandonedRunEndRecorded(sessionDir, sessionID string) (recorded bool, log []byte, torn int, err error) {
	log, err = os.ReadFile(filepath.Join(sessionDir, "audit.log")) // #nosec G304 -- path is the run's own audit log
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil, 0, nil
	}
	if err != nil {
		return false, nil, 0, err
	}
	ends, torn, err := audit.TopLevelRunEnds(log)
	if err != nil {
		return false, nil, 0, err
	}
	for _, end := range ends {
		if end["outcome"] == string(ResultAbandoned) && (sessionID == "" || end["execution_session_id"] == sessionID) {
			return true, log, torn, nil
		}
	}
	return false, log, torn, nil
}

// ErrAbandonUnknown reports that RepairAbandonedRunEnd could not read the
// run's state to tell whether it was abandoned. It changed nothing.
var ErrAbandonUnknown = errors.New("cannot tell whether the run was abandoned")

// RepairAbandonedRunEnd appends the abandoned run_end that an abandoned run's
// audit.log is missing, for the execution session that abandoned it. It
// reports whether it added one: a run that was not abandoned, or whose
// abandoned run_end is recorded, is left alone. A torn final record, the
// remains of a partial write, is dropped first. When the log cannot be read
// or another line does not parse, the log is left unchanged. When the run's
// state cannot be read, it reports ErrAbandonUnknown and changes nothing. The
// caller must hold the run lock, as runlock.Close's whileHeld does.
func RepairAbandonedRunEnd(sessionDir string) (bool, error) {
	if _, err := runlock.ProveHeld(sessionDir); err != nil {
		return false, err
	}
	state, err := stateio.ReadState(filepath.Join(sessionDir, "state.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrAbandonUnknown, err)
	}
	if !state.Abandoned {
		return false, nil
	}
	sessionID := state.AbandonedExecutionSessionID
	recorded, log, torn, err := abandonedRunEndRecorded(sessionDir, sessionID)
	if err != nil {
		return false, fmt.Errorf("read audit.log: %w", err)
	}
	if recorded {
		return false, nil
	}
	auditPath := filepath.Join(sessionDir, "audit.log")
	if torn > 0 {
		if err := os.Truncate(auditPath, int64(len(log)-torn)); err != nil {
			return false, fmt.Errorf("drop torn audit record: %w", err)
		}
	}
	data := map[string]any{"outcome": string(ResultAbandoned), "completed": false, "repaired": true}
	if sessionID != "" {
		data["execution_session_id"] = sessionID
	}
	logger, err := audit.NewLogger(auditPath)
	if err != nil {
		return false, err
	}
	logger.Emit(audit.Event{Timestamp: time.Now().UTC().Format(time.RFC3339Nano), Type: audit.EventRunEnd, Data: data})
	logger.Close()
	if recorded, _, _, err := abandonedRunEndRecorded(sessionDir, sessionID); err != nil || !recorded {
		return false, errors.Join(ErrRunEndNotRecorded, err)
	}
	return true, nil
}
