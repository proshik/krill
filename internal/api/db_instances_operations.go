package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/oplock"
)

type DBInstanceActionInput struct {
	Confirm          bool   `json:"confirm"`
	ExpectedRevision string `json:"expected_revision"`
	RequestID        string `json:"request_id"`
}

type DBInstanceReceipt struct {
	InstanceID int64     `json:"instance_id"`
	RequestID  string    `json:"request_id"`
	Action     string    `json:"action"`
	AcceptedAt time.Time `json:"accepted_at"`
	State      string    `json:"state"`
	Reason     string    `json:"reason,omitempty"`
}

type DBInstanceDiagnostics struct {
	Observation string             `json:"observation"`
	ObservedAt  time.Time          `json:"observed_at"`
	Revision    string             `json:"revision,omitempty"`
	Desired     *uint64            `json:"desired,omitempty"`
	Running     *int               `json:"running,omitempty"`
	Active      *int               `json:"active,omitempty"`
	Reason      string             `json:"reason,omitempty"`
	Latest      *DBInstanceReceipt `json:"latest_operation,omitempty"`
}

func dbInstanceRequestID(raw string) (pgtype.UUID, error) {
	var key pgtype.UUID
	if len(raw) != 36 || key.Scan(raw) != nil || !key.Valid || key.Bytes == [16]byte{} {
		return key, Invalid("expected a nonzero UUID request ID")
	}
	if canonical, _ := key.Value(); canonical != raw {
		return key, Invalid("expected a lowercase UUID request ID")
	}
	return key, nil
}

func decodeDBInstanceAction(raw []byte) (DBInstanceActionInput, pgtype.UUID, error) {
	var in DBInstanceActionInput
	fields := map[string]any{"confirm": &in.Confirm, "expected_revision": &in.ExpectedRevision, "request_id": &in.RequestID}
	if len(raw) > RuntimeBodyLimit || !validRuntimeUnicode(raw) || !exactObject(raw, fields) || len(fields) != 0 || !in.Confirm || len(in.ExpectedRevision) != 64 {
		return in, pgtype.UUID{}, Invalid("expected confirm:true, expected_revision and request_id")
	}
	if _, err := hex.DecodeString(in.ExpectedRevision); err != nil {
		return in, pgtype.UUID{}, Invalid("invalid database instance revision")
	}
	key, err := dbInstanceRequestID(in.RequestID)
	return in, key, err
}

func instanceRevision(orgID int64, row db.AgentDBInstancesRow, pin db.DbInstanceAssignment, r docker.DBInstanceRuntime) string {
	parts, _ := json.Marshal([]any{orgID, row.ID, row.Engine, row.Image, row.NodeHostname, row.Published, pin.NodeID, pin.Initialized, r.ServiceID, r.Version})
	sum := sha256.Sum256(parts)
	return hex.EncodeToString(sum[:])
}

func dbInstanceOperationMark(appName, request string) string {
	return "db-instance-operation:" + appName + ":" + request
}

func dbInstanceReceipt(row db.DbInstanceOperation, appName string) DBInstanceReceipt {
	key, _ := row.RequestID.Value()
	request, _ := key.(string)
	out := DBInstanceReceipt{InstanceID: row.InstanceID, RequestID: request, Action: row.Action, AcceptedAt: row.CreatedAt, State: row.State, Reason: row.Reason}
	if out.State == "accepted" && !oplock.Marked(dbInstanceOperationMark(appName, request)) {
		out.State, out.Reason = "unknown", "interrupted"
	}
	return out
}

func (s *Service) GetDBInstanceOperation(ctx context.Context, id Identity, n int64, request string) (DBInstanceReceipt, error) {
	var out DBInstanceReceipt
	if err := CheckDBInstanceAccess(id, true); err != nil {
		return out, err
	}
	key, err := dbInstanceRequestID(request)
	if err != nil {
		return out, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	row, err := s.dbInstanceRow(ctx, id, n)
	if err != nil {
		return out, err
	}
	op, err := s.q.GetDBInstanceOperation(ctx, db.GetDBInstanceOperationParams{InstanceID: n, RequestID: key})
	if errors.Is(err, pgx.ErrNoRows) {
		return out, NotFound("database instance operation not found")
	}
	if err != nil {
		return out, dbInstanceError(err)
	}
	return dbInstanceReceipt(op, row.AppName), nil
}

func (s *Service) DBInstanceDiagnostics(ctx context.Context, id Identity, n int64) (DBInstanceDiagnostics, error) {
	out := DBInstanceDiagnostics{Observation: "unavailable", ObservedAt: time.Now().UTC()}
	if err := CheckDBInstanceAccess(id, true); err != nil {
		return out, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	row, err := s.dbInstanceRow(ctx, id, n)
	if err != nil {
		return out, err
	}
	if op, err := s.q.LatestDBInstanceOperation(ctx, n); err == nil {
		receipt := dbInstanceReceipt(op, row.AppName)
		out.Latest = &receipt
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return out, dbInstanceError(err)
	}
	engine, ok := s.engine.(docker.DBInstanceEngine)
	if !ok {
		return out, nil
	}
	pin, err := s.q.GetDBInstanceAssignment(ctx, n)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return out, dbInstanceError(err)
	}
	r, err := engine.InspectDBInstance(ctx, row.AppName, pin.NodeID)
	if err != nil {
		return out, nil
	}
	out.Revision = instanceRevision(id.OrgID, row, pin, r)
	if r.ServiceID == "" {
		out.Observation = "not_deployed"
		return out, nil
	}
	out.Observation = "observed"
	out.Running, out.Active = &r.Running, &r.Active
	if r.Replicated {
		out.Desired = &r.Desired
	}
	switch {
	case r.OnWrongNode:
		out.Reason = "placement_changed"
	case strings.HasPrefix(r.UpdateState, "rollback"):
		out.Reason = "rollback"
	case r.Failed > 0:
		out.Reason = "task_rejected"
	case r.UpdateState == "paused":
		out.Reason = "update_paused"
	}
	return out, nil
}

func (s *Service) checkDBInstanceGrant(ctx context.Context, id Identity) error {
	return dbInstanceError(s.envTx(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error { return dbInstanceGrant(ctx, tx, id) }))
}

func (s *Service) RunDBInstanceOperation(ctx context.Context, id Identity, n int64, action string, raw []byte) (DBInstanceReceipt, error) {
	var zero DBInstanceReceipt
	if err := CheckDBInstanceAccess(id, true); err != nil {
		return zero, err
	}
	if action != "deploy" && action != "start" && action != "stop" {
		return zero, Invalid("unsupported database instance action")
	}
	in, key, err := decodeDBInstanceAction(raw)
	if err != nil {
		return zero, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	release, err := s.LockResourceWrite(ctx)
	if err != nil {
		return zero, err
	}
	defer release()
	if err := s.checkDBInstanceGrant(ctx, id); err != nil {
		return zero, err
	}
	row, err := s.dbInstanceRow(ctx, id, n)
	if err != nil {
		return zero, err
	}
	lookup := db.GetDBInstanceOperationParams{InstanceID: n, RequestID: key}
	replay := func() (DBInstanceReceipt, bool, error) {
		op, err := s.q.GetDBInstanceOperation(ctx, lookup)
		if errors.Is(err, pgx.ErrNoRows) {
			return zero, false, nil
		}
		if err != nil {
			return zero, false, dbInstanceError(err)
		}
		if op.Action != action || op.Revision != in.ExpectedRevision {
			return zero, false, Conflict("request ID has different operation settings")
		}
		return dbInstanceReceipt(op, row.AppName), true, nil
	}
	if receipt, found, err := replay(); found || err != nil {
		return receipt, err
	}
	deployLock, lock := oplock.DBInstanceDeploy(n), oplock.DBInstance(row.AppName)
	if !oplock.TryAcquire(deployLock) {
		return zero, Conflict("database instance busy")
	}
	defer oplock.Release(deployLock)
	if !oplock.TryAcquire(lock) {
		return zero, Conflict("database instance busy")
	}
	defer oplock.Release(lock)
	if receipt, found, err := replay(); found || err != nil {
		return receipt, err
	}
	row, err = s.dbInstanceRow(ctx, id, n)
	if err != nil {
		return zero, err
	}
	engine, ok := s.engine.(docker.DBInstanceEngine)
	if !ok || s.dbInstances == nil {
		return zero, Unavailable("database instance engine unavailable")
	}
	pin, err := s.q.GetDBInstanceAssignment(ctx, n)
	if errors.Is(err, pgx.ErrNoRows) {
		return zero, Conflict("database instance placement is not verified")
	}
	if err != nil {
		return zero, dbInstanceError(err)
	}
	if row.Published == nil || *row.Published || row.Status == "migrating" || pin.Hostname != row.NodeHostname || pin.Image != row.Image || !slices.Contains(slices.Collect(maps.Values(dbInstanceImages[row.Engine])), row.Image) {
		return zero, Conflict("database instance settings are not verified or internal")
	}
	nodeOK := func(ctx context.Context) error {
		nodes, err := s.engine.Nodes(ctx)
		if err != nil {
			return Unavailable("database instance node inventory unavailable")
		}
		node, err := selectDBInstanceNode(nodes, DBInstanceCreateInput{Placement: "node", NodeID: pin.NodeID})
		if err != nil || node.Hostname != pin.Hostname {
			return Conflict("database instance node unavailable or changed")
		}
		return nil
	}
	if err := nodeOK(ctx); err != nil {
		return zero, err
	}
	before, err := engine.InspectDBInstance(ctx, row.AppName, pin.NodeID)
	if err != nil {
		return zero, dbInstanceError(err)
	}
	if instanceRevision(id.OrgID, row, pin, before) != in.ExpectedRevision {
		return zero, Conflict("database instance revision changed")
	}
	if before.ServiceID == "" && (action != "deploy" || pin.Initialized && row.Engine == "minio") {
		return zero, Conflict("database instance service missing; target must be verified")
	}
	if before.ServiceID != "" && (!before.Replicated || before.Desired > 1 || !pin.Initialized) || before.Active > 1 || before.OnWrongNode || before.UpdateState == "updating" || before.UpdateState == "rollback_started" || action != "stop" && before.Active > before.Running {
		return zero, Conflict("database instance busy or service not verified")
	}
	spec, err := s.dbInstances.AgentInstanceSpec(ctx, n, id.OrgID, row.AppName, pin.NodeID, pin.Image)
	if err != nil {
		return zero, Conflict("database instance spec or network cannot be verified")
	}
	unmark := oplock.Mark(dbInstanceOperationMark(row.AppName, in.RequestID))
	defer unmark()
	var op db.DbInstanceOperation
	err = s.envTx(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if err := dbInstanceGrant(ctx, tx, id); err != nil {
			return err
		}
		op, err = db.New(tx).InsertDBInstanceOperation(ctx, db.InsertDBInstanceOperationParams{InstanceID: n, RequestID: key, Action: action, Revision: in.ExpectedRevision})
		return err
	})
	if err != nil {
		return zero, dbInstanceError(err)
	}
	work, stop := context.WithTimeout(context.WithoutCancel(ctx), 90*time.Second)
	defer stop()
	finish := func(state, reason string) (DBInstanceReceipt, error) {
		final, cancel := context.WithTimeout(context.WithoutCancel(work), 5*time.Second)
		defer cancel()
		op, err := s.q.FinishDBInstanceOperation(final, db.FinishDBInstanceOperationParams{InstanceID: n, RequestID: key, State: state, Reason: reason})
		if err != nil {
			return zero, Unavailable("accepted database instance operation outcome unavailable; look up the request ID")
		}
		if state == "succeeded" || state == "noop" {
			status := "running"
			if action == "stop" {
				status = "idle"
			}
			if err := s.q.UpdateDBInstanceStatus(final, db.UpdateDBInstanceStatusParams{ID: n, Status: status}); err != nil {
				slog.Warn("database instance status write failed", "instance_id", n)
			}
		}
		return dbInstanceReceipt(op, row.AppName), nil
	}
	slog.Info("database instance operation accepted", "instance_id", n, "org_id", id.OrgID, "user_id", id.UserID, "action", action, "request_id", in.RequestID, "accepted_at", op.CreatedAt)
	if action == "deploy" {
		if err := engine.EnsureDBInstanceImage(work, spec.Image, pin.NodeID); err != nil {
			return finish("failed", "image_pull_failed")
		}
	}
	if err := nodeOK(work); err != nil {
		return finish("failed", "node_unavailable")
	}
	current, err := engine.InspectDBInstance(work, row.AppName, pin.NodeID)
	if err != nil {
		return finish("failed", "observation_unavailable")
	}
	if before.ServiceID != current.ServiceID || before.Version != current.Version || before.Active != current.Active || before.RunningTaskID != current.RunningTaskID {
		return finish("failed", "target_changed")
	}
	if err := s.checkDBInstanceGrant(work, id); err != nil {
		return finish("failed", "grant_unavailable")
	}
	if err := engine.PrepareDBInstanceVolume(work, row.AppName, pin.NodeID, !pin.Initialized && before.ServiceID == ""); err != nil {
		return finish("failed", "data_volume_unverified")
	}
	if !pin.Initialized {
		if err := s.q.MarkDBInstanceInitialized(work, n); err != nil {
			return finish("failed", "data_volume_unverified")
		}
	}
	if err := s.checkDBInstanceGrant(work, id); err != nil {
		return finish("failed", "grant_unavailable")
	}
	if err := engine.ApplyDBInstance(work, spec, current, action); err != nil {
		switch {
		case errors.Is(err, docker.ErrDBAlreadyDesired):
			return finish("noop", "")
		case errors.Is(err, docker.ErrDBServiceChanged):
			return finish("failed", "target_changed")
		default:
			return finish("unknown", "apply_unconfirmed")
		}
	}
	tick := time.NewTicker(350 * time.Millisecond)
	defer tick.Stop()
	for {
		if observed, err := engine.InspectDBInstance(work, row.AppName, pin.NodeID); err == nil {
			if observed.OnWrongNode || before.ServiceID != "" && observed.ServiceID != before.ServiceID {
				return finish("unknown", "target_changed")
			}
			if action == "deploy" && (strings.HasPrefix(observed.UpdateState, "rollback") || observed.UpdateState == "paused") {
				return finish("failed", "rollout_failed")
			}
			settled := observed.ServiceID != "" && observed.Replicated && observed.UpdateState != "updating" && observed.Active == 1 && observed.Desired == 1 && observed.Running == 1 && (action != "deploy" || !slices.Contains(before.TaskIDs, observed.RunningTaskID))
			if action == "stop" {
				settled = observed.ServiceID != "" && observed.Replicated && observed.Desired == 0 && observed.Active == 0
			}
			if settled && nodeOK(work) == nil {
				return finish("succeeded", "")
			}
		}
		select {
		case <-work.Done():
			return finish("unknown", "observation_timeout")
		case <-tick.C:
		}
	}
}
