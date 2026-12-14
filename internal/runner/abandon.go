package runner

import (
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/codagent/agent-runner/internal/audit"
	"github.com/codagent/agent-runner/internal/model"
	"github.com/codagent/agent-runner/internal/runlock"
)

// ResultAbandoned is the run_end outcome of a run the user canceled.
const ResultAbandoned WorkflowResult = "abandoned"

// AbandonRun marks a run that this process is executing, and has already
// stopped, as abandoned: it closes the run so it never resumes, sets
// Abandoned in state.json, appends a top-level run_end event with the
// abandoned outcome to audit.log, and releases the run lock. It refuses,
// leaving the run unchanged, when this process does not hold the run lock,
// for example because the workflow already finished.
func AbandonRun(sessionDir string) error {
	if err := runlock.CloseHeld(sessionDir); err != nil {
		return fmt.Errorf("close run: %w", err)
	}
	defer runlock.Delete(sessionDir)

	stateErr := updateState(sessionDir, func(state *model.RunState) {
		state.Abandoned = true
	})
	if stateErr != nil {
		stateErr = fmt.Errorf("mark state abandoned: %w", stateErr)
	}
	logger, auditErr := audit.NewLogger(filepath.Join(sessionDir, "audit.log"))
	if auditErr != nil {
		return errors.Join(stateErr, fmt.Errorf("record run_end: %w", auditErr))
	}
	logger.Emit(audit.Event{
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		Type:      audit.EventRunEnd,
		Data: map[string]any{
			"outcome":   string(ResultAbandoned),
			"completed": false,
		},
	})
	logger.Close()
	return stateErr
}
