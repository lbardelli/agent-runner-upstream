package runlock

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCloseWritesMarkerAndReleasesLock(t *testing.T) {
	dir := t.TempDir()
	if closed, err := IsClosed(dir); err != nil || closed {
		t.Fatalf("fresh run: closed=%v err=%v", closed, err)
	}
	if err := Close(dir, nil); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if closed, err := IsClosed(dir); err != nil || !closed {
		t.Fatalf("after Close: closed=%v err=%v", closed, err)
	}
	if status := Check(dir); status != LockNone {
		t.Fatalf("Close left the run lock behind: status=%v", status)
	}
	// Closing twice is harmless.
	if err := Close(dir, nil); err != nil {
		t.Fatalf("second Close() error = %v", err)
	}
}

// The renamed marker survives a crash only once the run directory is synced,
// so Close must sync it after the rename and report a failed sync.
func TestCloseSyncsRunDirectoryAfterPublishingMarker(t *testing.T) {
	dir := t.TempDir()
	prior := syncRunDirectory
	t.Cleanup(func() { syncRunDirectory = prior })
	failure := errors.New("injected directory sync failure")
	synced := ""
	syncRunDirectory = func(path string) error {
		synced = path
		if closed, err := IsClosed(path); err != nil || !closed {
			t.Errorf("run directory synced before the marker was published: closed=%v err=%v", closed, err)
		}
		return failure
	}

	if err := Close(dir, nil); !errors.Is(err, failure) {
		t.Fatalf("Close() error = %v, want the directory sync failure", err)
	}
	if synced != dir {
		t.Fatalf("synced %q, want the run directory %q", synced, dir)
	}
	// A close that reports failure must not leave the run refused on resume.
	if closed, err := IsClosed(dir); err != nil || closed {
		t.Fatalf("after a failed Close: closed=%v err=%v, want the marker withdrawn", closed, err)
	}

	if pid, err := Acquire(dir); err != nil || pid != 0 {
		t.Fatalf("Acquire: pid=%d err=%v", pid, err)
	}
	defer Delete(dir)
	if created, err := CloseHeld(dir); !errors.Is(err, failure) || created {
		t.Fatalf("CloseHeld() = %v, %v, want the directory sync failure", created, err)
	}
	if closed, err := IsClosed(dir); err != nil || closed {
		t.Fatalf("after a failed CloseHeld: closed=%v err=%v, want the marker withdrawn", closed, err)
	}
}

// A failed close must leave the run as it found it: a retry that fails on an
// already closed run keeps its marker instead of reopening the run.
func TestFailedCloseKeepsAnExistingMarker(t *testing.T) {
	dir := t.TempDir()
	if err := Close(dir, nil); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	prior := syncRunDirectory
	t.Cleanup(func() { syncRunDirectory = prior })
	failure := errors.New("injected directory sync failure")
	syncRunDirectory = func(string) error { return failure }

	if err := Close(dir, nil); !errors.Is(err, failure) {
		t.Fatalf("Close() retry error = %v, want the directory sync failure", err)
	}
	if closed, err := IsClosed(dir); err != nil || !closed {
		t.Fatalf("after a failed retry: closed=%v err=%v, want the run still closed", closed, err)
	}

	if pid, err := Acquire(dir); err != nil || pid != 0 {
		t.Fatalf("Acquire: pid=%d err=%v", pid, err)
	}
	defer Delete(dir)
	if created, err := CloseHeld(dir); !errors.Is(err, failure) || created {
		t.Fatalf("CloseHeld() = %v, %v, want the directory sync failure", created, err)
	}
	if closed, err := IsClosed(dir); err != nil || !closed {
		t.Fatalf("after a failed CloseHeld: closed=%v err=%v, want the run still closed", closed, err)
	}
}

// Close runs whileHeld under the run lock and releases the lock afterwards.
func TestCloseRunsWhileHeldUnderTheLock(t *testing.T) {
	dir := t.TempDir()
	ran := false
	err := Close(dir, func() error {
		ran = true
		if _, err := ProveHeld(dir); err != nil {
			t.Errorf("whileHeld ran without the run lock: %v", err)
		}
		return errors.New("whileHeld failed")
	})
	if !ran || err == nil || !strings.Contains(err.Error(), "whileHeld failed") {
		t.Fatalf("Close() ran=%v err=%v, want whileHeld run and its error returned", ran, err)
	}
	if status := Check(dir); status != LockNone {
		t.Fatalf("Close left the run lock behind: status=%v", status)
	}
}

func TestCloseRefusesActiveRun(t *testing.T) {
	dir := t.TempDir()
	if pid, err := Acquire(dir); err != nil || pid != 0 {
		t.Fatalf("Acquire: pid=%d err=%v", pid, err)
	}
	defer Delete(dir)

	err := Close(dir, nil)
	if !errors.Is(err, ErrRunActive) {
		t.Fatalf("Close() error = %v, want ErrRunActive", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, ClosedMarkerName)); !os.IsNotExist(statErr) {
		t.Fatalf("Close wrote the marker on an active run: %v", statErr)
	}
}

func TestCloseReportsBusyLockHeldWithoutPID(t *testing.T) {
	// The documented manual close holds the lock without writing a PID.
	dir := t.TempDir()
	lock, err := os.OpenFile(filepath.Join(dir, lockFileName), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	if ok, err := tryLock(lock); err != nil || !ok {
		t.Fatalf("tryLock: ok=%v err=%v", ok, err)
	}
	defer unlock(lock)

	err = Close(dir, nil)
	if err == nil || !strings.Contains(err.Error(), "busy") || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Close() error = %v, want a busy-lock error", err)
	}
}

func TestCloseMissingRunIsNotBusy(t *testing.T) {
	err := Close(filepath.Join(t.TempDir(), "missing"), nil)
	if err == nil || strings.Contains(err.Error(), "busy") {
		t.Fatalf("Close() error = %v, want a missing-run error", err)
	}
}

// A live runner abandoning its own run already holds the lock, so it closes
// the run under that lock and keeps holding it until it is done.
func TestCloseHeldWritesMarkerAndKeepsLock(t *testing.T) {
	dir := t.TempDir()
	if pid, err := Acquire(dir); err != nil || pid != 0 {
		t.Fatalf("Acquire: pid=%d err=%v", pid, err)
	}
	defer Delete(dir)

	if created, err := CloseHeld(dir); err != nil || !created {
		t.Fatalf("CloseHeld() = %v, %v, want the marker created", created, err)
	}
	if created, err := CloseHeld(dir); err != nil || created {
		t.Fatalf("second CloseHeld() = %v, %v, want the existing marker kept", created, err)
	}
	if closed, err := IsClosed(dir); err != nil || !closed {
		t.Fatalf("after CloseHeld: closed=%v err=%v", closed, err)
	}
	if _, err := ProveHeld(dir); err != nil {
		t.Fatalf("CloseHeld released the run lock: %v", err)
	}
}

func TestCloseHeldRefusesRunThisProcessDoesNotHold(t *testing.T) {
	dir := t.TempDir()

	if _, err := CloseHeld(dir); err == nil {
		t.Fatal("CloseHeld() error = nil, want a refusal for an unheld lock")
	}
	if closed, err := IsClosed(dir); err != nil || closed {
		t.Fatalf("CloseHeld wrote the marker without the lock: closed=%v err=%v", closed, err)
	}
}
