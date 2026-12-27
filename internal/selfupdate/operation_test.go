package selfupdate

import (
	"context"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const updateID = "33a598d0-94d3-498b-a697-5d0362128c2a"

func testAdmission(save func() error) error { return save() }

func nextProcess(t *testing.T, h *harness, version string) *Updater {
	t.Helper()
	u := newHarness(t).u
	u.binPath, u.runDir, u.current = h.bin, h.runDir, version
	return u
}

func TestOperationConcurrentReplayAndConfirmation(t *testing.T) {
	h := newHarness(t)
	var starts, snapshots atomic.Int32
	h.u.SetSnapshot(func(context.Context, string, string) (bool, error) { snapshots.Add(1); return true, nil })
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			op, started, err := h.u.StartOperation(t.Context(), updateID, "install", testTag, testAdmission)
			if err != nil || op.ID != updateID || op.Status != "running" {
				t.Errorf("admission: %+v, %v", op, err)
			}
			if started {
				starts.Add(1)
			}
		})
	}
	wg.Wait()
	h.u.wg.Wait()
	if starts.Load() != 1 || snapshots.Load() != 1 {
		t.Fatalf("starts=%d snapshots=%d", starts.Load(), snapshots.Load())
	}
	if !errors.Is(h.u.Rollback(), ErrJobRunning) {
		t.Fatal("UI rollback was not excluded")
	}
	for _, args := range [][2]string{{"rollback", testTag}, {"install", "v0.3.0"}} {
		if _, _, err := h.u.StartOperation(t.Context(), updateID, args[0], args[1], testAdmission); !errors.Is(err, ErrOperationConflict) {
			t.Fatalf("conflicting reuse: %v", err)
		}
	}
	next := nextProcess(t, h, testTag)
	if op, err := next.Operation(updateID); err != nil || op.Status != "unknown" {
		t.Fatalf("version alone: %+v %v", op, err)
	}
	next.ConfirmStartup(t.Context())
	after := nextProcess(t, h, testCurrent)
	op, started, err := after.StartOperation(t.Context(), updateID, "install", testTag, testAdmission)
	if err != nil || started || op.Status != "confirmed" || op.From != testCurrent || op.To != testTag {
		t.Fatalf("historical result: %+v started=%v %v", op, started, err)
	}
}

func TestOperationLostEvidenceAndRevert(t *testing.T) {
	for _, mode := range []string{"legacy", "missing", "revert", "interrupted"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t)
			if _, _, err := h.u.StartOperation(t.Context(), updateID, "install", testTag, testAdmission); err != nil {
				t.Fatal(err)
			}
			h.u.wg.Wait()
			current, want := testTag, "unknown"
			switch mode {
			case "legacy":
				writePending(t, h, testCurrent, testTag)
			case "missing":
				if err := os.Remove(h.pending); err != nil {
					t.Fatal(err)
				}
			case "revert":
				runRevert(t, h.bin, h.runDir)
				current, want = testCurrent, "reverted"
			case "interrupted":
				current, want = testCurrent, "interrupted"
			}
			next := nextProcess(t, h, current)
			next.ConfirmStartup(t.Context())
			op, err := next.Operation(updateID)
			if err != nil || op.Status != want {
				t.Fatalf("%s: %+v %v", mode, op, err)
			}
		})
	}
}

func TestOperationRollbackRestartNotExecuted(t *testing.T) {
	h := newHarness(t)
	writeFile(t, h.prev, prevContent)
	h.prevOut = "krill v0.0.9"
	now := testNow
	h.u.now = func() time.Time { return now }
	h.runner.onRun = func(cmd string) {
		if cmd == restartCmd {
			now = now.Add(45 * time.Second)
		}
	}
	rollback := func() (Operation, bool, error) {
		return h.u.StartOperation(t.Context(), updateID, "rollback", "v0.0.9", testAdmission)
	}
	if _, started, err := rollback(); err != nil || !started {
		t.Fatal(err)
	}
	h.u.wg.Wait()
	now = now.Add(29 * time.Second)
	if op, err := h.u.Operation(updateID); err != nil || op.Status != "running" {
		t.Fatalf("expired relative to job start: %+v %v", op, err)
	}
	now = now.Add(time.Second)
	if op, started, err := rollback(); err != nil || started || op.ID != updateID || op.Status != "unknown" {
		t.Errorf("unexecuted restart: %+v started=%v %v", op, started, err)
	}
	if !errors.Is(h.u.Rollback(), ErrJobRunning) || !markerExists(h.u.markerPath(rolledbackMarkerName)) {
		t.Fatal("lost protection against another swap")
	}
	assertContent(t, h.bin, prevContent)
	assertContent(t, h.prev, oldContent)
	assertCmds(t, h.runner.cmds(), stopTimerCmd, restartCmd)
	next := nextProcess(t, h, "v0.0.9")
	next.ConfirmStartup(t.Context())
	if op, err := next.Operation(updateID); err != nil || op.Status != "confirmed" {
		t.Fatalf("late confirmation: %+v %v", op, err)
	}
}

func TestOperationRollbackExpectedTarget(t *testing.T) {
	for _, mode := range []string{"confirmed", "wrong_startup", "changed"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t)
			writeFile(t, h.prev, prevContent)
			h.prevOut = "krill v0.0.9"
			if _, _, err := h.u.StartOperation(t.Context(), updateID, "rollback", "v0.0.8", testAdmission); !errors.Is(err, ErrTargetChanged) {
				t.Fatalf("stale rollback: %v", err)
			}
			if mode == "changed" {
				h.runner.onRun = func(cmd string) {
					if cmd == stopTimerCmd {
						writeFile(t, h.prev, "wrong-binary")
					}
				}
			}
			if _, _, err := h.u.StartOperation(t.Context(), updateID, "rollback", "v0.0.9", testAdmission); err != nil {
				t.Fatal(err)
			}
			h.u.wg.Wait()
			current, want := "v0.0.9", "confirmed"
			switch mode {
			case "wrong_startup":
				current, want = testCurrent, "unknown"
			case "changed":
				current, want = testCurrent, "failed"
				assertContent(t, h.bin, oldContent)
				assertCmds(t, h.runner.cmds(), stopTimerCmd)
			}
			next := nextProcess(t, h, current)
			next.ConfirmStartup(t.Context())
			op, err := next.Operation(updateID)
			if err != nil || op.Status != want || op.Action != "rollback" {
				t.Fatalf("%s: %+v %v", mode, op, err)
			}
		})
	}
}

func TestOperationChangedDuringSnapshot(t *testing.T) {
	h := newHarness(t)
	h.u.SetSnapshot(func(context.Context, string, string) (bool, error) {
		h.checker.mu.Lock()
		h.checker.state.Latest.Tag = "v0.3.0"
		h.checker.mu.Unlock()
		return true, nil
	})
	if _, _, err := h.u.StartOperation(t.Context(), updateID, "install", testTag, testAdmission); err != nil {
		t.Fatal(err)
	}
	h.u.wg.Wait()
	op, err := h.u.Operation(updateID)
	if err != nil || op.Status != "failed" || op.Reason != "target_changed" {
		t.Fatalf("install after another discovery: %+v %v", op, err)
	}
	h.assertNoTimer(t)
	assertContent(t, h.bin, oldContent)
}

func TestOperationCannotReplayUntrustedReceipt(t *testing.T) {
	h := newHarness(t)
	dir := h.bin + ".updates"
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := dir + "/" + updateID + ".json"
	if err := os.WriteFile(path, []byte(`{"id":"`+updateID+`","action":"install","from":"v0.1.0","to":"v0.2.0","status":"confirmed"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if op, err := h.u.Operation(updateID); err != nil || op.Status != "confirmed" {
		t.Fatalf("direct receipt: %+v %v", op, err)
	}
	if err := os.Rename(dir, dir+".real"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir+".real", dir); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.u.StartOperation(t.Context(), updateID, "install", testTag, testAdmission); err == nil {
		t.Fatal("trusted a receipt outside the installation")
	}
	h.assertNoTimer(t)
}

func TestOperationFailsClosed(t *testing.T) {
	h := newHarness(t)
	denied := errors.New("revoked")
	if _, _, err := h.u.StartOperation(t.Context(), updateID, "install", testTag, func(func() error) error { return denied }); !errors.Is(err, denied) {
		t.Fatal(err)
	}
	h.u.SetSnapshot(func(context.Context, string, string) (bool, error) { return false, errors.New("private fixture") })
	if _, _, err := h.u.StartOperation(t.Context(), updateID, "install", testTag, testAdmission); err != nil {
		t.Fatal(err)
	}
	h.u.wg.Wait()
	h.assertNoTimer(t)
	next := nextProcess(t, h, testCurrent)
	op, started, err := next.StartOperation(t.Context(), updateID, "install", testTag, testAdmission)
	if err != nil || started || op.Status != "failed" || op.Reason != "snapshot_failed" {
		t.Fatalf("replay: %+v %v", op, err)
	}
}
