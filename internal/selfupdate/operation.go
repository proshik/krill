package selfupdate

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"

	"golang.org/x/sys/unix"
)

var (
	ErrOperationConflict = errors.New("operation ID already used for another request")
	ErrOperationMissing  = errors.New("no such update operation")
	ErrInvalidOperation  = errors.New("invalid update operation")
	ErrTargetChanged     = errors.New("rollback target changed")
	operationID          = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

type Operation struct {
	ID     string `json:"id"`
	Action string `json:"action"`
	From   string `json:"from"`
	To     string `json:"to"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

func validID(id string) bool {
	return operationID.MatchString(id) && id != "00000000-0000-0000-0000-000000000000"
}

func (u *Updater) operationPath(id string) string {
	return filepath.Join(u.binPath+".updates", id+".json")
}

func checkReceiptPath(path string, mode uint32) error {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return err
	}
	if uint32(st.Mode) != mode || st.Uid != uint32(os.Geteuid()) {
		return errors.New("unsafe update receipt path")
	}
	return nil
}

// Only the owner of the live slot can distinguish running from interrupted
// before a receipt was written. Neither a matching version nor an absent
// pending marker is a receipt (older binaries consume markers too).
func (u *Updater) Operation(id string) (Operation, error) {
	if !validID(id) {
		return Operation{}, ErrInvalidOperation
	}
	if u.binPath == "" {
		return Operation{}, ErrUnsupported
	}
	path := u.operationPath(id)
	err := checkReceiptPath(filepath.Dir(path), unix.S_IFDIR|0700)
	if err == nil {
		err = checkReceiptPath(path, unix.S_IFREG|0600)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return Operation{}, ErrOperationMissing
	}
	if err != nil {
		return Operation{}, err
	}
	var op Operation
	err = readJSONMarker(path, &op)
	if err != nil || op.ID != id || !ValidTag(op.From) || !ValidTag(op.To) || (op.Action != "install" && op.Action != "rollback") {
		return Operation{}, errors.New("cannot read update receipt")
	}
	switch op.Status {
	case "unknown":
		if op.Action == "install" {
			var failed pendingMarker
			if readJSONMarker(u.markerPath(revertFailedMarkerName), &failed) == nil &&
				failed.OperationID == id && failed.From == op.From && failed.To == op.To {
				op.Reason = "revert_failed"
				return op, nil
			}
		}
		st := u.Status()
		if st.OperationID == id && st.Phase.Active() && (st.restartDeadline.IsZero() || u.now().Before(st.restartDeadline)) {
			op.Status = "running"
		}
	case "confirmed", "interrupted", "reverted":
	case "failed":
		switch op.Reason {
		case "busy", "snapshot_failed", "installer_required", "check_failed", "target_changed", "not_newer", "update_failed":
			return op, nil
		default:
			op.Reason = "update_failed"
		}
		return op, nil
	default:
		op.Status = "unknown"
	}
	op.Reason = ""
	return op, nil
}

// Admission holds live operator rights through save and returns only after
// the transaction commits. A commit failure leaves any saved ID consumed.
type Admission func(save func() error) error

// Serialize the lookup through admission, not through the asynchronous job.
// Replays must work even if the release, .prev or host support has changed.
func (u *Updater) StartOperation(ctx context.Context, id, action, tag string, admit Admission) (Operation, bool, error) {
	if !validID(id) || (action != "install" && action != "rollback") || !ValidTag(tag) {
		return Operation{}, false, ErrInvalidOperation
	}
	select {
	case <-ctx.Done():
		return Operation{}, false, ctx.Err()
	case u.admission <- struct{}{}:
		defer func() { <-u.admission }()
	}
	if err := ctx.Err(); err != nil {
		return Operation{}, false, err
	}
	op, err := u.Operation(id)
	if err == nil {
		if err := admit(func() error { return ctx.Err() }); err != nil {
			return Operation{}, false, err
		}
		if op.Action != action || op.To != tag {
			return Operation{}, false, ErrOperationConflict
		}
		return op, false, nil
	}
	if !errors.Is(err, ErrOperationMissing) {
		return Operation{}, false, err
	}
	op = Operation{ID: id, Action: action, From: u.current, To: tag, Status: "unknown"}
	if err := u.begin(ctx, op, admit); err != nil {
		return Operation{}, false, err
	}
	op.Status = "running"
	return op, true, nil
}

// Called under the same host lock as the swap. Never launch if durability
// is uncertain, even if the reservation itself made it to disk.
func (u *Updater) reserve(ctx context.Context, op Operation) error {
	path := u.operationPath(op.ID)
	dir := filepath.Dir(path)
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	if err := checkReceiptPath(dir, unix.S_IFDIR|0700); err != nil {
		return err
	}
	if err := syncDir(filepath.Dir(dir)); err != nil {
		return err
	}
	if markerExists(path) {
		return ErrOperationConflict
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return writeJSONMarker(path, op)
}

func (u *Updater) finish(id, action, from, to, status, reason string) {
	if id == "" {
		return
	}
	op, err := u.Operation(id)
	if err != nil || op.Action != action || op.From != from || op.To != to || (op.Status != "unknown" && op.Status != "running") {
		slog.Error("self-update: no matching open operation")
		return
	}
	op.Status, op.Reason = status, reason
	if err := writeJSONMarker(u.operationPath(id), op); err != nil {
		slog.Error("self-update: cannot persist operation result")
	}
}

func FailureReason(err error) string {
	var busy *BusyError
	var snapshot *SnapshotError
	switch {
	case errors.As(err, &busy):
		return "busy"
	case errors.As(err, &snapshot):
		return "snapshot_failed"
	case errors.Is(err, ErrInstallerRequired):
		return "installer_required"
	case errors.Is(err, ErrCheckFailed):
		return "check_failed"
	case errors.Is(err, ErrNotLatest), errors.Is(err, ErrTargetChanged):
		return "target_changed"
	case errors.Is(err, ErrNotNewer):
		return "not_newer"
	case errors.Is(err, ErrUnsupported):
		return "unsupported"
	case errors.Is(err, ErrJobRunning):
		return "update_running"
	case errors.Is(err, ErrPending):
		return "pending"
	case errors.Is(err, ErrNoPrevious):
		return "no_previous"
	case errors.Is(err, ErrOperationConflict):
		return "id_conflict"
	default:
		return "update_failed"
	}
}
