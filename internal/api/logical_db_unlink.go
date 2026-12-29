package api

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/oplock"
)

type UnlinkInput struct {
	LinkID   int64  `json:"link_id"`
	Var      string `json:"var"`
	Field    string `json:"field"`
	Scheme   string `json:"scheme"`
	Kind     string `json:"kind"`
	TargetID int64  `json:"target_id"`
	Confirm  bool   `json:"confirm"`
}

type Unlinked struct {
	AppID  int64 `json:"app_id"`
	LinkID int64 `json:"link_id"`
}

func (s *Service) UnlinkDatabase(ctx context.Context, id Identity, ref string, raw []byte) (Unlinked, error) {
	if err := CheckDatabaseOperator(id); err != nil {
		return Unlinked{}, err
	}
	var in UnlinkInput
	fields := map[string]any{
		"link_id": &in.LinkID, "var": &in.Var, "field": &in.Field, "scheme": &in.Scheme,
		"kind": &in.Kind, "target_id": &in.TargetID, "confirm": &in.Confirm,
	}
	if ref == "" {
		fields["app"] = &ref
	}
	if len(raw) > RuntimeBodyLimit || !validRuntimeUnicode(raw) || !exactObject(raw, fields) || len(fields) != 0 ||
		!in.Confirm || in.LinkID <= 0 || in.TargetID <= 0 || (in.Kind != "server" && in.Kind != "database") || in.Var == "" || in.Field == "" {
		return Unlinked{}, Invalid("expected the exact database binding and confirm:true")
	}
	selector, err := parseAppRef(id.OrgID, ref)
	if err != nil {
		return Unlinked{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var observed db.GetApplicationChainRow
	// Release preflight row locks before acquiring process reservations and
	// the gateway fence. Neither a path nor a variable identifies a binding.
	err = s.envTx(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
		var err error
		observed, err = lockBinding(ctx, tx, id, selector, in)
		return err
	})
	if err != nil {
		return Unlinked{}, runtimeError(err)
	}
	keys := []string{oplock.CloneProject(observed.ProjectID), EnvReservationLock(observed.AppID)}
	if in.Kind == "database" {
		keys = append(keys, oplock.LogicalDB(in.TargetID))
	}
	for _, key := range keys {
		if !oplock.TryAcquire(key) {
			return Unlinked{}, Conflict("database binding busy; read links again")
		}
		defer oplock.Release(key)
	}
	release, err := s.LockResourceWrite(ctx)
	if err != nil {
		return Unlinked{}, err
	}
	defer release()
	err = s.envTx(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
		current, err := lockBinding(ctx, tx, id, selector, in)
		if err != nil {
			return err
		}
		if current != observed {
			return Conflict("application changed; read links again")
		}
		q := db.New(tx)
		if _, err = tx.Exec(ctx, `SELECT id FROM domains WHERE application_id=$1 ORDER BY id FOR SHARE`, current.AppID); err != nil {
			return err
		}
		if err := CheckResourceIngress(ctx, q, current.AppID); err != nil {
			return err
		}
		args := db.UnlinkAppDatabaseParams{AppID: current.AppID, LinkID: in.LinkID, VarName: in.Var, Field: in.Field, Scheme: in.Scheme}
		if in.Kind == "database" {
			args.LogicalDatabaseID = &in.TargetID
		} else {
			args.InstanceID = &in.TargetID
		}
		n, err := q.UnlinkAppDatabase(ctx, args)
		if err != nil {
			return err
		}
		if err := recheckAppTarget(ctx, tx, id, selector, current.AppID); err != nil {
			return err
		}
		if n != 1 {
			return Conflict("database binding changed; read links again")
		}
		return nil
	})
	if err != nil {
		return Unlinked{}, runtimeError(err)
	}
	return Unlinked{AppID: observed.AppID, LinkID: in.LinkID}, nil
}

func lockBinding(ctx context.Context, tx pgx.Tx, id Identity, selector db.LockResourceTargetsParams, in UnlinkInput) (db.GetApplicationChainRow, error) {
	var chain db.GetApplicationChainRow
	appID, err := lockResourceTarget(ctx, tx, id, selector)
	if err != nil {
		return chain, err
	}
	q := db.New(tx)
	chain, err = q.GetApplicationChain(ctx, appID)
	if err != nil {
		return chain, err
	}
	l, err := q.LockAppDBLink(ctx, db.LockAppDBLinkParams{AppID: appID, LinkID: in.LinkID})
	var kind string
	var target int64
	if err == nil {
		if l.LogicalDatabaseID != nil {
			kind = "database"
			err = tx.QueryRow(ctx, `SELECT d.id FROM logical_databases d JOIN db_instances i ON i.id=d.instance_id
 WHERE d.id=$1 AND d.environment_id=$2 AND i.organization_id=$3 AND i.engine='postgres' FOR SHARE OF d,i`, *l.LogicalDatabaseID, chain.EnvID, id.OrgID).Scan(&target)
		} else {
			kind = "server"
			err = tx.QueryRow(ctx, `SELECT id FROM db_instances WHERE id=$1 AND organization_id=$2 AND engine<>'postgres' FOR SHARE`, l.InstanceID, id.OrgID).Scan(&target)
		}
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return chain, err
	}
	if check := recheckAppTarget(ctx, tx, id, selector, appID); check != nil {
		return chain, check
	}
	if err != nil {
		return chain, NotFound("database binding not found")
	}
	if kind != in.Kind || target != in.TargetID || l.VarName != in.Var || l.Field != in.Field || l.Scheme != in.Scheme {
		return chain, Conflict("database binding changed; read links again")
	}
	return chain, nil
}
