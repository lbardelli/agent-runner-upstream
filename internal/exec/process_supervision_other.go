//go:build !darwin && !linux

package exec

import (
	"context"
	"errors"
	"os"
	stdexec "os/exec"
)

// AgentGroupSupervisor is empty on platforms without Unix process groups.
type AgentGroupSupervisor struct{}

// ConfigureAgentCommand is a no-op on platforms without Unix process groups.
func ConfigureAgentCommand(_ *stdexec.Cmd, _ AgentProcessSupervision) *AgentGroupSupervisor {
	return nil
}

// ReapCanceled is a no-op on platforms without Unix process groups.
func (*AgentGroupSupervisor) ReapCanceled(_ context.Context) error {
	return nil
}

// ConfigureProcessGroup is a no-op on platforms without Unix process groups.
func ConfigureProcessGroup(_ *stdexec.Cmd) {}

// TerminateProcessGroup kills only the process itself on platforms without
// Unix process groups.
func TerminateProcessGroup(pid int) error {
	process, err := os.FindProcess(pid)
	if err != nil {
		return nil
	}
	if err := process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	return nil
}
