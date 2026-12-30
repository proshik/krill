package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/backup"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/netguard"
	"github.com/proshik/krill/internal/oplock"
	"github.com/proshik/krill/internal/secret"
)

const destinationTTL = 5 * time.Minute

type DestinationView struct {
	ID int64 `json:"id"`
	DestinationTarget
	Revision  string `json:"revision"`
	Ready     bool   `json:"ready"`
	Databases int64  `json:"databases"`
	Volumes   int64  `json:"volumes"`
	Buckets   int64  `json:"buckets"`
}

type DestinationPreview struct {
	OrgID int64 `json:"org_id"`
	DestinationTarget
	Confirmation string `json:"confirmation"`
}

type DestinationCreated struct {
	ID    int64 `json:"id"`
	OrgID int64 `json:"org_id"`
	DestinationTarget
	Created bool `json:"created"`
}

type DestinationDeleted struct {
	ID       int64  `json:"id"`
	Revision string `json:"revision"`
}

type destinationPending struct {
	owner    Identity
	target   DestinationTarget
	expires  time.Time
	existing int64
	used     bool
}

type DestinationGrant func(context.Context, pgx.Tx) error

type destinationPreviews struct {
	mu             sync.Mutex
	byConfirmation map[string]destinationPending
}

type DestinationService struct {
	q            *db.Queries
	tx           deploy.ConfigTx
	fence        func(context.Context) (func(), error)
	allowPrivate bool
	pending      *destinationPreviews
}

func NewDestinations(q *db.Queries, tx deploy.ConfigTx, fence func(context.Context) (func(), error), allowPrivate bool) *DestinationService {
	return &DestinationService{q: q, tx: tx, fence: fence, allowPrivate: allowPrivate, pending: &destinationPreviews{byConfirmation: make(map[string]destinationPending)}}
}

func (s *Service) PanelDestinations(q *db.Queries, tx deploy.ConfigTx, fence func(context.Context) (func(), error), allowPrivate bool) *DestinationService {
	if s != nil && s.destinations != nil {
		return &DestinationService{q: q, tx: tx, fence: fence, allowPrivate: allowPrivate, pending: s.destinations.pending}
	}
	return NewDestinations(q, tx, fence, allowPrivate)
}

func (s *Service) SetDestinations(d *DestinationService) { s.destinations = d }

func CheckDestinationAccess(id Identity, write, input bool) error {
	if !id.Level.Valid() || id.OrgID <= 0 || !id.Role.AtLeast(auth.RoleMember) {
		return Forbidden("destination_access_denied")
	}
	if write && !id.CanOperateLink() || input && id.Role != auth.RoleOwner {
		return Forbidden("destination_access_denied")
	}
	return nil
}

func destinationBearerGrant(id Identity, owner bool) DestinationGrant {
	return func(ctx context.Context, tx pgx.Tx) error {
		if err := lockRuntimeGrant(ctx, tx, id); err != nil {
			var denied *Error
			if errors.As(err, &denied) && denied.Code == CodeForbidden {
				return Forbidden("destination_access_denied")
			}
			return err
		}
		if owner {
			var role string
			err := tx.QueryRow(ctx, `SELECT role FROM members WHERE organization_id=$1 AND user_id=$2`, id.OrgID, id.UserID).Scan(&role)
			if errors.Is(err, pgx.ErrNoRows) || err == nil && role != "owner" {
				return Forbidden("destination_access_denied")
			}
			return err
		}
		return nil
	}
}

func destinationError(err error) error {
	var public *Error
	switch {
	case err == nil:
		return nil
	case errors.As(err, &public):
		return public
	case errors.Is(err, pgx.ErrNoRows):
		return NotFound("destination_not_found")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), errors.Is(err, deploy.ErrConfigTransactionsUnavailable):
		return Unavailable("destination_unavailable")
	default:
		return errors.New("destination transaction failed")
	}
}

func (s *DestinationService) transact(ctx context.Context, opts pgx.TxOptions, fn func(pgx.Tx) error) error {
	if s == nil || s.tx == nil {
		return Unavailable("destination_unavailable")
	}
	return destinationError(s.tx(ctx, opts, fn))
}

func (s *DestinationService) beginWrite(ctx context.Context, orgID int64) (func(), error) {
	if s == nil || s.tx == nil || s.fence == nil {
		return nil, Unavailable("destination_unavailable")
	}
	// Register and consume previews in the same order as destination commits and deletes.
	lock := fmt.Sprintf("backup-destinations:%d", orgID)
	if err := oplock.Acquire(ctx, lock); err != nil {
		return nil, destinationError(err)
	}
	release, err := s.fence(ctx)
	if err != nil {
		oplock.Release(lock)
		return nil, err
	}
	return func() {
		release()
		oplock.Release(lock)
	}, nil
}

func destinationRowTarget(row db.Destination) DestinationTarget {
	return DestinationTarget{Name: row.Name, Endpoint: row.Endpoint, Region: row.Region, Bucket: row.Bucket}
}

func destinationTargetMatches(row db.Destination, want DestinationTarget) bool {
	stored := destinationRowTarget(row)
	if stored.Endpoint != "" {
		endpoint, safe := canonicalDestinationEndpoint(stored.Endpoint, false)
		if !safe {
			return false
		}
		stored.Endpoint = endpoint
	}
	return stored == want
}

func destinationRowRevision(row db.Destination) string {
	// A destination's settings are immutable. An ID and creation time identify the row, not its credentials.
	return fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "destination:%d:%d:%d", row.OrganizationID, row.ID, row.CreatedAt.UnixMicro())))
}

func destinationView(refs db.DestinationCatalogRow) DestinationView {
	row := refs.Destination
	t := destinationRowTarget(row)
	if t.Name == "" || strings.ContainsFunc(t.Name, unicode.IsControl) {
		t.Name = strconv.Quote(t.Name)
	}
	endpoint, safe := canonicalDestinationEndpoint(t.Endpoint, false)
	t.Endpoint = endpoint
	if !destinationBucket.MatchString(t.Bucket) || strings.Contains(t.Bucket, "..") {
		t.Bucket = ""
	}
	if !destinationRegion.MatchString(t.Region) {
		t.Region = ""
	}
	a, ae := secret.Dec(row.AccessKey)
	b, be := secret.Dec(row.SecretKey)
	return DestinationView{ID: row.ID, DestinationTarget: t, Revision: destinationRowRevision(row),
		Ready:     (row.Endpoint == "" || safe) && t.Bucket != "" && t.Region != "" && a != "" && b != "" && ae == nil && be == nil,
		Databases: refs.Databases, Volumes: refs.Volumes, Buckets: refs.Buckets}
}

func (s *DestinationService) Views(ctx context.Context, orgID, id int64) ([]DestinationView, error) {
	return s.views(ctx, orgID, id, nil)
}

func (s *DestinationService) views(ctx context.Context, orgID, id int64, actor *Identity) ([]DestinationView, error) {
	if s == nil || s.q == nil {
		return nil, Unavailable("destination_unavailable")
	}
	rows, err := s.q.DestinationCatalog(ctx, db.DestinationCatalogParams{OrgID: orgID, ResourceID: id})
	if err != nil {
		return nil, destinationError(err)
	}
	result := []DestinationView{}
	for _, row := range rows {
		if !row.ForeignReference {
			result = append(result, destinationView(row))
		}
	}
	if actor != nil {
		allowed, err := s.q.DestinationReadGrantLive(ctx, db.DestinationReadGrantLiveParams{
			TokenID: actor.TokenID, UserID: actor.UserID, OrgID: actor.OrgID, TokenLevel: string(actor.Level),
		})
		if err != nil {
			return nil, destinationError(err)
		}
		if !allowed {
			return nil, Forbidden("destination_access_denied")
		}
	}
	if id > 0 && len(result) == 0 {
		return nil, NotFound("destination_not_found")
	}
	return result, nil
}

func (s *Service) DestinationViews(ctx context.Context, id Identity, resourceID int64) ([]DestinationView, error) {
	if err := CheckDestinationAccess(id, false, false); err != nil {
		return nil, err
	}
	return s.destinations.views(ctx, id.OrgID, resourceID, &id)
}

func findDestination(ctx context.Context, q *db.Queries, orgID int64, name string) (db.Destination, error) {
	rows, err := q.DestinationCatalog(ctx, db.DestinationCatalogParams{OrgID: orgID, DestinationName: name})
	if err != nil || len(rows) == 0 {
		return db.Destination{}, err
	}
	if rows[0].ForeignReference {
		return db.Destination{}, pgx.ErrNoRows
	}
	return rows[0].Destination, nil
}

func (s *Service) PreviewDestination(ctx context.Context, id Identity, t DestinationTarget) (DestinationPreview, error) {
	if err := CheckDestinationAccess(id, true, false); err != nil {
		return DestinationPreview{}, err
	}
	t, err := NormalizeDestination(t, true)
	if err != nil {
		return DestinationPreview{}, err
	}
	d := s.destinations
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	release, err := d.beginWrite(ctx, id.OrgID)
	if err != nil {
		return DestinationPreview{}, err
	}
	defer release()
	grant := destinationBearerGrant(id, false)
	var existing int64
	err = d.transact(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if err := grant(ctx, tx); err != nil {
			return err
		}
		row, err := findDestination(ctx, db.New(tx), id.OrgID, t.Name)
		if err != nil {
			return err
		}
		if row.ID != 0 && !destinationTargetMatches(row, t) {
			return Conflict("destination_mismatch")
		}
		existing = row.ID
		return grant(ctx, tx)
	})
	if err != nil {
		return DestinationPreview{}, err
	}
	now := time.Now()
	pending := d.pending
	pending.mu.Lock()
	defer pending.mu.Unlock()
	for key, item := range pending.byConfirmation {
		if !now.Before(item.expires) {
			delete(pending.byConfirmation, key)
		}
	}
	if len(pending.byConfirmation) >= 256 {
		return DestinationPreview{}, Unavailable("destination_preview_busy")
	}
	token := rand.Text()
	pending.byConfirmation[token] = destinationPending{owner: id, target: t, expires: now.Add(destinationTTL), existing: existing}
	return DestinationPreview{OrgID: id.OrgID, DestinationTarget: t, Confirmation: token}, nil
}

func (d *DestinationService) usePreview(id Identity, t DestinationTarget, token string) (destinationPending, error) {
	if !destinationConfirmation.MatchString(token) {
		return destinationPending{}, Conflict("destination_confirmation_required")
	}
	pending := d.pending
	pending.mu.Lock()
	defer pending.mu.Unlock()
	p, ok := pending.byConfirmation[token]
	if !ok || !time.Now().Before(p.expires) || p.owner.OrgID != id.OrgID || p.owner.TokenID != id.TokenID || p.owner.UserID != id.UserID || p.target != t {
		return destinationPending{}, Conflict("destination_confirmation_required")
	}
	next := p
	next.used = true
	pending.byConfirmation[token] = next
	return p, nil
}

func sealedDestinationPair(pair DestinationCredentials) (DestinationCredentials, error) {
	for _, text := range []string{pair.AccessKey, pair.SecretKey} {
		if text == "" || len(text) > 1024 || strings.ContainsFunc(text, unicode.IsSpace) || strings.ContainsFunc(text, unicode.IsControl) {
			return DestinationCredentials{}, Invalid("invalid_destination_pair")
		}
	}
	if !secret.Enabled() {
		return DestinationCredentials{}, Conflict("destination_encryption_required")
	}
	a, b := secret.Enc(pair.AccessKey), secret.Enc(pair.SecretKey)
	if a == pair.AccessKey || b == pair.SecretKey {
		return DestinationCredentials{}, Conflict("destination_encryption_required")
	}
	return DestinationCredentials{AccessKey: a, SecretKey: b}, nil
}

func sameDestinationPair(row db.Destination, t DestinationTarget, pair DestinationCredentials) bool {
	if !destinationTargetMatches(row, t) {
		return false
	}
	a, ae := secret.Dec(row.AccessKey)
	b, be := secret.Dec(row.SecretKey)
	return ae == nil && be == nil && subtle.ConstantTimeCompare([]byte(a), []byte(pair.AccessKey))&subtle.ConstantTimeCompare([]byte(b), []byte(pair.SecretKey)) == 1
}

func (s *Service) ApplyDestination(ctx context.Context, id Identity, in DestinationApply) (DestinationCreated, error) {
	if err := CheckDestinationAccess(id, true, true); err != nil {
		return DestinationCreated{}, err
	}
	return s.destinations.create(ctx, id.OrgID, in.DestinationTarget, in.DestinationCredentials, destinationBearerGrant(id, true), &id, in.Confirmation)
}

func (s *DestinationService) CreateFromPanel(ctx context.Context, orgID int64, t DestinationTarget, pair DestinationCredentials, grant DestinationGrant) (DestinationCreated, error) {
	return s.create(ctx, orgID, t, pair, grant, nil, "")
}

func (s *DestinationService) create(ctx context.Context, orgID int64, t DestinationTarget, pair DestinationCredentials, grant DestinationGrant, id *Identity, confirmation string) (DestinationCreated, error) {
	t, err := NormalizeDestination(t, id != nil)
	if err != nil {
		return DestinationCreated{}, err
	}
	encrypted, err := sealedDestinationPair(pair)
	if err != nil {
		return DestinationCreated{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	release, err := s.beginWrite(ctx, orgID)
	if err != nil {
		return DestinationCreated{}, err
	}
	defer release()
	var p destinationPending
	live := func(ctx context.Context, tx pgx.Tx) error {
		if err := grant(ctx, tx); err != nil {
			return err
		}
		if !p.expires.IsZero() && !time.Now().Before(p.expires) {
			return Conflict("destination_confirmation_required")
		}
		return nil
	}
	check := func(ctx context.Context) error {
		return s.transact(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error { return live(ctx, tx) })
	}
	if err := check(ctx); err != nil {
		return DestinationCreated{}, err
	}
	if id != nil {
		p, err = s.usePreview(*id, t, confirmation)
		if err != nil {
			return DestinationCreated{}, err
		}
	}
	out := DestinationCreated{OrgID: orgID, DestinationTarget: t}
	find := func(ctx context.Context, q *db.Queries) error {
		row, err := findDestination(ctx, q, orgID, t.Name)
		if err != nil {
			return err
		}
		if p.existing != 0 && row.ID != p.existing || p.used && row.ID == 0 {
			return Conflict("destination_confirmation_required")
		}
		if row.ID != 0 && !sameDestinationPair(row, t, pair) {
			return Conflict("destination_mismatch")
		}
		out.ID = row.ID
		return nil
	}
	bind := func() {
		if id != nil && out.ID != 0 {
			pending := s.pending
			pending.mu.Lock()
			if p, ok := pending.byConfirmation[confirmation]; ok {
				p.existing = out.ID
				pending.byConfirmation[confirmation] = p
			}
			pending.mu.Unlock()
		}
	}
	err = s.transact(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if err := live(ctx, tx); err != nil {
			return err
		}
		if err := find(ctx, db.New(tx)); err != nil {
			return err
		}
		return live(ctx, tx)
	})
	if err != nil || out.ID > 0 {
		bind()
		return out, err
	}
	err = backup.CheckDestinationAccess(ctx, backup.Destination{Endpoint: t.Endpoint, Region: t.Region, Bucket: t.Bucket, AccessKey: pair.AccessKey, SecretKey: pair.SecretKey}, s.allowPrivate, check)
	if err != nil {
		switch {
		case errors.Is(err, netguard.ErrBlocked):
			err = Conflict("destination_address_blocked")
		case errors.Is(err, backup.ErrStorageRedirect):
			err = Conflict("destination_redirect_refused")
		case errors.Is(err, backup.ErrStorageAccess):
			err = Conflict("destination_check_failed")
		default:
			err = destinationError(err)
		}
		return DestinationCreated{}, err
	}
	err = s.transact(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if err := live(ctx, tx); err != nil {
			return err
		}
		q := db.New(tx)
		if err := find(ctx, q); err != nil {
			return err
		}
		if out.ID == 0 {
			row, err := q.CreateDestination(ctx, db.CreateDestinationParams{OrganizationID: orgID, Name: t.Name, Endpoint: t.Endpoint, Region: t.Region, Bucket: t.Bucket, AccessKey: encrypted.AccessKey, SecretKey: encrypted.SecretKey})
			if err != nil {
				var pg *pgconn.PgError
				if errors.As(err, &pg) && pg.Code == "23505" && pg.ConstraintName == "destinations_org_name_key" {
					return Conflict("destination_mismatch")
				}
				return err
			}
			out.ID, out.Created = row.ID, true
		}
		return live(ctx, tx)
	})
	bind()
	if err != nil {
		return DestinationCreated{}, err
	}
	return out, nil
}

func (s *Service) DeleteDestination(ctx context.Context, id Identity, resourceID int64, in DestinationDelete) (DestinationDeleted, error) {
	if err := CheckDestinationAccess(id, true, false); err != nil {
		return DestinationDeleted{}, err
	}
	return s.destinations.Delete(ctx, id.OrgID, resourceID, in, destinationBearerGrant(id, false))
}

func (s *DestinationService) Delete(ctx context.Context, orgID, resourceID int64, in DestinationDelete, grant DestinationGrant) (DestinationDeleted, error) {
	if resourceID <= 0 || in.ConfirmID != resourceID || !destinationRevision.MatchString(in.ExpectedRevision) {
		return DestinationDeleted{}, Conflict("destination_confirmation_required")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	release, err := s.beginWrite(ctx, orgID)
	if err != nil {
		return DestinationDeleted{}, err
	}
	defer release()
	if err := s.transact(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error { return grant(ctx, tx) }); err != nil {
		return DestinationDeleted{}, err
	}
	var deletedName string
	err = s.transact(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		q := db.New(tx)
		row, lookupErr := q.LockOrgDestination(ctx, db.LockOrgDestinationParams{OrganizationID: orgID, ID: resourceID})
		if err := grant(ctx, tx); err != nil {
			return err
		}
		if lookupErr != nil {
			return lookupErr
		}
		catalog, err := q.DestinationCatalog(ctx, db.DestinationCatalogParams{ResourceID: row.ID, OrgID: orgID})
		if err != nil {
			return err
		}
		if len(catalog) != 1 || catalog[0].ForeignReference {
			return pgx.ErrNoRows
		}
		if destinationRowRevision(row) != in.ExpectedRevision {
			return Conflict("destination_revision_changed")
		}
		refs := catalog[0]
		if refs.Databases+refs.Volumes+refs.Buckets != 0 {
			return Conflict("destination_in_use")
		}
		if _, err := q.DeleteOrgDestination(ctx, db.DeleteOrgDestinationParams{OrganizationID: orgID, ID: resourceID}); err != nil {
			var pg *pgconn.PgError
			if errors.As(err, &pg) && pg.Code == "23503" {
				return Conflict("destination_in_use")
			}
			return err
		}
		if err := grant(ctx, tx); err != nil {
			return err
		}
		deletedName = row.Name
		return nil
	})
	if deletedName != "" {
		pending := s.pending
		pending.mu.Lock()
		for key, p := range pending.byConfirmation {
			if p.owner.OrgID == orgID && p.target.Name == deletedName {
				delete(pending.byConfirmation, key)
			}
		}
		pending.mu.Unlock()
	}
	if err != nil {
		return DestinationDeleted{}, err
	}
	return DestinationDeleted{ID: resourceID, Revision: in.ExpectedRevision}, nil
}
