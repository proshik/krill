package hostshare

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/traefik"
)

var (
	ErrAssignmentCommitUnknown = errors.New("domain assignment outcome is unknown")
	ErrAssignmentMixedCase     = errors.New("host has a legacy assignment with different casing")
	ErrAssignmentRedirect      = errors.New("paths cannot change while the domain redirects")
	ErrAssignmentPrimary       = errors.New("the primary or last domain cannot be removed")
)

func AssignmentSnapshot(ctx context.Context, tx pgx.Tx, appID int64, host string) (Settings, error) {
	return settingsSnapshot(ctx, tx, appID, host)
}

func (s *Store) AssignmentTx(ctx context.Context, opts pgx.TxOptions, fn func(pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, s.pool, opts, fn)
}

type AssignmentEdit struct {
	Host     string
	DomainID int64
	Revision string
	Paths    []string
	Exposure *bool
	Detach   bool
}

func (s *Store) EditAssignment(ctx context.Context, appID int64, in AssignmentEdit, chain func(pgx.Tx) error, authorize func(pgx.Tx, bool) error) (EditResult, error) {
	var out EditResult
	awaitingCommit := false
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := lockKeys(ctx, tx, []string{fmt.Sprintf("krill.domain-primary:%d", appID), hostLockKey(in.Host)}); err != nil {
			return err
		}
		if err := authorize(tx, false); err != nil {
			return err
		}
		if err := chain(tx); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT id FROM domains WHERE application_id=$1 OR lower(host)=lower($2) ORDER BY id FOR UPDATE`, appID, in.Host); err != nil {
			return err
		}
		if err := authorize(tx, true); err != nil {
			return err
		}
		if err := chain(tx); err != nil {
			return err
		}
		current, err := settingsSnapshot(ctx, tx, appID, in.Host)
		if err != nil {
			return err
		}
		if current.Domain.ID != in.DomainID || current.Revision != in.Revision {
			return ErrStaleDomain
		}
		if err := reservedErr(ctx, q, in.Host); err != nil {
			return err
		}
		var mixed bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM domains WHERE lower(host)=lower($1) AND host<>$1)`, in.Host).Scan(&mixed); err != nil {
			return err
		}
		if mixed {
			return ErrAssignmentMixedCase
		}
		if current.viaRelay {
			return ErrViaRelayUnavailable
		}
		out.Settings = current
		switch {
		case in.Detach:
			var hasPrimary bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM domains WHERE application_id=$1 AND id<>$2 AND is_primary AND host=$3)`, appID, in.DomainID, current.PrimaryHost).Scan(&hasPrimary); err != nil {
				return err
			}
			if current.Domain.IsPrimary || !hasPrimary {
				return ErrAssignmentPrimary
			}
			tag, err := tx.Exec(ctx, `DELETE FROM domains WHERE application_id=$1 AND id=$2 AND NOT is_primary`, appID, in.DomainID)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return ErrStaleDomain
			}
			out.Changed = true
		case current.Domain.RedirectToPrimary:
			return ErrAssignmentRedirect
		case in.Exposure != nil:
			if *in.Exposure {
				if err := checkAssignmentPaths(ctx, q, in.Host, in.DomainID, nil); err != nil {
					return err
				}
			}
			if current.Domain.Exposed != *in.Exposure {
				out.Changed = true
				if err := q.UpdateDomainExposure(ctx, db.UpdateDomainExposureParams{ID: in.DomainID, Exposed: *in.Exposure, Paths: current.Domain.Paths}); err != nil {
					return err
				}
			}
		default:
			if err := checkAssignmentPaths(ctx, q, in.Host, in.DomainID, &in.Paths); err != nil {
				return err
			}
			if !slices.Equal(AssignmentPaths(current.Domain), in.Paths) {
				out.Changed = true
				if _, err := tx.Exec(ctx, `UPDATE domains SET paths=$3 WHERE application_id=$1 AND id=$2`, appID, in.DomainID, strings.Join(in.Paths, "\n")); err != nil {
					return err
				}
			}
		}
		if out.Changed && !in.Detach {
			out.Settings, err = settingsSnapshot(ctx, tx, appID, in.Host)
			if err != nil {
				return err
			}
		}
		if err := authorize(tx, false); err != nil {
			return err
		}
		if err := chain(tx); err != nil {
			return err
		}
		awaitingCommit = out.Changed
		return nil
	})
	if err != nil {
		if awaitingCommit && !errors.Is(err, pgx.ErrTxCommitRollback) {
			return EditResult{}, ErrAssignmentCommitUnknown
		}
		return EditResult{}, err
	}
	return out, nil
}

func checkAssignmentPaths(ctx context.Context, q *db.Queries, host string, domainID int64, replacement *[]string) error {
	rows, err := q.ListDomainClaimsByHost(ctx, host)
	if err != nil {
		return err
	}
	all := claims(rows)
	index := slices.IndexFunc(all, func(c Claim) bool { return c.DomainID == domainID })
	if index < 0 {
		return ErrStaleDomain
	}
	candidate := all[index]
	if replacement != nil {
		candidate.Paths = *replacement
	}
	return Check(all, candidate)
}

func AssignmentPaths(d db.Domain) []string {
	paths := traefik.NormalizePaths(traefik.SplitPaths(d.Paths))
	slices.Sort(paths)
	if paths == nil {
		paths = []string{}
	}
	return paths
}
