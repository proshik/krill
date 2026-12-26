package hostshare

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/traefik"
)

// Store checks and writes domain rows in one transaction under a per-host
// advisory lock, so two concurrent claims cannot both pass Check.
type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// AppRef is an application whose labels must be re-applied after a change.
type AppRef struct {
	ID   int64
	Port int32
}

type AddParams struct {
	AppID   int64
	Host    string
	TLS     bool
	Exposed bool
	Paths   []string
}

// hostLockKey is the advisory lock of a host. DNS names are case-insensitive,
// so two spellings of one name take the same lock.
func hostLockKey(host string) string {
	return "krill.domain-host:" + strings.ToLower(host)
}

func (s *Store) inHostTx(ctx context.Context, host string, fn func(q *db.Queries) error) error {
	return s.inLockedTx(ctx, []string{hostLockKey(host)}, fn)
}

// inLockedTx takes the transaction-scoped advisory locks in the given order,
// then runs fn. Every caller taking several locks must use the same order.
func (s *Store) inLockedTx(ctx context.Context, keys []string, fn func(q *db.Queries) error) error {
	return s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := lockKeys(ctx, tx, keys); err != nil {
			return err
		}
		return fn(q)
	})
}

func (s *Store) inTx(ctx context.Context, fn func(pgx.Tx, *db.Queries) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op after Commit
	if err := fn(tx, db.New(tx)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func lockKeys(ctx context.Context, tx pgx.Tx, keys []string) error {
	for _, key := range keys {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", key); err != nil {
			return fmt.Errorf("lock %s: %w", key, err)
		}
	}
	return nil
}

func claims(rows []db.ListDomainClaimsByHostRow) []Claim {
	out := make([]Claim, 0, len(rows))
	for _, r := range rows {
		out = append(out, Claim{
			DomainID: r.ID, AppID: r.ApplicationID, AppName: r.AppName, EnvID: r.EnvironmentID,
			Paths:    traefik.NormalizePaths(traefik.SplitPaths(r.Paths)),
			Redirect: r.RedirectToPrimary,
		})
	}
	return out
}

// Both inserts (including the foreign-key check) and primary moves need the
// parent row. Never wait for it while holding another app's domain claim.
func (s *Store) inDomainTx(ctx context.Context, appID int64, host string, fn func(pgx.Tx, *db.Queries) error) error {
	return s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		keys := []string{fmt.Sprintf("krill.domain-primary:%d", appID), hostLockKey(host)}
		if err := lockKeys(ctx, tx, keys); err != nil {
			return err
		}
		if _, err := q.LockApplicationRow(ctx, appID); err != nil {
			return err
		}
		return fn(tx, q)
	})
}

// Add creates a non-primary domain row. On a host already in use the new row
// takes the host's TLS and via_relay, whatever p.TLS says.
func (s *Store) Add(ctx context.Context, p AddParams) (db.Domain, error) {
	paths := traefik.NormalizePaths(p.Paths)
	var out db.Domain
	err := s.inDomainTx(ctx, p.AppID, p.Host, func(_ pgx.Tx, q *db.Queries) error {
		if err := reservedErr(ctx, q, p.Host); err != nil {
			return err
		}
		app, err := q.GetApplication(ctx, p.AppID)
		if err != nil {
			return fmt.Errorf("load application: %w", err)
		}
		rows, err := q.ListDomainClaimsByHost(ctx, p.Host)
		if err != nil {
			return fmt.Errorf("list host claims: %w", err)
		}
		if err := Check(claims(rows), Claim{AppID: app.ID, AppName: app.Name, EnvID: app.EnvironmentID, Paths: paths}); err != nil {
			return err
		}
		tls, viaRelay := p.TLS, false
		if len(rows) > 0 {
			tls, viaRelay = rows[0].Tls, rows[0].ViaRelay
		}
		out, err = q.CreateDomain(ctx, db.CreateDomainParams{
			ApplicationID: app.ID, Host: p.Host, Tls: tls, IsPrimary: false,
			Exposed: p.Exposed, Paths: strings.Join(paths, "\n"), ViaRelay: viaRelay,
		})
		return err
	})
	return out, err
}

func (s *Store) UpdatePaths(ctx context.Context, domainID int64, exposed bool, paths []string) error {
	value := strings.Join(traefik.NormalizePaths(paths), "\n")
	_, err := s.editDomainByID(ctx, domainID, domainEdit{setting: Exposure, value: exposed, paths: &value})
	return err
}

func (s *Store) SetTLS(ctx context.Context, domainID int64, tls bool) ([]AppRef, error) {
	result, err := s.editDomainByID(ctx, domainID, domainEdit{setting: HostTLS, value: tls})
	return result.Affected, err
}

func (s *Store) SetRedirect(ctx context.Context, domainID int64, on bool) error {
	_, err := s.editDomainByID(ctx, domainID, domainEdit{setting: Redirect, value: on})
	return err
}

func (s *Store) MakePrimary(ctx context.Context, domainID int64) error {
	_, err := s.editDomainByID(ctx, domainID, domainEdit{setting: Primary, value: true})
	return err
}

// CreateApplication reserves an exclusive primary host and creates its app and
// domain atomically. It must use the same lock as Add after host uniqueness is removed.
func (s *Store) CreateApplication(ctx context.Context, p db.CreateApplicationParams) (db.Application, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return db.Application{}, err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(cleanup)
	}()
	out, err := CreateApplicationTx(ctx, tx, p)
	if err != nil {
		return db.Application{}, err
	}
	return out, tx.Commit(ctx)
}

// PrimarySettings are the primary domain's settings and the registry a new
// application gets in the same transaction as its creation.
type PrimarySettings struct {
	Exposed    bool
	Paths      []string
	TLS        bool
	RegistryID *int64
}

// CreateApplicationConfigured is CreateApplication with the primary domain's
// exposure, paths and TLS and the app's registry written in the same
// transaction, under the host reservation: a failure leaves neither the name
// nor the host taken, and no other app can claim the host in between. The
// host is exclusive to the new app, so no sharing rule applies.
func (s *Store) CreateApplicationConfigured(ctx context.Context, p db.CreateApplicationParams, set PrimarySettings) (db.Application, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return db.Application{}, err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(cleanup)
	}()
	out, err := CreateApplicationTx(ctx, tx, p)
	if err != nil {
		return db.Application{}, err
	}
	q := db.New(tx)
	paths := traefik.NormalizePaths(set.Paths)
	if set.Exposed || len(paths) > 0 {
		doms, err := q.ListDomainsByApplication(ctx, out.ID)
		if err != nil || len(doms) != 1 {
			return db.Application{}, fmt.Errorf("read back primary domain: %v", err)
		}
		if err := q.UpdateDomainExposure(ctx, db.UpdateDomainExposureParams{ID: doms[0].ID, Exposed: set.Exposed, Paths: strings.Join(paths, "\n")}); err != nil {
			return db.Application{}, err
		}
	}
	if set.TLS {
		if err := q.SetDomainTLSByHost(ctx, db.SetDomainTLSByHostParams{Host: p.Domain, Tls: true}); err != nil {
			return db.Application{}, err
		}
	}
	if set.RegistryID != nil {
		if err := q.SetApplicationRegistry(ctx, db.SetApplicationRegistryParams{ID: out.ID, RegistryID: set.RegistryID}); err != nil {
			return db.Application{}, err
		}
	}
	return out, tx.Commit(ctx)
}

// ReservePrimaryHost must run in the same transaction as the app/domain writes.
// Environment cloning uses it with a preallocated app ID and captured fields.
// The namespace and the reserved hosts (reservedErr) are shared with every
// domain mutation.
func ReservePrimaryHost(ctx context.Context, tx pgx.Tx, host string) error {
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", hostLockKey(host)); err != nil {
		return fmt.Errorf("lock host: %w", err)
	}
	q := db.New(tx)
	if err := reservedErr(ctx, q, host); err != nil {
		return err
	}
	n, err := q.CountDomainsByHost(ctx, host)
	if err != nil {
		return err
	}
	if n > 0 {
		return &ConflictError{Key: KeyHostTaken}
	}
	return nil
}

// CreateApplicationTx lets a larger atomic operation own the commit. An error
// requires the caller to roll back the transaction, including its app insert.
func CreateApplicationTx(ctx context.Context, tx pgx.Tx, p db.CreateApplicationParams) (db.Application, error) {
	if err := ReservePrimaryHost(ctx, tx, p.Domain); err != nil {
		return db.Application{}, err
	}
	q := db.New(tx)
	out, err := q.CreateApplication(ctx, p)
	if err != nil {
		return db.Application{}, err
	}
	_, err = q.CreateDomain(ctx, db.CreateDomainParams{
		ApplicationID: out.ID, Host: p.Domain, IsPrimary: true,
	})
	return out, err
}

// SetPanelDomain reserves the panel host exclusively against every app claim
// and the link's hosts.
func (s *Store) SetPanelDomain(ctx context.Context, host string) error {
	return s.inHostTx(ctx, host, func(q *db.Queries) error {
		if r, err := linkReservation(ctx, q, host); err != nil {
			return err
		} else if r != NotReserved {
			return &ConflictError{Key: r.Key()}
		}
		n, err := q.CountDomainsByHost(ctx, host)
		if err != nil {
			return err
		}
		if n > 0 {
			return &ConflictError{Key: KeyHostTaken}
		}
		return q.SetPanelDomainPending(ctx, host)
	})
}
