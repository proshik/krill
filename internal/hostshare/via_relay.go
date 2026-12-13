package hostshare

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	db "github.com/proshik/krill/internal/database/gen"
)

var ErrViaRelayUnavailable = errors.New("relay ingress requires an exposed TLS route")

// SetViaRelay saves a host-wide flag and returns the apps whose labels need
// syncing. The caller owns authorization, the relay's live offer, and applying
// labels; this method checks the domain is still eligible under the host lock.
func (s *Store) SetViaRelay(ctx context.Context, domainID int64, enabled bool) ([]AppRef, error) {
	d, err := db.New(s.pool).GetDomain(ctx, domainID)
	if err != nil {
		return nil, fmt.Errorf("load domain: %w", err)
	}
	var refs []AppRef
	err = s.inHostTx(ctx, d.Host, func(q *db.Queries) error {
		rows, err := q.ListDomainClaimsByHost(ctx, d.Host)
		if err != nil {
			return fmt.Errorf("list host claims: %w", err)
		}
		found := false
		for _, row := range rows {
			if row.ID == domainID {
				if enabled && (!row.Tls || !row.Exposed || row.RedirectToPrimary) {
					return ErrViaRelayUnavailable
				}
				found = true
				break
			}
		}
		if !found {
			return pgx.ErrNoRows
		}
		if enabled {
			if err := reservedErr(ctx, q, d.Host); err != nil {
				return err
			}
		}
		if err := q.SetDomainViaRelayByHost(ctx, db.SetDomainViaRelayByHostParams{Host: d.Host, ViaRelay: enabled}); err != nil {
			return fmt.Errorf("save relay ingress: %w", err)
		}
		seen := make(map[int64]bool, len(rows))
		for _, row := range rows {
			if !seen[row.ApplicationID] {
				refs = append(refs, AppRef{ID: row.ApplicationID, Port: row.AppPort})
				seen[row.ApplicationID] = true
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return refs, nil
}
