package hostshare

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	db "github.com/proshik/krill/internal/database/gen"
)

const (
	HostTLS  = "host_tls"
	Exposure = "exposed"
	Redirect = "redirect_to_primary"
	Primary  = "primary"
)

var ErrStaleDomain = errors.New("domain settings changed; read them again before deciding what to change")

type Settings struct {
	Domain      db.Domain
	PrimaryHost string
	HostApps    int
	Revision    string
	viaRelay    bool
}

type EditResult struct {
	Settings
	Changed  bool
	Affected []AppRef // Reconcile these even if the saved state already matched.
}

func (s *Store) DomainSettings(ctx context.Context, appID int64, host string) (Settings, error) {
	return settingsSnapshot(ctx, s.pool, appID, host)
}

// One MVCC snapshot binds the target to the app's redirect graph and all
// host-wide TLS recipients. xmin also detects a change undone before the PUT,
// without incorporating any credential material into the revision.
func settingsSnapshot(ctx context.Context, conn db.DBTX, appID int64, host string) (Settings, error) {
	var out Settings
	d := &out.Domain
	var versions string
	var matches int
	err := conn.QueryRow(ctx, `
		SELECT d.id, d.application_id, d.host, d.tls, d.exposed, d.paths, d.is_primary,
		       d.redirect_to_primary, d.basic_auth_users, d.allowed_ips, a.domain,
		       v.versions, v.via_relay, v.host_apps, v.matches
		FROM domains d JOIN applications a ON a.id = d.application_id
		CROSS JOIN LATERAL (
		  SELECT string_agg(x.id::text || ':' || x.xmin::text, ',' ORDER BY x.id) AS versions,
		         bool_or(x.via_relay) AS via_relay,
		         count(*) FILTER (WHERE x.host = d.host) AS host_apps,
		         count(*) FILTER (WHERE x.host = d.host AND x.application_id = d.application_id) AS matches
		  FROM domains x WHERE x.application_id = d.application_id OR x.host = d.host
		) v
		WHERE d.application_id = $1 AND d.host = $2`, appID, host).Scan(
		&d.ID, &d.ApplicationID, &d.Host, &d.Tls, &d.Exposed, &d.Paths, &d.IsPrimary,
		&d.RedirectToPrimary, &d.BasicAuthUsers, &d.AllowedIps, &out.PrimaryHost,
		&versions, &out.viaRelay, &out.HostApps, &matches)
	if err != nil {
		return Settings{}, err
	}
	if matches != 1 {
		return Settings{}, &ConflictError{Key: KeyHostOnThisApp}
	}
	out.Revision = AssignmentRevision(appID, d.ID, versions)
	return out, nil
}

func AssignmentRevision(appID, domainID int64, versions string) string {
	return fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%d:%d:%s", appID, domainID, versions)))
}

type domainEdit struct {
	setting  string
	value    bool
	paths    *string // Only the UI paths editor supplies a replacement.
	expected string
}

func (s *Store) SetDomainSetting(ctx context.Context, appID int64, host, expected, setting string, value bool) (EditResult, error) {
	if expected == "" {
		return EditResult{}, ErrStaleDomain
	}
	current, err := s.DomainSettings(ctx, appID, host)
	if err != nil {
		return EditResult{}, err
	}
	return s.editDomain(ctx, current.Domain, domainEdit{setting: setting, value: value, expected: expected})
}

func (s *Store) editDomainByID(ctx context.Context, domainID int64, edit domainEdit) (EditResult, error) {
	d, err := db.New(s.pool).GetDomain(ctx, domainID)
	if err != nil {
		return EditResult{}, fmt.Errorf("load domain: %w", err)
	}
	return s.editDomain(ctx, d, edit)
}

// The app advisory lock serializes moves between different target hosts.
// Take the app row before domain rows, as a cascading application delete does.
func (s *Store) editDomain(ctx context.Context, d db.Domain, edit domainEdit) (EditResult, error) {
	var result EditResult
	err := s.inDomainTx(ctx, d.ApplicationID, d.Host, func(tx pgx.Tx, q *db.Queries) error {
		if edit.expected != "" {
			// Protection edits and deletes do not take advisory locks. Lock the
			// entire revision set in one order before comparing, not first the
			// target and then (on promotion) the previous primary.
			if _, err := tx.Exec(ctx, `SELECT id FROM domains WHERE application_id=$1 OR host=$2 ORDER BY id FOR UPDATE`, d.ApplicationID, d.Host); err != nil {
				return fmt.Errorf("lock domain settings: %w", err)
			}
		}
		rows, err := q.ListDomainClaimsByHost(ctx, d.Host)
		if err != nil {
			return fmt.Errorf("list host claims: %w", err)
		}
		index := -1
		for i, r := range rows {
			if r.ID == d.ID && r.ApplicationID == d.ApplicationID {
				index = i
				break
			}
		}
		if index < 0 {
			return pgx.ErrNoRows
		}
		if err := reservedErr(ctx, q, d.Host); err != nil {
			return err
		}
		if edit.expected != "" {
			current, err := settingsSnapshot(ctx, tx, d.ApplicationID, d.Host)
			if err != nil {
				return err
			}
			if current.viaRelay {
				return ErrViaRelayUnavailable
			}
			if current.Revision != edit.expected {
				return ErrStaleDomain
			}
			result.Settings = current
		}
		result.Changed, err = edit.apply(ctx, q, d.Host, rows, index)
		if err != nil {
			return err
		}
		for i, row := range rows {
			if i == index || edit.setting == HostTLS {
				result.Affected = append(result.Affected, AppRef{ID: row.ApplicationID, Port: row.AppPort})
			}
		}
		if edit.expected != "" && result.Changed {
			result.Settings, err = settingsSnapshot(ctx, tx, d.ApplicationID, d.Host)
		}
		return err
	})
	if err != nil {
		return EditResult{}, err
	}
	return result, nil
}

func (e domainEdit) apply(ctx context.Context, q *db.Queries, host string, rows []db.ListDomainClaimsByHostRow, index int) (bool, error) {
	self := rows[index]
	switch e.setting {
	case HostTLS:
		changed := false
		for _, r := range rows {
			if r.EnvironmentID != self.EnvironmentID {
				return false, &ConflictError{Key: KeyHostTaken}
			}
			changed = changed || r.Tls != e.value
		}
		if !changed {
			return false, nil
		}
		return true, q.SetDomainTLSByHost(ctx, db.SetDomainTLSByHostParams{Host: host, Tls: e.value})
	case Exposure:
		paths := self.Paths
		if e.paths != nil {
			paths = *e.paths
		}
		if self.Exposed == e.value && paths == self.Paths {
			return false, nil
		}
		rows[index].Paths = paths
		all := claims(rows)
		if err := Check(all, all[index]); err != nil {
			return false, err
		}
		return true, q.UpdateDomainExposure(ctx, db.UpdateDomainExposureParams{ID: self.ID, Exposed: e.value, Paths: paths})
	case Redirect:
		if self.RedirectToPrimary == e.value {
			return false, nil
		}
		if e.value {
			if self.IsPrimary {
				return false, &ConflictError{Key: KeyRedirectOnPrimary}
			}
			all := claims(rows)
			all[index].Redirect = true
			if err := Check(all, all[index]); err != nil {
				return false, err
			}
		}
		n, err := q.SetDomainRedirect(ctx, db.SetDomainRedirectParams{ID: self.ID, Redirect: e.value})
		if err == nil && n == 0 {
			return false, &ConflictError{Key: KeyRedirectOnPrimary}
		}
		return true, err
	case Primary:
		if !e.value {
			return false, errors.New("cannot unset the primary domain")
		}
		if self.IsPrimary {
			return false, nil
		}
		if self.RedirectToPrimary {
			return false, &ConflictError{Key: KeyPrimaryRedirects}
		}
		if len(rows) > 1 {
			return false, &ConflictError{Key: KeyPrimaryShared}
		}
		if err := q.SetPrimaryDomainRow(ctx, db.SetPrimaryDomainRowParams{ApplicationID: self.ApplicationID, ID: self.ID}); err != nil {
			return false, fmt.Errorf("move primary: %w", err)
		}
		return true, q.SetApplicationDomain(ctx, db.SetApplicationDomainParams{ID: self.ApplicationID, Domain: host})
	default:
		return false, errors.New("invalid domain setting")
	}
}
