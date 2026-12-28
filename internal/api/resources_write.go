package api

import (
	"context"

	"github.com/jackc/pgx/v5"
	db "github.com/proshik/krill/internal/database/gen"
)

func (s *Service) SaveResources(ctx context.Context, id Identity, ref string, raw []byte) (RuntimeSaved, error) {
	if err := CheckRuntimeAccess(id, "resources"); err != nil {
		return RuntimeSaved{}, err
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
		return RuntimeSaved{}, Invalid("expected a revision and at least one resource setting")
	}
	out, err := s.conditionalSettings(ctx, id, ref, "resources", runtimeChange{expected: expected, save: c.save})
	return out.RuntimeSaved, err
}

func (c ResourceChange) save(ctx context.Context, q *db.Queries, a db.Application) error {
	return c.SaveAdvanced(ctx, q, advancedSettings(a))
}

// A grant can expire while reading the body. Release row locks before
// acquiring process-local reservations or the gateway fence.
func (s *Service) preflightAppTarget(ctx context.Context, id Identity, selector db.LockResourceTargetsParams) (int64, error) {
	var target int64
	err := s.dep.WithConfigTx(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
		var err error
		target, err = lockResourceTarget(ctx, tx, id, selector)
		return err
	})
	return target, runtimeError(err)
}

func lockResourceTarget(ctx context.Context, tx pgx.Tx, id Identity, selector db.LockResourceTargetsParams) (int64, error) {
	if err := lockRuntimeGrant(ctx, tx, id); err != nil {
		return 0, err
	}
	ids, err := db.New(tx).LockResourceTargets(ctx, selector)
	if err != nil {
		return 0, err
	}
	if err := lockRuntimeGrant(ctx, tx, id); err != nil {
		return 0, err
	}
	if err := checkAppMatches(len(ids)); err != nil {
		return 0, err
	}
	return ids[0], nil
}

func recheckAppTarget(ctx context.Context, tx pgx.Tx, id Identity, selector db.LockResourceTargetsParams, appID int64) error {
	if err := lockRuntimeGrant(ctx, tx, id); err != nil || selector.ByID {
		return err
	}
	// We already hold the tenant chain. Locking a new namesake here could
	// deadlock with a preflight that locked the two apps in ID order.
	matches, err := db.New(tx).ApplicationsByExactPath(ctx, db.ApplicationsByExactPathParams{
		OrgID: selector.OrgID, ProjectName: selector.ProjectName, EnvName: selector.EnvName, AppName: selector.AppName,
	})
	if err != nil {
		return err
	}
	if err := checkAppMatches(len(matches)); err != nil {
		return err
	}
	if matches[0].ID != appID {
		return Conflict("application changed; read the application again")
	}
	return nil
}
