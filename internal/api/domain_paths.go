package api

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/hostshare"
)

const DomainAssignmentBodyLimit = 4096

const CodeDomainAssignmentUnknown Code = "domain_assignment_outcome_unknown"

var (
	domainAssignmentHost     = regexp.MustCompile(`^([A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?\.)+[A-Za-z]{2,}$`)
	domainAssignmentRevision = regexp.MustCompile(`^[0-9a-f]{64}$`)
	domainAssignmentSegment  = regexp.MustCompile(`^[A-Za-z0-9._~-]+$`)
)

type DomainAssignment struct {
	AppID       int64       `json:"app_id"`
	DomainID    int64       `json:"domain_id"`
	PrimaryHost string      `json:"primary_host"`
	HostApps    int         `json:"host_apps"`
	Revision    string      `json:"revision"`
	Saved       DomainRoute `json:"saved"`
}

type DomainRoute struct {
	Host       string   `json:"host"`
	Mode       string   `json:"mode"`
	Paths      []string `json:"paths"`
	Primary    bool     `json:"primary"`
	TLS        bool     `json:"tls"`
	Exposed    bool     `json:"exposed"`
	Redirect   bool     `json:"redirect_to_primary"`
	Protection []string `json:"protection"`
}

type DomainAssignmentSaved struct {
	DomainAssignment
	Changed   bool   `json:"changed"`
	LabelSync string `json:"label_sync"`
	Route     string `json:"route"`
}

type DomainAssignmentRemoved struct {
	AppID     int64  `json:"app_id"`
	DomainID  int64  `json:"domain_id"`
	Host      string `json:"host"`
	Removed   bool   `json:"removed"`
	LabelSync string `json:"label_sync"`
	Route     string `json:"route"`
}

type DomainAssignmentInput struct {
	Host, Revision, Mode, ConfirmHost string
	DomainID                          int64
	Paths                             []string
}

func CheckDomainAssignmentWrite(id Identity) error {
	if !id.CanOperateLink() {
		return Forbidden("live operator rights required")
	}
	return nil
}

func domainHostValid(host string) bool {
	return len(host) <= 253 && domainAssignmentHost.MatchString(host)
}

func DecodeDomainAssignment(ref *string, raw []byte, detach bool) (DomainAssignmentInput, error) {
	var in DomainAssignmentInput
	fields := map[string]any{"host": &in.Host, "expected_domain_id": &in.DomainID, "expected_revision": &in.Revision, "confirm_host": &in.ConfirmHost}
	if !detach {
		fields["mode"], fields["paths"] = &in.Mode, &in.Paths
	}
	if *ref == "" {
		fields["app"] = ref
	}
	if len(raw) > DomainAssignmentBodyLimit || !validRuntimeUnicode(raw) || !exactObject(raw, fields) || *ref == "" {
		return in, Invalid("invalid domain assignment request")
	}
	_, hasConfirm := fields["confirm_host"]
	delete(fields, "confirm_host")
	if len(fields) != 0 || hasConfirm != (!detach && in.Mode == "prefixes") {
		return in, Invalid("invalid domain assignment fields")
	}
	return in, nil
}

func (in DomainAssignmentInput) edit(detach bool, exposure *bool) (hostshare.AssignmentEdit, error) {
	edit := hostshare.AssignmentEdit{Host: in.Host, DomainID: in.DomainID, Revision: in.Revision, Detach: detach, Exposure: exposure}
	if !domainHostValid(in.Host) || in.DomainID <= 0 || !domainAssignmentRevision.MatchString(in.Revision) {
		return edit, Invalid("exact host, domain id and revision required")
	}
	switch {
	case exposure != nil:
	case detach || in.Mode == "all_paths":
		if in.ConfirmHost != in.Host || !detach && (in.Paths == nil || len(in.Paths) != 0) {
			return edit, Invalid("confirm the exact host and use an empty array only in all_paths mode")
		}
	case in.Mode == "prefixes" && len(in.Paths) > 0 && in.ConfirmHost == "":
		for _, path := range in.Paths {
			trimmed, ok := strings.CutPrefix(strings.TrimSuffix(path, "/"), "/")
			if !ok || trimmed == "" {
				return edit, Invalid("expected nonempty path prefixes matching whole segments")
			}
			for segment := range strings.SplitSeq(trimmed, "/") {
				if segment == "." || segment == ".." || !domainAssignmentSegment.MatchString(segment) {
					return edit, Invalid("expected nonempty path prefixes matching whole segments")
				}
			}
			edit.Paths = append(edit.Paths, "/"+trimmed)
		}
		slices.Sort(edit.Paths)
		edit.Paths = slices.Compact(edit.Paths)
	default:
		return edit, Invalid("explicit domain path mode and path array required")
	}
	return edit, nil
}

func domainProjection(s hostshare.Settings) DomainAssignment {
	d := s.Domain
	paths := hostshare.AssignmentPaths(d)
	mode := "prefixes"
	if len(paths) == 0 {
		mode = "all_paths"
	}
	protection := configDomain(d).Protection
	if protection == nil {
		protection = []string{}
	}
	return DomainAssignment{AppID: d.ApplicationID, DomainID: d.ID, PrimaryHost: s.PrimaryHost, HostApps: s.HostApps, Revision: s.Revision,
		Saved: DomainRoute{Host: d.Host, Mode: mode, Paths: paths, Primary: d.IsPrimary, TLS: d.Tls, Exposed: d.Exposed, Redirect: d.RedirectToPrimary, Protection: protection}}
}

type DomainAssignmentBackend struct {
	Store *hostshare.Store
	Fence func(context.Context) (func(), error)
	Sync  func(context.Context, int64) string
}

type DomainAssignmentGrant func(context.Context, pgx.Tx, bool) error

func (s *Service) SetDomainAssignments(store *hostshare.Store, sync func(context.Context, int64) string) {
	s.domainAssignments = DomainAssignmentBackend{Store: store, Fence: s.LockResourceWrite, Sync: sync}
}

func bearerDomainGrant(id Identity, write bool) DomainAssignmentGrant {
	return func(ctx context.Context, tx pgx.Tx, lock bool) error {
		var allowed bool
		query := `WITH grant_row AS MATERIALIZED (
 SELECT t.expires_at FROM api_tokens t JOIN users u ON u.id=t.user_id
 JOIN members m ON m.user_id=t.user_id AND m.organization_id=t.org_id
 WHERE t.id=$1 AND t.user_id=$2 AND t.org_id=$3 AND t.level=$4
 AND (NOT $5 OR (t.level='operator' AND u.is_admin AND m.role IN ('admin','owner')))`
		if lock {
			query += ` FOR SHARE OF t,u,m NOWAIT`
		}
		query += `) SELECT EXISTS(SELECT 1 FROM grant_row WHERE expires_at IS NULL OR expires_at>clock_timestamp())`
		if err := tx.QueryRow(ctx, query, id.TokenID, id.UserID, id.OrgID, string(id.Level), write).Scan(&allowed); err != nil {
			return err
		}
		if !allowed {
			return Forbidden("domain assignment access expired")
		}
		return nil
	}
}

func domainSelector(orgID int64, ref string) (db.LockResourceTargetsParams, error) {
	p, err := parseAppRef(orgID, ref)
	if err == nil && p.ByID && (p.AppID <= 0 || strconv.FormatInt(p.AppID, 10) != ref) {
		err = Invalid("application id must be a positive decimal integer")
	}
	return p, err
}

func domainTarget(ctx context.Context, tx pgx.Tx, sel db.LockResourceTargetsParams) (db.GetApplicationChainRow, error) {
	q := db.New(tx)
	id := sel.AppID
	if !sel.ByID {
		matches, err := q.ApplicationsByExactPath(ctx, db.ApplicationsByExactPathParams{OrgID: sel.OrgID, ProjectName: sel.ProjectName, EnvName: sel.EnvName, AppName: sel.AppName})
		if err != nil {
			return db.GetApplicationChainRow{}, err
		}
		if err := checkAppMatches(len(matches)); err != nil {
			return db.GetApplicationChainRow{}, err
		}
		id = matches[0].ID
	}
	chain, err := q.GetApplicationChain(ctx, id)
	if err == nil && chain.OrgID != sel.OrgID {
		err = pgx.ErrNoRows
	}
	return chain, err
}

func domainAssignmentError(err error) error {
	if err == nil {
		return nil
	}
	var public *Error
	var conflict *hostshare.ConflictError
	var sqlErr *pgconn.PgError
	switch {
	case errors.As(err, &public):
		return public
	case errors.Is(err, pgx.ErrNoRows):
		return NotFound("domain assignment not found")
	case errors.Is(err, hostshare.ErrAssignmentCommitUnknown):
		return &Error{Code: CodeDomainAssignmentUnknown, Message: "domain assignment outcome unknown; read current state before taking further action"}
	case errors.Is(err, hostshare.ErrStaleDomain):
		return Conflict("domain assignment changed; read it again")
	case errors.Is(err, hostshare.ErrAssignmentPrimary), errors.Is(err, hostshare.ErrAssignmentRedirect), errors.Is(err, hostshare.ErrAssignmentMixedCase), errors.Is(err, hostshare.ErrViaRelayUnavailable):
		return Conflict(err.Error())
	case errors.As(err, &conflict):
		return Conflict("domain host reservation or path conflict")
	case errors.As(err, &sqlErr) && (sqlErr.Code == "55P03" || sqlErr.Code == "40001" || sqlErr.Code == "40P01"):
		return Conflict("domain assignment is busy; read it again before taking further action")
	default:
		return &Error{Code: CodeInternal, Message: "domain assignment operation failed before save"}
	}
}

func (s *Service) AppDomainAssignment(ctx context.Context, id Identity, ref, host string, raw []byte) (DomainAssignment, error) {
	var out DomainAssignment
	if !id.Level.Valid() {
		return out, Forbidden("live organization membership required")
	}
	if s.ingressRead != nil || s.ingressDeploy != nil {
		return out, &Error{Code: CodeIngressLocked, Message: IngressGatewayLockedMessage}
	}
	if ref == "" {
		fields := map[string]any{"app": &ref, "host": &host}
		if len(raw) > DomainAssignmentBodyLimit || !validRuntimeUnicode(raw) || !exactObject(raw, fields) || len(fields) != 0 {
			return out, Invalid("expected app and host")
		}
	}
	sel, err := domainSelector(id.OrgID, ref)
	if err != nil {
		return out, err
	}
	if !domainHostValid(host) {
		return out, Invalid("exact host required")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	grant := func() error {
		allowed, err := s.q.DomainAssignmentReadGrant(ctx, db.DomainAssignmentReadGrantParams{ID: id.TokenID, UserID: id.UserID, OrgID: id.OrgID, Level: string(id.Level)})
		if err == nil && !allowed {
			return Forbidden("domain assignment access expired")
		}
		return domainAssignmentError(err)
	}
	if err := grant(); err != nil {
		return out, err
	}
	rows, err := s.q.ReadDomainAssignment(ctx, db.ReadDomainAssignmentParams{OrgID: sel.OrgID, ByID: sel.ByID, AppID: sel.AppID, ProjectName: sel.ProjectName, EnvName: sel.EnvName, AppName: sel.AppName, Host: host})
	if check := grant(); check != nil {
		return out, check
	}
	if err != nil {
		return out, domainAssignmentError(err)
	}
	if len(rows) > 0 && rows[0].Matches > 1 {
		return out, Conflict("more than one exact domain assignment")
	}
	if err := checkAppMatches(len(rows)); err != nil {
		return out, err
	}
	r := rows[0]
	if r.DomainID == 0 {
		return out, NotFound("domain assignment not found")
	}
	d := db.Domain{ID: r.DomainID, ApplicationID: r.AppID, Host: r.Host, Paths: r.Paths, IsPrimary: r.IsPrimary, Tls: r.Tls, Exposed: r.Exposed, RedirectToPrimary: r.RedirectToPrimary}
	out = domainProjection(hostshare.Settings{Domain: d, PrimaryHost: r.PrimaryHost, HostApps: int(r.HostApps), Revision: hostshare.AssignmentRevision(r.AppID, r.DomainID, r.Versions)})
	if r.BasicAuth {
		out.Saved.Protection = append(out.Saved.Protection, "basic_auth")
	}
	if r.IpAllowlist {
		out.Saved.Protection = append(out.Saved.Protection, "ip_allowlist")
	}
	return out, nil
}

func (s *Service) CheckCurrentDomainAssignmentWrite(ctx context.Context, id Identity) error {
	if err := CheckDomainAssignmentWrite(id); err != nil {
		return err
	}
	if s.ingressRead != nil || s.ingressDeploy != nil {
		return &Error{Code: CodeIngressGatewayLocked, Message: IngressGatewayLockedMessage}
	}
	if s.domainAssignments.Store == nil {
		return Unavailable("domain assignments unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return domainAssignmentError(s.domainAssignments.Store.AssignmentTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		return bearerDomainGrant(id, true)(ctx, tx, false)
	}))
}

func (s *Service) SaveAppDomainAssignment(ctx context.Context, id Identity, ref string, raw []byte, detach bool) (any, error) {
	if err := s.CheckCurrentDomainAssignmentWrite(ctx, id); err != nil {
		return nil, err
	}
	in, err := DecodeDomainAssignment(&ref, raw, detach)
	if err != nil {
		return nil, err
	}
	sel, err := domainSelector(id.OrgID, ref)
	if err != nil {
		return nil, err
	}
	return s.domainAssignments.save(ctx, sel, nil, in, detach, nil, bearerDomainGrant(id, true))
}

func (b DomainAssignmentBackend) SavePanel(ctx context.Context, chain db.GetApplicationChainRow, in DomainAssignmentInput, detach bool, exposure *bool, grant DomainAssignmentGrant) (any, error) {
	return b.save(ctx, db.LockResourceTargetsParams{OrgID: chain.OrgID, AppID: chain.AppID, ByID: true}, &chain, in, detach, exposure, grant)
}

func (b DomainAssignmentBackend) save(ctx context.Context, sel db.LockResourceTargetsParams, panel *db.GetApplicationChainRow, in DomainAssignmentInput, detach bool, exposure *bool, grant DomainAssignmentGrant) (any, error) {
	edit, err := in.edit(detach, exposure)
	if err != nil {
		return nil, err
	}
	if b.Store == nil || b.Fence == nil {
		return nil, Unavailable("domain assignments unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	var target db.GetApplicationChainRow
	err = b.Store.AssignmentTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if err := grant(ctx, tx, false); err != nil {
			return err
		}
		actual, err := domainTarget(ctx, tx, sel)
		if err != nil {
			return err
		}
		if panel != nil && actual != *panel {
			return pgx.ErrNoRows
		}
		target = actual
		return nil
	})
	if err != nil {
		return nil, domainAssignmentError(err)
	}
	release, err := b.Fence(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	locked := false
	out, err := b.Store.EditAssignment(ctx, target.AppID, edit, func(tx pgx.Tx) error {
		if !locked {
			var found int64
			err := tx.QueryRow(ctx, `SELECT a.id FROM applications a JOIN environments e ON e.id=a.environment_id
 JOIN projects p ON p.id=e.project_id WHERE a.id=$1 AND e.id=$2 AND p.id=$3 AND p.organization_id=$4
 FOR SHARE OF p,e NOWAIT FOR UPDATE OF a NOWAIT`, target.AppID, target.EnvID, target.ProjectID, target.OrgID).Scan(&found)
			if err != nil {
				return err
			}
			locked = true
		}
		actual, err := domainTarget(ctx, tx, sel)
		if err != nil {
			return err
		}
		if actual != target {
			return Conflict("application changed; read the domain assignment again")
		}
		return nil
	}, func(tx pgx.Tx, lock bool) error { return grant(ctx, tx, lock) })
	if err != nil {
		var conflict *hostshare.ConflictError
		if panel != nil && errors.As(err, &conflict) {
			return nil, conflict
		}
		return nil, domainAssignmentError(err)
	}
	sync := "not_requested"
	if b.Sync != nil {
		syncCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		sync = b.Sync(syncCtx, target.AppID)
		stop()
	}
	if detach {
		return DomainAssignmentRemoved{AppID: target.AppID, DomainID: in.DomainID, Host: in.Host, Removed: true, LabelSync: sync, Route: "unverified"}, nil
	}
	return DomainAssignmentSaved{DomainAssignment: domainProjection(out.Settings), Changed: out.Changed, LabelSync: sync, Route: "unverified"}, nil
}
