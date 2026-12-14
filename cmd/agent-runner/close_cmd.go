package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/codagent/agent-runner/internal/runlock"
	"github.com/codagent/agent-runner/internal/runner"
)

// handleCloseCommand marks a run closed so that --resume refuses it. The run
// is named by its ID, looked up among the current project's runs, or by its
// session directory, which also reaches a run started with --session-dir.
func handleCloseCommand(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: agent-runner close <run-id | session-dir>")
		return 1
	}
	path, err := resolveCloseStatePath(args[0])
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
	if errors.Is(repairErr, runner.ErrAbandonUnknown) {
		// The close itself succeeded; only the optional repair could not tell
		// whether the run was abandoned.
		fmt.Fprintf(os.Stderr, "agent-runner: warning: run %s closed, but whether it needs a missing run_end could not be checked: %v\n", args[0], repairErr)
	} else if repairErr != nil {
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

// resolveCloseStatePath returns the state file of the run that arg names: a
// session directory when arg is a path, otherwise a run ID of the current
// project.
func resolveCloseStatePath(arg string) (string, error) {
	if !strings.ContainsRune(arg, os.PathSeparator) {
		return resolveResumeStatePath(arg)
	}
	stateFile := filepath.Join(arg, "state.json")
	if _, err := os.Stat(stateFile); err != nil {
		return "", fmt.Errorf("session not found: %s", arg)
	}
	return stateFile, nil
}
