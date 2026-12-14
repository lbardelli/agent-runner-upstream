package liverun

import (
	"context"
	"errors"
	"os/exec"
	"sync"
	"time"

	iexec "github.com/codagent/agent-runner/internal/exec"
)

// ErrQuitRequested is the cancellation cause for agent invocations stopped
// because the user quit or canceled the live run.
var ErrQuitRequested = errors.New("live-run quit requested")

// QuitResult reports what StopForQuit or StopForCancel did.
type QuitResult struct {
	// Canceled is the number of running processes that were asked to stop:
	// supervised agent invocations, plus shell commands and scripts on cancel.
	Canceled int
	// TimedOut is true when at least one stopped process had not been cleaned
	// up before the timeout, or its process group may still be running.
	TimedOut bool
}

// activeAgent tracks one supervised agent invocation that StopForQuit can
// cancel. done is closed once the process group has been cleaned up;
// groupGone, valid after done is closed, reports whether that cleanup left no
// member of the group running. worker is true for an agent started through an
// agent call, which runs on a goroutine other than the workflow runner's.
type activeAgent struct {
	cancel    context.CancelCauseFunc
	done      chan struct{}
	groupGone bool
	worker    bool
}

// activeSubprocess tracks one shell command or script, running in a process
// group of its own, that StopForCancel stops. done is closed once stop has
// finished; groupGone, valid after done is closed, reports whether the group
// is gone.
type activeSubprocess struct {
	processGroupID int
	once           sync.Once
	done           chan struct{}
	groupGone      bool
}

// stop terminates the subprocess's group: SIGTERM, then SIGKILL after the
// termination grace. Safe to call more than once.
func (s *activeSubprocess) stop() {
	s.once.Do(func() {
		s.groupGone = iexec.TerminateProcessGroup(s.processGroupID) == nil
		close(s.done)
	})
}

// pendingStop is one stopped process StopForQuit or StopForCancel waits on.
type pendingStop struct {
	done      <-chan struct{}
	groupGone *bool
}

// StopForQuit stops the run on behalf of a user who quit the live-run TUI.
// It cancels every running supervised agent invocation and waits, up to
// timeout, for their process groups to be cleaned up. A shell command or
// script keeps running. From the moment it is called, the runner goroutine is
// held before any later step or process launch, and neither a canceled
// invocation nor a shell command or script that finishes afterwards returns
// to the runner. The run's persisted state therefore stays exactly as it was
// mid-step, so the run is resumable. The caller is expected to exit the
// process afterwards.
func (c *Coordinator) StopForQuit(timeout time.Duration) QuitResult {
	return c.stop(timeout, false, nil)
}

// StopForCancel stops the run on behalf of a user who canceled it. It holds
// the runner as StopForQuit does, and stops every running supervised agent
// invocation and every shell command or script process group, waiting up to
// timeout for them to be gone. onPark runs once, where the workflow runner
// first parks from then on, before it blocks: the caller records the run's
// abandoned outcome there, once the runner can no longer record anything
// else. An agent-call worker parking first does not run it.
func (c *Coordinator) StopForCancel(timeout time.Duration, onPark func()) QuitResult {
	return c.stop(timeout, true, onPark)
}

func (c *Coordinator) stop(timeout time.Duration, cancelRun bool, onPark func()) QuitResult {
	c.mu.Lock()
	c.quitting = true
	if cancelRun {
		c.onPark = onPark
	}
	agents := make([]*activeAgent, 0, len(c.agents))
	for agent := range c.agents {
		agents = append(agents, agent)
	}
	var subprocesses []*activeSubprocess
	if cancelRun {
		for sub := range c.subprocesses {
			subprocesses = append(subprocesses, sub)
		}
	}
	c.mu.Unlock()
	c.stopOnce.Do(func() { close(c.stopped) })

	pending := make([]pendingStop, 0, len(agents)+len(subprocesses))
	for _, agent := range agents {
		agent.cancel(ErrQuitRequested)
		pending = append(pending, pendingStop{done: agent.done, groupGone: &agent.groupGone})
	}
	for _, sub := range subprocesses {
		go sub.stop()
		pending = append(pending, pendingStop{done: sub.done, groupGone: &sub.groupGone})
	}
	result := QuitResult{Canceled: len(pending)}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for _, p := range pending {
		select {
		case <-p.done:
			if !*p.groupGone {
				result.TimedOut = true
			}
		case <-deadline.C:
			result.TimedOut = true
			return result
		}
	}
	return result
}

// isQuitting reports whether StopForQuit or StopForCancel has been called.
func (c *Coordinator) isQuitting() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.quitting
}

// holdIfQuitting parks the calling goroutine once the user has quit or
// canceled, so no later step or process starts and no result is recorded.
// worker is true on an agent-call worker's goroutine, false on the workflow
// runner's.
func (c *Coordinator) holdIfQuitting(worker bool) {
	if c.isQuitting() {
		c.park(worker)
	}
}

// park blocks the calling goroutine for good. The workflow runner's first
// park runs the cancel's onPark hook first, if any; an agent-call worker's
// park never does, since the workflow runner may still be unwinding. The
// process exits or is replaced shortly after.
func (c *Coordinator) park(worker bool) {
	if !worker {
		c.parkOnce.Do(func() {
			c.mu.Lock()
			onPark := c.onPark
			c.mu.Unlock()
			if onPark != nil {
				onPark()
			}
			close(c.parked)
		})
	}
	c.mu.Lock()
	c.parks++
	c.mu.Unlock()
	<-c.halt
}

// beginAgent registers a supervised agent invocation so StopForQuit can
// cancel it. It parks instead when the user has already quit.
func (c *Coordinator) beginAgent(parent context.Context) (context.Context, *activeAgent) {
	ctx, cancel := context.WithCancelCause(parent)
	agent := &activeAgent{cancel: cancel, done: make(chan struct{}), worker: iexec.IsAgentCallWorker(parent)}
	c.mu.Lock()
	if c.quitting {
		c.mu.Unlock()
		cancel(ErrQuitRequested)
		c.park(agent.worker)
		return ctx, agent
	}
	c.agents[agent] = struct{}{}
	count := len(c.agents)
	c.mu.Unlock()
	c.send(ActiveAgentsMsg{Count: count})
	return ctx, agent
}

// endAgent unregisters an invocation after its process has been waited on.
// The quit decision is read in the same critical section that unregisters
// the invocation, so StopForQuit either sees it registered and waits for its
// cleanup, or never sees it. When quitting, it runs cleanupGroup, signals
// cleanup and parks so the canceled step never reports back to the runner.
func (c *Coordinator) endAgent(agent *activeAgent, cleanupGroup func() bool) {
	c.mu.Lock()
	delete(c.agents, agent)
	count := len(c.agents)
	quitting := c.quitting
	c.mu.Unlock()
	if quitting {
		agent.groupGone = cleanupGroup()
		close(agent.done)
		c.park(agent.worker)
		return
	}
	close(agent.done)
	c.send(ActiveAgentsMsg{Count: count})
}

// runSubprocess runs a shell command or script in a process group of its own
// and waits for it, so StopForCancel can stop the command with every
// descendant that stays in its group. A quit leaves it running. The launch
// and the stop decision are serialized: once StopForQuit or StopForCancel has
// been called, the command is never started and the caller parks instead.
func (c *Coordinator) runSubprocess(cmd *exec.Cmd) error {
	iexec.ConfigureProcessGroup(cmd)
	sub := &activeSubprocess{done: make(chan struct{})}
	c.mu.Lock()
	if c.quitting {
		c.mu.Unlock()
		c.park(false)
		return ErrQuitRequested
	}
	if err := cmd.Start(); err != nil {
		c.mu.Unlock()
		return err
	}
	sub.processGroupID = cmd.Process.Pid
	c.subprocesses[sub] = struct{}{}
	c.mu.Unlock()

	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	var err error
	select {
	case err = <-waited:
	case <-sub.done:
		// A cancel stopped the command's process group. A process that left
		// the group can still hold the output pipes open, so Wait may never
		// return; the canceled step's result is never recorded, so park now.
	}
	c.mu.Lock()
	delete(c.subprocesses, sub)
	c.mu.Unlock()
	select {
	case <-sub.done:
		c.park(false)
		return ErrQuitRequested
	default:
	}
	return err
}
