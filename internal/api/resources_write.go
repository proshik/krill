package api

import (
	"context"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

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
	ref = strings.TrimSpace(ref)
	selector := db.LockResourceTargetsParams{OrgID: id.OrgID}
	if n, err := strconv.ParseInt(ref, 10, 64); err == nil {
		selector.ByID, selector.AppID = true, n
	} else {
		parts := strings.Split(ref, "/")
		if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" || !utf8.ValidString(ref) || strings.ContainsRune(ref, 0) {
			return out, Invalid("expected an app ID or project/environment/app")
		}
		selector.ProjectName, selector.EnvName, selector.AppName = parts[0], parts[1], parts[2]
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
		// Another project can acquire the same display name during a lock wait.
		if !selector.ByID {
			if _, err := lockResourceTarget(ctx, q, selector); err != nil {
				return err
			}
		}
		if err := lockRuntimeGrant(ctx, tx, id); err != nil {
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

func lockResourceTarget(ctx context.Context, q *db.Queries, selector db.LockResourceTargetsParams) (int64, error) {
	ids, err := q.LockResourceTargets(ctx, selector)
	if err != nil {
		return 0, err
	}
	switch len(ids) {
	case 0:
		return 0, NotFound("application not found")
	case 1:
		return ids[0], nil
	default:
		return 0, Invalid("ambiguous application path; use the numeric application id")
	}
}
