//go:build darwin || linux

package liverun

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	iexec "github.com/codagent/agent-runner/internal/exec"
	"github.com/codagent/agent-runner/internal/model"
)

// releaseHalt unparks goroutines held by a quitting coordinator so tests do
// not leak them. Production never closes the halt channel: the process exits.
func releaseHalt(t *testing.T, c *Coordinator) {
	t.Helper()
	t.Cleanup(func() { close(c.halt) })
}

func readPID(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		data, err := os.ReadFile(path)
		if err == nil && strings.TrimSpace(string(data)) != "" {
			pid, parseErr := strconv.Atoi(strings.TrimSpace(string(data)))
			if parseErr != nil {
				t.Fatalf("parse pid: %v", parseErr)
			}
			return pid
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// processGone polls briefly: a killed process can stay visible as a zombie
// until its new parent reaps it.
func processGone(pid int) bool {
	deadline := time.Now().Add(time.Second)
	for {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStopForQuitCancelsSupervisedAgentAndReapsProcessGroup(t *testing.T) {
	program := &mockProgram{}
	coord := NewCoordinator(program, "")
	releaseHalt(t, coord)
	runner := coord.TUIProcessRunner(unusedRunner{})
	workdir := t.TempDir()

	returned := make(chan struct{})
	go func() {
		defer close(returned)
		_, _ = runner.RunAgent(&iexec.AgentProcessOptions{
			Context: context.Background(),
			Args: []string{"sh", "-c",
				`trap '' TERM; sh -c 'trap "" TERM; echo $$ > child.pid; while :; do sleep 1; done' & wait`},
			Workdir:     workdir,
			Supervision: iexec.AgentProcessSupervision{ProcessGroup: true, TerminationGrace: 50 * time.Millisecond},
		})
	}()
	childPID := readPID(t, filepath.Join(workdir, "child.pid"))
	t.Cleanup(func() { _ = syscall.Kill(childPID, syscall.SIGKILL) })

	result := coord.StopForQuit(2 * time.Second)

	if result.Canceled != 1 || result.TimedOut {
		t.Fatalf("StopForQuit() = %+v, want one canceled agent without timeout", result)
	}
	if !processGone(childPID) {
		t.Fatalf("term-ignoring descendant %d survived quit cleanup", childPID)
	}
	waitParks(t, coord, 1)
	select {
	case <-returned:
		t.Fatal("canceled RunAgent returned to the runner; quit must not let the step record a result")
	default:
	}
}

func TestStopForQuitWithoutActiveAgentReturnsImmediately(t *testing.T) {
	coord := NewCoordinator(&mockProgram{}, "")
	releaseHalt(t, coord)

	start := time.Now()
	result := coord.StopForQuit(5 * time.Second)

	if result.Canceled != 0 || result.TimedOut {
		t.Fatalf("StopForQuit() = %+v, want nothing canceled", result)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("StopForQuit() took %s with no active agent", elapsed)
	}
}

func TestStopForQuitLeavesUnsupervisedAgentAlone(t *testing.T) {
	coord := NewCoordinator(&mockProgram{}, "")
	releaseHalt(t, coord)
	runner := coord.TUIProcessRunner(unusedRunner{})
	workdir := t.TempDir()

	done := make(chan error, 1)
	go func() {
		_, err := runner.RunAgent(&iexec.AgentProcessOptions{
			Context: context.Background(),
			Args:    []string{"sh", "-c", `echo $$ > agent.pid; sleep 0.3`},
			Workdir: workdir,
		})
		done <- err
	}()
	readPID(t, filepath.Join(workdir, "agent.pid"))

	if result := coord.StopForQuit(time.Second); result.Canceled != 0 {
		t.Fatalf("StopForQuit() = %+v, want unsupervised invocation untouched", result)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("unsupervised RunAgent error = %v, want normal exit", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("unsupervised RunAgent did not finish")
	}
}

func TestStopBlocksLaterProcessLaunches(t *testing.T) {
	stops := map[string]func(c *Coordinator){
		"quit":   func(c *Coordinator) { c.StopForQuit(time.Second) },
		"cancel": func(c *Coordinator) { c.StopForCancel(time.Second, nil) },
	}
	for stopName, stop := range stops {
		t.Run(stopName, func(t *testing.T) {
			assertStopBlocksLaterProcessLaunches(t, stop)
		})
	}
}

func assertStopBlocksLaterProcessLaunches(t *testing.T, stop func(*Coordinator)) {
	coord := NewCoordinator(&mockProgram{}, "")
	releaseHalt(t, coord)
	runner := coord.TUIProcessRunner(unusedRunner{})
	workdir := t.TempDir()
	stop(coord)

	launches := map[string]func(){
		"agent": func() {
			_, _ = runner.RunAgent(&iexec.AgentProcessOptions{
				Context: context.Background(), Args: []string{"sh", "-c", "touch agent.ran"}, Workdir: workdir,
				Supervision: iexec.AgentProcessSupervision{ProcessGroup: true},
			})
		},
		"shell": func() { _, _ = runner.RunShell("touch shell.ran", false, workdir) },
		// A later step's skip_if shell condition, evaluated before its step.
		"condition": func() {
			_, _ = runner.(iexec.ConditionRunner).RunCondition("touch '" + filepath.Join(workdir, "condition.ran") + "'")
		},
		// A shell command or script whose step passed its hold point just
		// before the stop: the launch itself must not start the process.
		"subprocess": func() {
			cmd := exec.Command("sh", "-c", "touch subprocess.ran")
			cmd.Dir = workdir
			_ = coord.runSubprocess(cmd)
		},
		"step":        func() { coord.PrepareForStep(false) },
		"interactive": func() { _ = coord.BeforeInteractive() },
	}
	parks := 0
	for name, launch := range launches {
		returned := make(chan struct{})
		go func() {
			defer close(returned)
			launch()
		}()
		parks++
		waitParks(t, coord, parks)
		select {
		case <-returned:
			t.Fatalf("%s launch returned after the stop; later steps must not start", name)
		default:
		}
	}
	for _, marker := range []string{"agent.ran", "shell.ran", "condition.ran", "subprocess.ran"} {
		if _, err := os.Stat(filepath.Join(workdir, marker)); err == nil {
			t.Fatalf("%s exists: a process launched after the stop", marker)
		}
	}
}

func (c *Coordinator) parkCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.parks
}

// waitParks waits until n goroutines have parked on the coordinator, the
// workflow runner's or not. The timeout only bounds a failing test.
func waitParks(t *testing.T, c *Coordinator, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for c.parkCount() < n {
		if time.Now().After(deadline) {
			t.Fatalf("%d goroutines parked, want %d", c.parkCount(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

// waitParked waits until the workflow runner has parked on the coordinator. The
// timeout only bounds a failing test.
func waitParked(t *testing.T, c *Coordinator) {
	t.Helper()
	select {
	case <-c.parked:
	case <-time.After(10 * time.Second):
		t.Fatal("the runner never parked")
	}
}

// subprocessLaunches runs body as a shell step, a skip_if shell condition and
// a script step.
func subprocessLaunches(t *testing.T) map[string]func(runner iexec.ProcessRunner, workdir, body string) {
	return map[string]func(runner iexec.ProcessRunner, workdir, body string){
		"shell": func(runner iexec.ProcessRunner, workdir, body string) {
			_, _ = runner.RunShell(body, false, workdir)
		},
		"condition": func(runner iexec.ProcessRunner, workdir, body string) {
			_, _ = runner.(iexec.ConditionRunner).RunCondition("cd '" + workdir + "' || exit 1; " + body)
		},
		"script": func(runner iexec.ProcessRunner, workdir, body string) {
			script := filepath.Join(workdir, "step.sh")
			if err := os.WriteFile(script, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
				t.Error(err)
				return
			}
			_, _ = runner.RunScript(script, nil, false, workdir)
		},
	}
}

// A skip_if shell condition right after an interactive step runs with the run
// view restored, so the user can cancel while it runs.
func TestConditionAfterInteractiveStepRestoresRunView(t *testing.T) {
	program := &mockProgram{}
	coord := NewCoordinator(program, "")
	runner := coord.TUIProcessRunner(unusedRunner{})
	if err := coord.BeforeInteractive(); err != nil {
		t.Fatal(err)
	}
	if err := coord.AfterInteractive(); err != nil {
		t.Fatal(err)
	}
	workdir := t.TempDir()
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		_, _ = runner.(iexec.ConditionRunner).RunCondition("cd '" + workdir + "' || exit 1; echo $$ > condition.pid; while [ ! -e release ]; do sleep 0.01; done")
	}()
	readPID(t, filepath.Join(workdir, "condition.pid"))
	_, restored := program.counts()
	if err := os.WriteFile(filepath.Join(workdir, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	<-returned
	if restored != 1 || !program.hasMsg(t, "resumed") {
		t.Fatalf("terminal restored %d times while the condition ran, want once with the run view resumed", restored)
	}
}

// A shell command or script running when the user quits keeps running, but
// when it finishes its result must never reach the runner: recording it would
// overwrite the state left at the quit.
func TestSubprocessFinishingAfterQuitNeverReportsBack(t *testing.T) {
	body := `echo $$ > step.pid; while [ ! -e release ]; do sleep 0.01; done; echo done > step.done`
	for name, launch := range subprocessLaunches(t) {
		t.Run(name, func(t *testing.T) {
			coord := NewCoordinator(&mockProgram{}, "")
			releaseHalt(t, coord)
			runner := coord.TUIProcessRunner(unusedRunner{})
			workdir := t.TempDir()

			returned := make(chan struct{})
			go func() {
				defer close(returned)
				launch(runner, workdir, body)
			}()
			readPID(t, filepath.Join(workdir, "step.pid"))
			coord.StopForQuit(time.Second)
			// The step can finish only now, after the quit.
			if err := os.WriteFile(filepath.Join(workdir, "release"), nil, 0o600); err != nil {
				t.Fatal(err)
			}

			waitParked(t, coord)
			if data, err := os.ReadFile(filepath.Join(workdir, "step.done")); err != nil || len(data) == 0 {
				t.Fatalf("%s step did not keep running to completion after quit: %v", name, err)
			}
			select {
			case <-returned:
				t.Fatalf("%s step returned its result after quit", name)
			default:
			}
		})
	}
}

// Canceling the run stops a running shell command or script together with
// its descendants, including one that ignores SIGTERM, and the step never
// reports back: the runner parks, running the cancel's hook once.
func TestStopForCancelStopsSubprocessGroup(t *testing.T) {
	body := `sh -c 'trap "" TERM; echo $$ > child.pid; while :; do sleep 1; done' & echo $$ > step.pid; wait`
	for name, launch := range subprocessLaunches(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			coord := NewCoordinator(&mockProgram{}, "")
			releaseHalt(t, coord)
			runner := coord.TUIProcessRunner(unusedRunner{})
			workdir := t.TempDir()

			returned := make(chan struct{})
			go func() {
				defer close(returned)
				launch(runner, workdir, body)
			}()
			stepPID := readPID(t, filepath.Join(workdir, "step.pid"))
			childPID := readPID(t, filepath.Join(workdir, "child.pid"))
			t.Cleanup(func() { _ = syscall.Kill(-stepPID, syscall.SIGKILL) })

			parks := 0
			result := coord.StopForCancel(10*time.Second, func() { parks++ })

			if result.Canceled != 1 || result.TimedOut {
				t.Fatalf("StopForCancel() = %+v, want one stopped subprocess without timeout", result)
			}
			for _, pid := range []int{stepPID, childPID} {
				if !processGone(pid) {
					t.Fatalf("%s process %d survived the cancel", name, pid)
				}
			}
			waitParked(t, coord)
			if parks != 1 {
				t.Fatalf("park hook ran %d times, want once", parks)
			}
			select {
			case <-returned:
				t.Fatalf("canceled %s step returned its result to the runner", name)
			default:
			}
		})
	}
}

// A process that left the step's process group can keep the step's output
// pipes open after the cancel stopped the group. The runner must still park,
// so the cancel can record the abandoned run.
func TestStopForCancelParksDespiteDetachedChildHoldingOutput(t *testing.T) {
	// The child explicitly moves to a process group of its own, then keeps
	// the inherited stdout and stderr open.
	body := `perl -e 'setpgrp(0, 0); exec @ARGV' sleep 60 & echo $! > child.pid; echo $$ > step.pid; wait`
	for name, launch := range subprocessLaunches(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			coord := NewCoordinator(&mockProgram{}, "")
			releaseHalt(t, coord)
			runner := coord.TUIProcessRunner(unusedRunner{})
			workdir := t.TempDir()

			go launch(runner, workdir, body)
			stepPID := readPID(t, filepath.Join(workdir, "step.pid"))
			childPID := readPID(t, filepath.Join(workdir, "child.pid"))
			t.Cleanup(func() {
				_ = syscall.Kill(-stepPID, syscall.SIGKILL)
				_ = syscall.Kill(-childPID, syscall.SIGKILL)
			})
			waitOwnProcessGroup(t, childPID)

			coord.StopForCancel(5*time.Second, nil)

			waitParked(t, coord)
			if processGone(childPID) {
				t.Fatal("the detached child is gone; the test no longer holds the output pipes open")
			}
		})
	}
}

// waitOwnProcessGroup waits until pid leads a process group of its own.
func waitOwnProcessGroup(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		pgid, err := syscall.Getpgid(pid)
		if err == nil && pgid == pid {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("process %d is in group %d (err %v), want a group of its own", pid, pgid, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A nested agent call runs on a worker goroutine of its own. When it parks
// before the workflow runner does, the cancel's hook must wait for the
// runner: recording the outcome while the runner is still unwinding would
// close the run under it.
func TestStopForCancelRunsHookOnlyWhereTheWorkflowRunnerParks(t *testing.T) {
	coord := NewCoordinator(&mockProgram{}, "")
	releaseHalt(t, coord)
	runner := coord.TUIProcessRunner(unusedRunner{})
	workdir := t.TempDir()

	go func() {
		_, _ = runner.RunAgent(&iexec.AgentProcessOptions{
			Context:     iexec.WithAgentCallWorker(context.Background()),
			Args:        []string{"sh", "-c", `echo $$ > worker.pid; while :; do sleep 1; done`},
			Workdir:     workdir,
			Supervision: iexec.AgentProcessSupervision{ProcessGroup: true, TerminationGrace: 50 * time.Millisecond},
		})
	}()
	readPID(t, filepath.Join(workdir, "worker.pid"))

	parks := 0
	if result := coord.StopForCancel(2*time.Second, func() { parks++ }); result.Canceled != 1 || result.TimedOut {
		t.Fatalf("StopForCancel() = %+v, want the worker's agent stopped", result)
	}
	waitParks(t, coord, 1) // the worker
	select {
	case <-coord.parked:
		t.Fatal("the cancel's hook ran where an agent-call worker parked, before the workflow runner stopped")
	default:
	}

	go coord.PrepareForStep(false) // the workflow runner reaches its next hold point
	waitParked(t, coord)
	if parks != 1 {
		t.Fatalf("park hook ran %d times, want once", parks)
	}
}

// A runner waiting for a UI step reply parks on cancel instead of waiting
// for a TUI that has exited.
func TestUIStepWaitingForReplyParksOnCancel(t *testing.T) {
	coord := NewCoordinator(&mockProgram{}, "")
	releaseHalt(t, coord)
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		_, _ = coord.HandleUIStep(&model.UIStepRequest{})
	}()

	parks := 0
	coord.StopForCancel(time.Second, func() { parks++ })

	waitParked(t, coord)
	if parks != 1 {
		t.Fatalf("park hook ran %d times, want once", parks)
	}
	select {
	case <-returned:
		t.Fatal("the UI step returned to the runner after the cancel")
	default:
	}
}

func TestSupervisedAgentReportsActiveAgentCount(t *testing.T) {
	program := &mockProgram{}
	coord := NewCoordinator(program, "")
	runner := coord.TUIProcessRunner(unusedRunner{})

	if _, err := runner.RunAgent(&iexec.AgentProcessOptions{
		Context: context.Background(), Args: []string{"sh", "-c", "exit 0"},
		Supervision: iexec.AgentProcessSupervision{ProcessGroup: true},
	}); err != nil {
		t.Fatalf("RunAgent() error = %v", err)
	}

	var counts []int
	program.mu.Lock()
	for _, msg := range program.msgs {
		if active, ok := msg.(ActiveAgentsMsg); ok {
			counts = append(counts, active.Count)
		}
	}
	program.mu.Unlock()
	if len(counts) != 2 || counts[0] != 1 || counts[1] != 0 {
		t.Fatalf("ActiveAgentsMsg counts = %v, want [1 0]", counts)
	}
}

func TestEndAgentCleansUpGroupWhenQuitStartsAfterAgentExited(t *testing.T) {
	coord := NewCoordinator(&mockProgram{}, "")
	releaseHalt(t, coord)
	_, agent := coord.beginAgent(context.Background())

	// The agent exited on its own, but the user quit before it unregistered:
	// its context carries no quit cause, yet StopForQuit is waiting on it.
	coord.mu.Lock()
	coord.quitting = true
	coord.mu.Unlock()
	cleaned := make(chan struct{})
	go coord.endAgent(agent, func() bool { close(cleaned); return true })

	select {
	case <-cleaned:
	case <-time.After(time.Second):
		t.Fatal("endAgent skipped process-group cleanup for an invocation StopForQuit waits on")
	}
	<-agent.done
}

func TestStopForQuitReportsSurvivingProcessGroup(t *testing.T) {
	coord := NewCoordinator(&mockProgram{}, "")
	releaseHalt(t, coord)
	ctx, agent := coord.beginAgent(context.Background())
	go func() {
		<-ctx.Done()
		coord.endAgent(agent, func() bool { return false })
	}()

	result := coord.StopForQuit(time.Second)

	if result.Canceled != 1 || !result.TimedOut {
		t.Fatalf("StopForQuit() = %+v, want the surviving group reported as possibly still running", result)
	}
}
