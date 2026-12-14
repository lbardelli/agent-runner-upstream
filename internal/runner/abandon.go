package runner

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/codagent/agent-runner/internal/audit"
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
// cannot be marked abandoned, the close is undone, nothing else is written and
// the run lock stays held until the process exits, so the run can still be
// resumed.
func recordAbandoned(rs *runState) error {
	if err := runlock.CloseHeld(rs.sessionDir); err != nil {
		return fmt.Errorf("close run: %w", err)
	}
	if err := updateState(rs.sessionDir, func(state *model.RunState) {
		state.Abandoned = true
	}); err != nil {
		err = fmt.Errorf("mark state abandoned: %w", err)
		if reopenErr := os.Remove(filepath.Join(rs.sessionDir, runlock.ClosedMarkerName)); reopenErr != nil {
			return errors.Join(err, fmt.Errorf("undo close: %w", reopenErr))
		}
		return err
	}
	finalizeRun(rs, ResultAbandoned)
	return runEndRecorded(rs.sessionDir)
}

// ErrRunEndNotRecorded reports an abandoned run whose top-level run_end is
// missing from audit.log. The run is otherwise abandoned; RepairAbandonedRunEnd,
// which `agent-runner close` runs, adds the missing event.
var ErrRunEndNotRecorded = errors.New("run_end is missing from audit.log")

// runEndRecorded reads audit.log back and reports ErrRunEndNotRecorded unless
// its latest top-level lifecycle has a run_end.
func runEndRecorded(sessionDir string) error {
	f, err := os.Open(filepath.Join(sessionDir, "audit.log")) // #nosec G304 -- path is the run's own audit log
	if err != nil {
		return fmt.Errorf("%w: %w", ErrRunEndNotRecorded, err)
	}
	defer func() { _ = f.Close() }()
	ended, err := audit.LatestRunEnded(f)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrRunEndNotRecorded, err)
	}
	if !ended {
		return ErrRunEndNotRecorded
	}
	return nil
}

// RepairAbandonedRunEnd appends the abandoned run_end that an abandoned run's
// audit.log is missing. It reports whether it added one: a run that was not
// abandoned, or whose run_end is recorded, is left alone.
func RepairAbandonedRunEnd(sessionDir string) (bool, error) {
	state, err := stateio.ReadState(filepath.Join(sessionDir, "state.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !state.Abandoned || runEndRecorded(sessionDir) == nil {
		return false, nil
	}
	logger, err := audit.NewLogger(filepath.Join(sessionDir, "audit.log"))
	if err != nil {
		return false, err
	}
	data := map[string]any{"outcome": string(ResultAbandoned), "completed": false, "repaired": true}
	logger.Emit(audit.Event{Timestamp: time.Now().UTC().Format(time.RFC3339Nano), Type: audit.EventRunEnd, Data: data})
	logger.Close()
	if err := runEndRecorded(sessionDir); err != nil {
		return false, err
	}
	return true, nil
}
