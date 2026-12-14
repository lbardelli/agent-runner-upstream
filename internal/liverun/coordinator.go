package liverun

import (
	"errors"
	"fmt"
	"sync"

	tea "github.com/charmbracelet/bubbletea"

	iexec "github.com/codagent/agent-runner/internal/exec"
	"github.com/codagent/agent-runner/internal/model"
)

// terminalProgram is the subset of *tea.Program used by Coordinator. Exists
// so tests can supply a mock instead of a real bubbletea program.
type terminalProgram interface {
	ReleaseTerminal() error
	RestoreTerminal() error
	Send(msg tea.Msg)
}

// Coordinator holds the shared terminal-program handle and session directory
// used by the live-run machinery. The runner goroutine calls its methods to
// send progress messages to the TUI. All methods are safe to call from any
// goroutine.
type Coordinator struct {
	program    terminalProgram
	sessionDir string

	mu                 sync.Mutex
	suspended          bool // terminal has been released
	pendingResume      bool // interactive step finished; restore deferred
	altScreenRequested bool // ShowTUIMsg has been sent at least once
	terminalErr        error

	// Quit and cancel handling (see quit.go): supervised agent invocations
	// that StopForQuit or StopForCancel may cancel, shell commands and scripts
	// that only StopForCancel stops, whether the user has quit or canceled,
	// and the channel that parks the runner goroutine afterwards. halt is
	// never closed in production: the process exits or is replaced.
	agents       map[*activeAgent]struct{}
	subprocesses map[*activeSubprocess]struct{}
	quitting     bool
	halt         chan struct{}
	// stopped is closed by StopForQuit and StopForCancel, so a runner waiting
	// on a UI step reply parks instead of waiting for a TUI that has exited.
	stopped  chan struct{}
	stopOnce sync.Once
	// onPark, set by StopForCancel, runs once where the workflow runner
	// first parks; parked is closed after it has run.
	onPark   func()
	parkOnce sync.Once
	parked   chan struct{}
	// parks counts the goroutines parked so far, the workflow runner's or not.
	parks int
}

// NewCoordinator creates a Coordinator for a live workflow run.
func NewCoordinator(program terminalProgram, sessionDir string) *Coordinator {
	return &Coordinator{
		program:      program,
		sessionDir:   sessionDir,
		agents:       map[*activeAgent]struct{}{},
		subprocesses: map[*activeSubprocess]struct{}{},
		halt:         make(chan struct{}),
		stopped:      make(chan struct{}),
		parked:       make(chan struct{}),
	}
}

// BeforeInteractive releases the terminal for an interactive agent step.
// Idempotent: a second call while already suspended is a no-op, which
// eliminates the restore-then-release flicker between consecutive
// interactive steps.
func (c *Coordinator) BeforeInteractive() error {
	c.holdIfQuitting(false)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.suspended {
		c.pendingResume = false
		return nil
	}
	if err := c.program.ReleaseTerminal(); err != nil {
		return fmt.Errorf("release terminal: %w", err)
	}
	c.suspended = true
	c.send(SuspendedMsg{})
	return nil
}

// AfterInteractive marks that an interactive step has finished. The terminal
// is NOT restored here — that decision is deferred to PrepareForStep or
// NotifyDone so we can avoid the flicker when the next step is also
// interactive.
func (c *Coordinator) AfterInteractive() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pendingResume = true
	return nil
}

// PrepareForStep is called before each leaf step begins. It decides whether
// to restore the terminal based on whether the upcoming step is interactive.
func (c *Coordinator) PrepareForStep(interactive bool) {
	c.holdIfQuitting(false)
	c.mu.Lock()
	defer c.mu.Unlock()
	if interactive {
		if c.pendingResume {
			c.pendingResume = false
		}
		return
	}
	// Non-interactive step: restore if we were suspended.
	if c.pendingResume {
		if err := c.program.RestoreTerminal(); err != nil {
			c.terminalErr = errors.Join(c.terminalErr, fmt.Errorf("restore terminal: %w", err))
		}
		c.suspended = false
		c.pendingResume = false
		c.send(ResumedMsg{})
	}
	if !c.altScreenRequested {
		c.altScreenRequested = true
		c.send(ShowTUIMsg{})
	}
}

// NotifyDone signals the TUI that the runner goroutine has finished. If the
// terminal is still suspended (e.g. the last step was interactive), it is
// restored so the TUI can show results.
func (c *Coordinator) NotifyDone(result string, err error) error {
	c.mu.Lock()
	err = errors.Join(err, c.terminalErr)
	if c.suspended || c.pendingResume {
		if restoreErr := c.program.RestoreTerminal(); restoreErr != nil {
			err = errors.Join(err, fmt.Errorf("restore terminal: %w", restoreErr))
		}
		c.suspended = false
		c.pendingResume = false
		c.send(ResumedMsg{})
	}
	if !c.altScreenRequested {
		c.altScreenRequested = true
		c.send(ShowTUIMsg{})
	}
	c.mu.Unlock()
	c.send(ExecDoneMsg{Result: result, Err: err})
	return err
}

// NotifyStepChange signals the TUI that a new step has become active.
func (c *Coordinator) NotifyStepChange(auditPrefix string) {
	c.send(StepStateMsg{ActiveStepPrefix: auditPrefix})
}

// HandleUIStep renders a UI step through the live-run TUI and waits for the
// selected outcome.
func (c *Coordinator) HandleUIStep(req *model.UIStepRequest) (model.UIStepResult, error) {
	if req == nil {
		return model.UIStepResult{}, fmt.Errorf("ui step request is nil")
	}
	reply := make(chan model.UIStepResult, 1)
	c.send(&UIRequestMsg{Request: *req, Reply: reply})
	select {
	case result := <-reply:
		return result, nil
	case <-c.stopped:
		// The TUI has exited and will never reply.
		c.park(false)
		return model.UIStepResult{}, ErrQuitRequested
	}
}

// send delivers msg to the TUI program. p.Send is non-blocking (channel with
// a large buffer), so this call is safe from a runner goroutine.
// Silently drops the message if program is nil (used in tests).
func (c *Coordinator) send(msg tea.Msg) {
	if c.program != nil {
		c.program.Send(msg)
	}
}

// TUIProcessRunner wraps a base exec.ProcessRunner and tees all subprocess
// output through the TUI (via OutputChunkMsg) and to per-step output files.
// For non-captured steps the ProcessResult.Stdout/Stderr still populate from
// the in-process buffer so the Go-level contract is unchanged.
func (c *Coordinator) TUIProcessRunner(base iexec.ProcessRunner) iexec.ProcessRunner {
	return &tuiProcessRunner{base: base, coord: c}
}
