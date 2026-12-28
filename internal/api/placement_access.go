package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/proshik/krill/internal/oplock"
)

func (s *Service) AppPlacement(ctx context.Context, id Identity, ref string, raw []byte) (PlacementResult, error) {
	if err := CheckRuntimeAccess(id, "placement"); err != nil {
		return PlacementResult{}, err
	}
	if ref == "" && (len(raw) > RuntimeBodyLimit || !validRuntimeUnicode(raw) || !exactObject(raw, map[string]any{"app": &ref})) {
		return PlacementResult{}, Invalid("expected an application reference")
	}
	return s.placement(ctx, id, ref, nil, "")
}

func (s *Service) SavePlacement(ctx context.Context, id Identity, ref string, raw []byte) (PlacementResult, error) {
	if err := CheckRuntimeAccess(id, "placement"); err != nil {
		return PlacementResult{}, err
	}
	var change PlacementChange
	var expected string
	fields := map[string]any{"mode": &change.Mode, "node_ids": &change.NodeIDs, "expected_revision": &expected}
	if ref == "" {
		fields["app"] = &ref
	}
	if len(raw) > RuntimeBodyLimit || !validRuntimeUnicode(raw) || !exactObject(raw, fields) || len(fields) != 0 || expected == "" {
		return PlacementResult{}, Invalid("expected mode, node_ids and expected_revision from placement")
	}
	return s.placement(ctx, id, ref, &change, expected)
}

// Bind the runtime precondition to the choices actually offered, not Docker's list order.
func placementRevision(runtime string, eligible []string) string {
	sum := sha256.Sum256([]byte(runtime + "\x00" + strings.Join(eligible, "\x00")))
	return hex.EncodeToString(sum[:])
}

func (s *Service) placement(ctx context.Context, id Identity, ref string, change *PlacementChange, expected string) (PlacementResult, error) {
	var out PlacementResult
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	selector, err := parseAppRef(id.OrgID, ref)
	if err != nil {
		return out, err
	}
	if change != nil {
		target, err := s.preflightAppTarget(ctx, id, selector)
		if err != nil {
			return out, err
		}
		key := oplock.AppPlacement(target)
		if !oplock.TryAcquire(key) {
			return out, ErrPlacementBusy
		}
		defer oplock.Release(key)
		out.ID = target
	}
	release, err := s.LockResourceWrite(ctx)
	if err != nil {
		return PlacementResult{}, err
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
		if change != nil && out.ID != appID {
			return Conflict("application changed; read placement again")
		}
		out.ID = appID
		for _, stmt := range []string{
			`SELECT id FROM app_volumes WHERE application_id=$1 ORDER BY id FOR SHARE`,
			`SELECT id FROM app_ports WHERE application_id=$1 ORDER BY id FOR SHARE`,
			`SELECT id FROM domains WHERE application_id=$1 ORDER BY id FOR SHARE`,
		} {
			if _, err := tx.Exec(ctx, stmt, appID); err != nil {
				return err
			}
		}
		if err := CheckResourceIngress(ctx, q, appID); err != nil {
			return err
		}
		nodes, err := loadPlacementNodes(ctx, s.engine, false)
		if err != nil {
			return err
		}
		out.EligibleNodeIDs = make([]string, 0, len(nodes.Eligible))
		for _, n := range nodes.Eligible {
			out.EligibleNodeIDs = append(out.EligibleNodeIDs, n.ID)
		}
		slices.Sort(out.EligibleNodeIDs)
		if err := recheckAppTarget(ctx, tx, id, selector, appID); err != nil {
			return err
		}
		rev, err := runtimeRevision(ctx, tx, appID)
		if err != nil {
			return err
		}
		out.Revision = placementRevision(rev, out.EligibleNodeIDs)
		if change == nil {
			current, err := q.GetApplicationPlacement(ctx, appID)
			if err != nil {
				return err
			}
			out.Mode = current.PlacementMode
			out.NodeIDs = []string{}
			if current.PlacementNodes != "" {
				out.NodeIDs = strings.Split(current.PlacementNodes, ",")
			}
			return nil
		}
		if out.Revision != expected {
			return Conflict("placement revision changed; read placement again")
		}
		if err := change.Save(ctx, q, s.dep, appID, nodes); err != nil {
			return err
		}
		out.PlacementChange = *change
		rev, err = runtimeRevision(ctx, tx, appID)
		if err != nil {
			return err
		}
		out.Revision = placementRevision(rev, out.EligibleNodeIDs)
		return nil
	})
	if err != nil {
		return PlacementResult{}, runtimeError(err)
	}
	if change != nil {
		labels := reconcilePlacementLabels(ctx, s.engine, out.ID, out.NodeIDs, false)
		out.LabelSync = &labels
	}
	return out, nil
}
