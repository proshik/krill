package api

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	db "github.com/proshik/krill/internal/database/gen"
)

func (s *Service) SaveResources(ctx context.Context, id Identity, ref string, raw []byte) (RuntimeSaved, error) {
	var out RuntimeSaved
	if err := CheckRuntimeAccess(id, "resources"); err != nil {
		return out, err
	}
	var c ResourceChange
	var expected string
	fields := map[string]any{
		"expected_revision": &expected,
		"memory_limit":      &c.MemoryLimit, "cpu_limit": &c.CPULimit, "replicas": &c.Replicas,
		"restart_condition": &c.RestartCondition, "restart_max_attempts": &c.RestartMaxAttempts,
	}
	if ref == "" {
		fields["app"] = &ref
	}
	if len(raw) > RuntimeBodyLimit || !validRuntimeUnicode(raw) || !exactObject(raw, fields) || expected == "" || c == (ResourceChange{}) {
		return out, Invalid("expected a revision and at least one resource setting")
	}
	selector, err := parseAppRef(id.OrgID, ref)
	if err != nil {
		return out, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	release, err := s.LockResourceWrite(ctx)
	if err != nil {
		return out, err
	}
	defer release()
	err = s.dep.WithConfigTx(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if err := lockRuntimeGrant(ctx, tx, id); err != nil {
			return err
		}
		q := s.q.WithTx(tx)
		appID, err := lockResourceTarget(ctx, q, selector)
		if err != nil {
			return err
		}
		// The app lock fences FK inserts, not edits of existing children.
		for _, stmt := range []string{
			`SELECT id FROM app_volumes WHERE application_id=$1 ORDER BY id FOR SHARE`,
			`SELECT id FROM app_ports WHERE application_id=$1 ORDER BY id FOR SHARE`,
			`SELECT id FROM domains WHERE application_id=$1 ORDER BY id FOR SHARE`,
		} {
			if _, err := tx.Exec(ctx, stmt, appID); err != nil {
				return err
			}
		}
		if err := recheckAppTarget(ctx, tx, id, selector, appID); err != nil {
			return err
		}
		if err := CheckResourceIngress(ctx, q, appID); err != nil {
			return err
		}
		rev, err := runtimeRevision(ctx, tx, appID)
		if err != nil {
			return err
		}
		if rev != expected {
			return Conflict("runtime revision changed; read app config again")
		}
		a, err := q.GetApplication(ctx, appID)
		if err != nil {
			return err
		}
		if err := c.SaveAdvanced(ctx, q, db.UpdateApplicationAdvancedParams{
			ID: a.ID, Command: a.Command, PredeployCommand: a.PredeployCommand,
			MemoryLimit: a.MemoryLimit, CpuLimit: a.CpuLimit, Replicas: a.Replicas,
			RestartCondition: a.RestartCondition, RestartMaxAttempts: a.RestartMaxAttempts,
			HealthcheckCmd: a.HealthcheckCmd, HealthcheckInterval: a.HealthcheckInterval,
			HealthcheckTimeout: a.HealthcheckTimeout, HealthcheckRetries: a.HealthcheckRetries,
			HealthcheckStartPeriod: a.HealthcheckStartPeriod,
		}); err != nil {
			return err
		}
		out.ID = appID
		out.Revision, err = runtimeRevision(ctx, tx, appID)
		return err
	})
	if err != nil {
		return RuntimeSaved{}, runtimeError(err)
	}
	return out, nil
}

// A grant can expire while reading the body. Release row locks before
// acquiring process-local reservations or the gateway fence.
func (s *Service) preflightAppTarget(ctx context.Context, id Identity, selector db.LockResourceTargetsParams) (int64, error) {
	var target int64
	err := s.dep.WithConfigTx(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if err := lockRuntimeGrant(ctx, tx, id); err != nil {
			return err
		}
		var err error
		target, err = lockResourceTarget(ctx, s.q.WithTx(tx), selector)
		return err
	})
	return target, runtimeError(err)
}

func lockResourceTarget(ctx context.Context, q *db.Queries, selector db.LockResourceTargetsParams) (int64, error) {
	ids, err := q.LockResourceTargets(ctx, selector)
	if err != nil {
		return 0, err
	}
	if err := checkAppMatches(len(ids)); err != nil {
		return 0, err
	}
	return ids[0], nil
}

// Another project can acquire the same display name during a lock wait.
func recheckAppTarget(ctx context.Context, tx pgx.Tx, id Identity, selector db.LockResourceTargetsParams, appID int64) error {
	if err := lockRuntimeGrant(ctx, tx, id); err != nil || selector.ByID {
		return err
	}
	current, err := lockResourceTarget(ctx, db.New(tx), selector)
	if err != nil {
		return err
	}
	if current != appID {
		return Conflict("application changed; read the application again")
	}
	return lockRuntimeGrant(ctx, tx, id)
}
