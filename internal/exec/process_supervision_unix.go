//go:build darwin || linux

package exec

import (
	"context"
	"errors"
	"fmt"
	"os"
	stdexec "os/exec"
	"sync"
	"syscall"
	"time"
)

// AgentGroupSupervisor owns the termination of one invocation's process group,
// so cancellation and reaping share a single SIGTERM and grace deadline.
type AgentGroupSupervisor struct {
	command *stdexec.Cmd
	grace   time.Duration

	mu           sync.Mutex
	termDeadline time.Time // zero until the group has been sent SIGTERM
}

// ConfigureAgentCommand gives one invocation its own process group and makes
// context cancellation signal that group instead of only the direct child. The
// returned supervisor is nil when process-group supervision is off.
func ConfigureAgentCommand(command *stdexec.Cmd, supervision AgentProcessSupervision) *AgentGroupSupervisor {
	if command == nil || !supervision.ProcessGroup {
		return nil
	}
	ConfigureProcessGroup(command)
	supervisor := &AgentGroupSupervisor{command: command, grace: terminationGrace(supervision)}
	command.WaitDelay = supervisor.grace
	command.Cancel = supervisor.cancel
	return supervisor
}

// ConfigureProcessGroup starts command in a process group of its own, whose
// ID is the started process's PID, so TerminateProcessGroup can stop the
// command together with every descendant that stays in the group.
func ConfigureProcessGroup(command *stdexec.Cmd) {
	if command.SysProcAttr == nil {
		command.SysProcAttr = &syscall.SysProcAttr{}
	}
	command.SysProcAttr.Setpgid = true
}

// TerminateProcessGroup stops a process group started by
// ConfigureProcessGroup the way a canceled agent invocation's group is
// reaped: SIGTERM, then SIGKILL once the default termination grace has
// passed. It returns once the group is gone, or ErrAgentGroupSurvived when the
// group outlives the bounded wait after SIGKILL.
func TerminateProcessGroup(processGroupID int) error {
	if errors.Is(signalProcess(-processGroupID, syscall.SIGTERM), syscall.ESRCH) {
		return nil
	}
	return forceGroupGone(processGroupID, time.Now().Add(terminationGrace(AgentProcessSupervision{})))
}

func (s *AgentGroupSupervisor) cancel() error {
	if s.command.Process == nil {
		return os.ErrProcessDone
	}
	processGroupID := s.command.Process.Pid
	err := signalProcess(-processGroupID, syscall.SIGTERM)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	if err == nil {
		s.mu.Lock()
		s.termDeadline = time.Now().Add(s.grace)
		s.mu.Unlock()
	}
	return err
}

// signalProcess is a test seam: a group that survives SIGKILL cannot be staged.
var signalProcess = syscall.Kill

// ReapCanceled blocks until a canceled invocation's process group is gone. The
// direct child can exit while descendants are still running, so it terminates
// the group unless cancellation already did, waits out the grace period that
// SIGTERM started, and then forces it. A group that outlives the bounded wait
// after SIGKILL is reported. Cancellation only sends SIGTERM: escalation lives
// here alone, because only reaping knows whether the group is gone, and a
// process-group ID may be reused once it is. Call it after the command has been
// waited on; it does nothing unless the context was canceled or Cancel sent the
// group SIGTERM, which can happen with a live context after ErrWaitDelay.
func (s *AgentGroupSupervisor) ReapCanceled(ctx context.Context) error {
	if s == nil || s.command.Process == nil {
		return nil
	}
	processGroupID := s.command.Process.Pid
	s.mu.Lock()
	termDeadline := s.termDeadline
	s.mu.Unlock()
	if termDeadline.IsZero() {
		if ctx.Err() == nil {
			return nil
		}
		if errors.Is(signalProcess(-processGroupID, syscall.SIGTERM), syscall.ESRCH) {
			return nil
		}
		termDeadline = time.Now().Add(s.grace)
	}
	return forceGroupGone(processGroupID, termDeadline)
}

// forceGroupGone waits until termDeadline for a group that was sent SIGTERM to
// exit, then sends SIGKILL and waits a bounded time for it to be gone.
func forceGroupGone(processGroupID int, termDeadline time.Time) error {
	if processGroupGoneBy(processGroupID, termDeadline) {
		return nil
	}
	if errors.Is(signalProcess(-processGroupID, syscall.SIGKILL), syscall.ESRCH) {
		return nil
	}
	if processGroupGoneBy(processGroupID, time.Now().Add(time.Second)) {
		return nil
	}
	return fmt.Errorf("%w: process group %d", ErrAgentGroupSurvived, processGroupID)
}

func processGroupGoneBy(processGroupID int, deadline time.Time) bool {
	for {
		if errors.Is(signalProcess(-processGroupID, 0), syscall.ESRCH) {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func terminationGrace(supervision AgentProcessSupervision) time.Duration {
	if supervision.TerminationGrace > 0 {
		return supervision.TerminationGrace
	}
	return 3 * time.Second
}
