package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/codagent/agent-runner/internal/runlock"
	"github.com/codagent/agent-runner/internal/runner"
)

// handleCloseCommand marks a run closed so that --resume refuses it.
func handleCloseCommand(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: agent-runner close <run-id>")
		return 1
	}
	path, err := resolveResumeStatePath(args[0])
	if err != nil {
		fmt.Fprintf(os.Stderr, "agent-runner: %v\n", err)
		return 1
	}
	sessionDir := filepath.Dir(path)
	// An abandoned run whose run_end could not be written gets it here, under
	// the same run lock, so concurrent closes add it at most once.
	var repaired bool
	var repairErr error
	if err := runlock.Close(sessionDir, func() error {
		repaired, repairErr = runner.RepairAbandonedRunEnd(sessionDir)
		return nil
	}); err != nil {
		fmt.Fprintf(os.Stderr, "agent-runner: cannot close run %s: %v\n", args[0], err)
		return 1
	}
	if repairErr != nil {
		fmt.Fprintf(os.Stderr, "agent-runner: run %s closed, but its missing run_end could not be added: %v\n", args[0], repairErr)
		return 1
	}
	message := "run %s closed\n"
	if repaired {
		message = "run %s closed; added its missing run_end\n"
	}
	if _, err := fmt.Fprintf(os.Stdout, message, args[0]); err != nil {
		return 1
	}
	return 0
}
