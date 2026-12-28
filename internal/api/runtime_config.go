package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/oplock"
)

type RuntimeSaved struct {
	ID       int64  `json:"id"`
	Revision string `json:"revision"`
}

type runtimeSnapshot struct {
	app      db.Application
	ports    []db.AppPort
	volumes  []db.AppVolume
	revision string
}

// Hash row identities and versions, never the values of low-entropy secrets.
// A status update can also invalidate the precondition. Child writes do not
// touch applications.updated_at, and an owner edit retains the volume ID.
func runtimeRevision(ctx context.Context, tx pgx.Tx, id int64) (string, error) {
	var versions string
	err := tx.QueryRow(ctx, `SELECT json_build_array(a.id, a.xmin::text, extract(epoch from a.updated_at),
 (SELECT json_agg(json_build_array(id,xmin::text) ORDER BY id) FROM app_volumes WHERE application_id=a.id),
 (SELECT json_agg(json_build_array(id,xmin::text) ORDER BY id) FROM app_ports WHERE application_id=a.id))::text
 FROM applications a WHERE a.id=$1`, id).Scan(&versions)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(versions))
	return hex.EncodeToString(sum[:]), nil
}

// RuntimeDraft reads the editor's fields and precondition together. Call in a
// repeatable-read snapshot or after locking the app and its runtime children.
func RuntimeDraft(ctx context.Context, tx pgx.Tx, id int64) (db.Application, string, error) {
	app, err := db.New(tx).GetApplication(ctx, id)
	if err != nil {
		return db.Application{}, "", err
	}
	revision, err := runtimeRevision(ctx, tx, id)
	return app, revision, err
}

func (s *Service) runtimeSnapshot(ctx context.Context, app db.Application) (runtimeSnapshot, error) {
	snap := runtimeSnapshot{app: app}
	load := func(q *db.Queries) error {
		var err error
		snap.ports, err = q.ListAppPorts(ctx, app.ID)
		if err != nil {
			return err
		}
		snap.volumes, err = q.ListVolumesByApplication(ctx, app.ID)
		return err
	}
	err := s.dep.WithConfigTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		var err error
		snap.app, snap.revision, err = RuntimeDraft(ctx, tx, app.ID)
		if err != nil {
			return err
		}
		return load(q)
	})
	if errors.Is(err, deploy.ErrConfigTransactionsUnavailable) {
		err = load(s.q)
	}
	return snap, err
}

func CheckRuntimeAccess(id Identity, section string) error {
	if section == "env-batch" {
		return requireWrite(id)
	}
	if !id.CanOperateLink() {
		return Forbidden("live operator rights required")
	}
	return nil
}

// The authenticated role may have changed while the body or a lock was pending.
func lockRuntimeGrant(ctx context.Context, tx pgx.Tx, id Identity) error {
	var allowed bool
	err := tx.QueryRow(ctx, `WITH grants AS MATERIALIZED (
 SELECT t.expires_at FROM api_tokens t JOIN users u ON u.id=t.user_id
 JOIN members m ON m.user_id=t.user_id AND m.organization_id=t.org_id
 WHERE t.id=$1 AND t.user_id=$2 AND t.org_id=$3 AND t.level=$4
 AND (t.level<>'operator' OR u.is_admin) AND m.role IN ('owner','admin') FOR SHARE OF t,u,m
 ) SELECT EXISTS (SELECT 1 FROM grants WHERE expires_at IS NULL OR expires_at>clock_timestamp())`, id.TokenID, id.UserID, id.OrgID, string(id.Level)).Scan(&allowed)
	if err != nil {
		return err
	}
	if !allowed {
		return Forbidden("application settings access expired")
	}
	return nil
}

func runtimeError(err error) error {
	if err == nil {
		return nil
	}
	var public *Error
	var pg *pgconn.PgError
	switch {
	case errors.As(err, &public):
		return public
	case errors.Is(err, pgx.ErrNoRows):
		return NotFound("application setting not found")
	case errors.As(err, &pg) && pg.Code == "23505":
		return Conflict("port, volume name or mount path already taken")
	case errors.Is(err, deploy.ErrConfigTransactionsUnavailable):
		return Unavailable("runtime settings unavailable")
	default:
		return fmt.Errorf("application settings transaction failed (%T)", err)
	}
}

const PortReservationLock = "app-port-reservations"

// Only host ports are global. A metrics endpoint reserves a container port
// on its own app, even while label synchronization is waiting on Docker.
func ContainerPortLock(appID int64) string { return fmt.Sprintf("app-container-ports:%d", appID) }

func (s *Service) SaveRuntime(ctx context.Context, id Identity, ref, section string, raw []byte) (RuntimeSaved, error) {
	var out RuntimeSaved
	if err := CheckRuntimeAccess(id, section); err != nil {
		return out, err
	}
	change, err := s.decodeRuntime(raw, &ref, section)
	if err != nil {
		return out, err
	}
	result, err := s.conditionalSettings(ctx, id, ref, section, change)
	return result.RuntimeSaved, err
}

func (s *Service) conditionalSettings(ctx context.Context, id Identity, ref, section string, change runtimeChange) (PlacementResult, error) {
	var out PlacementResult
	if s.ingressRead != nil || s.ingressDeploy != nil {
		return out, &Error{Code: CodeIngressLocked, Message: IngressGatewayLockedMessage}
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	selector, err := parseAppRef(id.OrgID, ref)
	if err != nil {
		return out, err
	}
	target, err := s.preflightAppTarget(ctx, id, selector)
	if err != nil {
		return out, err
	}
	// The panel can be doing remote work under a reservation. Never wait for
	// one while holding the global gateway fence.
	var locks []string
	switch {
	case section == "volumes" || change.placement != nil:
		locks = []string{oplock.AppPlacement(target)}
	case section == "ports":
		locks = []string{ContainerPortLock(target), PortReservationLock}
	case section == "env-batch":
		locks = []string{EnvReservationLock(target)}
	}
	for _, lock := range locks {
		if !oplock.TryAcquire(lock) {
			if change.placement != nil {
				return out, ErrPlacementBusy
			}
			return out, Conflict("settings busy; read app config again")
		}
		defer oplock.Release(lock)
	}
	release, err := s.LockResourceWrite(ctx)
	if err != nil {
		return out, err
	}
	defer release()
	err = s.dep.WithConfigTx(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
		appID, err := lockResourceTarget(ctx, tx, id, selector)
		if err != nil {
			return err
		}
		if appID != target {
			return Conflict("application changed; read the application again")
		}
		if err := LockSettingsChildren(ctx, tx, appID, section); err != nil {
			return err
		}
		if err := recheckAppTarget(ctx, tx, id, selector, appID); err != nil {
			return err
		}
		q := s.q.WithTx(tx)
		if err := CheckResourceIngress(ctx, q, appID); err != nil {
			return err
		}
		current, err := q.GetApplication(ctx, appID)
		if err != nil {
			return err
		}
		out.ID = appID
		var nodes PlacementNodes
		if section == "placement" {
			nodes, err = loadPlacementNodes(ctx, s.engine, false)
			if checkErr := recheckAppTarget(ctx, tx, id, selector, appID); checkErr != nil {
				return checkErr
			}
			if err != nil {
				return err
			}
			out.loadSelection(current, nodes)
		}
		if err := out.readRevision(ctx, tx); err != nil {
			return err
		}
		if section == "placement" && change.placement == nil {
			return nil
		}
		if out.Revision != change.expected {
			if change.placement != nil {
				return Conflict("placement revision changed; read placement again")
			}
			return Conflict("runtime revision changed; read app config again")
		}
		if change.placement != nil {
			err = change.placement.Save(ctx, q, s.dep, appID, nodes)
			out.PlacementChange = *change.placement
		} else {
			err = change.save(ctx, q, current)
		}
		if err == nil {
			err = out.readRevision(ctx, tx)
		}
		// Owner discovery can wait even on refusal. Recheck before disclosing
		// a public result, but never query an aborted database transaction.
		if _, public := errors.AsType[*Error](err); err == nil || public {
			if checkErr := recheckAppTarget(ctx, tx, id, selector, appID); checkErr != nil {
				return checkErr
			}
		}
		return err
	})
	if err != nil {
		return PlacementResult{}, runtimeError(err)
	}
	if change.placement != nil {
		labels := reconcilePlacementLabels(ctx, s.engine, out.ID, out.NodeIDs, false)
		out.LabelSync = &labels
	}
	return out, nil
}

func LockSettingsChildren(ctx context.Context, tx pgx.Tx, appID int64, section string) error {
	// The app lock fences child inserts. Runtime edits also need FOR UPDATE
	// on existing children to fence FK inserts such as backup schedules.
	lock := " FOR UPDATE"
	if section == "resources" || section == "placement" {
		lock = " FOR SHARE"
	}
	for _, stmt := range []string{
		`SELECT id FROM app_volumes WHERE application_id=$1 ORDER BY id` + lock,
		`SELECT id FROM app_ports WHERE application_id=$1 ORDER BY id` + lock,
		`SELECT id FROM domains WHERE application_id=$1 ORDER BY id FOR SHARE`,
	} {
		if _, err := tx.Exec(ctx, stmt, appID); err != nil {
			return err
		}
	}
	return nil
}
