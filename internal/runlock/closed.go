package runlock

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/codagent/agent-runner/internal/stateio"
)

// ClosedMarkerName is the file in a run directory whose presence marks the run
// as closed: it must never be resumed. Its contents are informational only.
// A tool that cannot run `agent-runner close` may create it directly, ideally
// while holding the run's lock.
const ClosedMarkerName = "closed"

// ErrRunActive is returned by Close when a live runner holds the run lock.
var ErrRunActive = errors.New("run is active")

var syncRunDirectory = stateio.SyncDirectory

// IsClosed reports whether sessionDir carries the closed marker.
func IsClosed(sessionDir string) (bool, error) {
	_, err := os.Lstat(filepath.Join(sessionDir, ClosedMarkerName))
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	default:
		return false, fmt.Errorf("check closed marker: %w", err)
	}
}

// Close takes the run lock, writes the closed marker into sessionDir and,
// when whileHeld is not nil, runs it before releasing the lock, returning its
// error. It refuses with ErrRunActive when a live runner holds the lock,
// leaving the run unchanged. Closing an already closed run succeeds.
func Close(sessionDir string, whileHeld func() error) error {
	activePID, err := Acquire(sessionDir)
	if errors.Is(err, fs.ErrNotExist) {
		if _, statErr := os.Stat(sessionDir); statErr == nil {
			// Acquire gave up while another process held the lock without a PID.
			return errors.New("run lock is busy; retry once the other holder releases it")
		}
	}
	if err != nil {
		return fmt.Errorf("acquire run lock: %w", err)
	}
	if activePID > 0 {
		return fmt.Errorf("%w (PID %d)", ErrRunActive, activePID)
	}
	defer Delete(sessionDir)
	if _, err := writeClosedMarker(sessionDir); err != nil {
		return err
	}
	if whileHeld == nil {
		return nil
	}
	return whileHeld()
}

// CloseHeld writes the closed marker into sessionDir while this process
// holds its run lock, as a live runner abandoning its own run does. It
// reports whether this call created the marker: false when the run was
// already closed. It refuses, leaving the run unchanged, when this process
// does not hold the lock. The lock stays held: releasing it is the caller's
// job.
func CloseHeld(sessionDir string) (created bool, err error) {
	if _, err := ProveHeld(sessionDir); err != nil {
		return false, err
	}
	return writeClosedMarker(sessionDir)
}

// writeClosedMarker makes sure the closed marker is published in sessionDir
// and synced, and reports whether this call created it. A marker that already
// exists is kept as is. On any error, a marker this call created is left
// unpublished and an existing one stays. The caller must hold the run lock.
func writeClosedMarker(sessionDir string) (created bool, err error) {
	markerPath := filepath.Join(sessionDir, ClosedMarkerName)
	existed, err := IsClosed(sessionDir)
	if err != nil {
		return false, fmt.Errorf("write closed marker: %w", err)
	}
	if !existed {
		if err := publishClosedMarker(sessionDir, markerPath); err != nil {
			return false, err
		}
	}
	// Without this, a crash can lose the renamed marker after Close reported
	// success, and a later resume would execute the run. A failed sync
	// withdraws a marker this call created: a close that reports failure
	// must leave the run as it found it.
	if err := syncRunDirectory(sessionDir); err != nil {
		err = fmt.Errorf("sync closed marker: %w", err)
		if existed {
			return false, err
		}
		if removeErr := os.Remove(markerPath); removeErr != nil {
			return false, errors.Join(err, fmt.Errorf("withdraw closed marker: %w", removeErr))
		}
		return false, err
	}
	return !existed, nil
}

// publishClosedMarker atomically renames a fully written marker into place.
func publishClosedMarker(sessionDir, markerPath string) error {
	tmp, err := os.CreateTemp(sessionDir, ClosedMarkerName+"-*.tmp")
	if err != nil {
		return fmt.Errorf("write closed marker: %w", err)
	}
	tmpPath := tmp.Name()
	_, writeErr := fmt.Fprintf(tmp, "closed_at: %s\n", time.Now().UTC().Format(time.RFC3339))
	syncErr := tmp.Sync()
	closeErr := tmp.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write closed marker: %w", err)
	}
	if err := os.Rename(tmpPath, markerPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write closed marker: %w", err)
	}
	return nil
}
