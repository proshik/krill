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
		snap.app, err = q.GetApplication(ctx, app.ID)
		if err != nil {
			return err
		}
		snap.revision, err = runtimeRevision(ctx, tx, app.ID)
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
	if s.ingressRead != nil || s.ingressDeploy != nil {
		return out, &Error{Code: CodeIngressLocked, Message: IngressGatewayLockedMessage}
	}
	change, err := decodeRuntime(raw, &ref, section)
	if err != nil {
		return out, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	app, err := s.lookupApp(ctx, id, ref, true)
	if err != nil {
		return out, err
	}
	// Never hold the global gateway fence while waiting for a placement or
	// reservation (the panel may be doing remote work under that lock).
	var locks []string
	switch section {
	case "volumes":
		locks = []string{oplock.AppPlacement(app.ID)}
	case "ports":
		locks = []string{ContainerPortLock(app.ID), PortReservationLock}
	case "env-batch":
		locks = []string{EnvReservationLock(app.ID)}
	}
	for _, lock := range locks {
		if !oplock.TryAcquire(lock) {
			return out, Conflict("settings busy; read app config again")
		}
		defer oplock.Release(lock)
	}
	if s.domainWriteLock != nil {
		release, err := s.domainWriteLock(ctx)
		if err != nil {
			return out, &Error{Code: CodeIngressLocked, Message: "gateway ownership could not be verified"}
		}
		defer release()
	}
	err = s.dep.WithConfigTx(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		if _, err := q.LockApplicationRow(ctx, app.ID); err != nil {
			return err
		}
		chain, err := q.GetApplicationChain(ctx, app.ID)
		if err != nil {
			return err
		}
		if chain.OrgID != id.OrgID {
			return NotFound("application not found")
		}
		// The parent lock fences FK inserts. Lock existing children separately
		// before reading their versions. FOR UPDATE also fences backup FK inserts.
		for _, stmt := range []string{
			`SELECT id FROM app_volumes WHERE application_id=$1 ORDER BY id FOR UPDATE`,
			`SELECT id FROM app_ports WHERE application_id=$1 ORDER BY id FOR UPDATE`,
			`SELECT id FROM domains WHERE application_id=$1 ORDER BY id FOR SHARE`,
		} {
			if _, err := tx.Exec(ctx, stmt, app.ID); err != nil {
				return err
			}
		}
		if err := lockRuntimeGrant(ctx, tx, id); err != nil {
			return err
		}
		domains, err := q.ListDomainsByApplication(ctx, app.ID)
		if err != nil {
			return err
		}
		for _, d := range domains {
			if d.ViaRelay {
				return &Error{Code: CodeIngressLocked, Message: IngressGatewayLockedMessage}
			}
		}
		rev, err := runtimeRevision(ctx, tx, app.ID)
		if err != nil {
			return err
		}
		if rev != change.expected {
			return Conflict("runtime revision changed; read app config again")
		}
		current, err := q.GetApplication(ctx, app.ID)
		if err != nil {
			return err
		}
		if err := change.save(ctx, q, current); err != nil {
			return err
		}
		out.ID = app.ID
		out.Revision, err = runtimeRevision(ctx, tx, app.ID)
		return err
	})
	if err != nil {
		return RuntimeSaved{}, runtimeError(err)
	}
	return out, nil
}
