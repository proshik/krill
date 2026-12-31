package server

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/mail"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/web/templates"
)

func memberForm(w http.ResponseWriter, r *http.Request, required []string, optional ...string) (url.Values, error) {
	bad := api.Invalid("invalid membership form")
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/x-www-form-urlencoded" || r.URL.RawQuery != "" {
		return nil, bad
	}
	ctl := http.NewResponseController(w)
	_ = ctl.SetReadDeadline(time.Now().Add(5 * time.Second))
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, api.MemberBodyLimit))
	_ = ctl.SetReadDeadline(time.Time{})
	if err != nil {
		return nil, bad
	}
	v, err := url.ParseQuery(string(raw))
	if err != nil {
		return nil, bad
	}
	for key, values := range v {
		allowed := false
		for _, name := range required {
			if key == name {
				allowed = true
				break
			}
		}
		for _, name := range optional {
			if key == name {
				allowed = true
				break
			}
		}
		if !allowed || len(values) != 1 || values[0] == "" || !utf8.ValidString(values[0]) || strings.ContainsRune(values[0], 0) {
			return nil, bad
		}
	}
	for _, name := range required {
		if v.Get(name) == "" {
			return nil, bad
		}
	}
	return v, nil
}

func memberSession(r *http.Request, orgID int64) api.MemberSession {
	a := api.MemberSession{UserID: auth.UserID(r.Context()), OrgID: orgID}
	if c, err := r.Cookie(auth.CookieName); err == nil {
		a.Cookie = c.Value
	}
	return a
}

func (s *Server) memberPanelError(w http.ResponseWriter, r *http.Request, orgID int64, err error) {
	w.Header().Set("Cache-Control", "no-store")
	e, _ := errors.AsType[*api.Error](err)
	if e != nil {
		switch e.Code {
		case api.CodeForbidden:
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		case api.CodeNotFound:
			http.NotFound(w, r)
			return
		case api.CodeIngressLocked:
			http.Error(w, "gateway ownership could not be verified", http.StatusLocked)
			return
		case api.CodeInvalid, api.CodeConflict:
			if orgID != 0 {
				key := "members.invalid"
				if e.Code == api.CodeConflict {
					key = "members.conflict"
				}
				s.flashErrT(w, r, key)
				http.Redirect(w, r, memberPanelPath(orgID), http.StatusSeeOther)
				return
			}
			http.Error(w, "invalid membership request", http.StatusBadRequest)
			return
		}
	}
	logFrom(r).Error("membership operation failed")
	http.Error(w, "internal error", http.StatusInternalServerError)
}

func memberPanelPath(orgID int64) string { return "/orgs/" + strconv.FormatInt(orgID, 10) + "/members" }

func (s *Server) listMembers(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	o, _, ok := s.loadOrg(w, r)
	if !ok {
		return
	}
	actor, err := api.CheckPanelMember(r.Context(), s.draftTx, memberSession(r, o.ID), false)
	if err != nil {
		s.memberPanelError(w, r, o.ID, err)
		return
	}
	rows, err := api.PanelMemberList(r.Context(), s.draftTx, actor)
	if err != nil {
		s.memberPanelError(w, r, o.ID, err)
		return
	}
	liveRole := "member"
	for _, row := range rows {
		if row.Self {
			liveRole = row.Role
			break
		}
	}
	render(w, r, http.StatusOK, templates.Members(o, liveRole, rows, s.takeFlashPw(w, r)))
}

func (s *Server) mountMemberWrites(r chi.Router) {
	r.Post("/members", s.createMember)
	r.Post("/members/accept", s.panelMemberWrite(api.MemberAdd))
	r.Post("/members/{mID}/role", s.panelMemberWrite(api.MemberRole))
	r.Post("/members/{mID}/remove", s.panelMemberWrite(api.MemberRemove))
}

func (s *Server) panelMemberWrite(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		orgID := auth.OrgID(r.Context())
		actor, err := api.CheckPanelMember(r.Context(), s.draftTx, memberSession(r, orgID), true)
		if err != nil {
			s.memberPanelError(w, r, orgID, err)
			return
		}
		required := []string{"confirm"}
		if action == api.MemberAdd {
			required = append(required, "request_id", "role")
		} else {
			required = append(required, "expected_revision")
			if action == api.MemberRole {
				required = append(required, "role")
			}
		}
		v, err := memberForm(w, r, required)
		if err != nil {
			s.memberPanelError(w, r, orgID, err)
			return
		}
		var mid int64
		if action != api.MemberAdd {
			var ok bool
			mid, ok = api.MemberDecimal(chi.URLParam(r, "mID"))
			if !ok {
				s.memberPanelError(w, r, orgID, api.Invalid("invalid membership target"))
				return
			}
		}
		in := api.MemberInput{MemberID: mid, RequestID: v.Get("request_id"), Role: v.Get("role"), Revision: v.Get("expected_revision"), Confirm: v.Get("confirm") == "1"}
		var receipt api.MemberReceipt
		var targetDenied bool
		err = api.WithPanelMemberWrite(r.Context(), s.draftTx, s.lockStockWrite, actor, func(ctx context.Context, tx pgx.Tx, a api.MemberSession) error {
			var err error
			receipt, err = api.ChangePanelMember(ctx, tx, a, action, in)
			if e, ok := errors.AsType[*api.Error](err); ok && e.Code == api.CodeForbidden {
				targetDenied = true
			}
			return err
		})
		if targetDenied {
			s.flashErrT(w, r, "members.target_refused")
			http.Redirect(w, r, memberPanelPath(orgID), http.StatusSeeOther)
			return
		}
		if err != nil {
			s.memberPanelError(w, r, orgID, err)
			return
		}
		logFrom(r).Info("member operation", "action", action, "org_id", orgID, "member_id", receipt.MemberID, "changed", receipt.Changed)
		keys := map[string]string{api.MemberAdd: "flash.ok.member_added", api.MemberRole: "flash.ok.role_updated", api.MemberRemove: "flash.ok.member_removed"}
		s.flashOK(w, r, keys[action])
		http.Redirect(w, r, memberPanelPath(orgID), http.StatusSeeOther)
	}
}

func (s *Server) createMember(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	orgID := auth.OrgID(r.Context())
	actor, err := api.CheckPanelMember(r.Context(), s.draftTx, memberSession(r, orgID), true)
	if err != nil {
		s.memberPanelError(w, r, orgID, err)
		return
	}
	v, err := memberForm(w, r, []string{"email", "role"})
	if err != nil {
		s.memberPanelError(w, r, orgID, err)
		return
	}
	email, role := v.Get("email"), v.Get("role")
	address, err := mail.ParseAddress(email)
	if err != nil || address.Address != email || len(email) > 254 || role != "member" && role != "admin" {
		s.memberPanelError(w, r, orgID, api.Invalid("invalid bootstrap request"))
		return
	}
	var temp string
	err = api.WithPanelMemberWrite(r.Context(), s.draftTx, s.lockStockWrite, actor, func(ctx context.Context, tx pgx.Tx, a api.MemberSession) error {
		q := db.New(tx)
		u, err := q.GetUserByEmail(ctx, email)
		if errors.Is(err, pgx.ErrNoRows) {
			plain, e := auth.NewToken()
			if e != nil {
				return e
			}
			temp = plain[:12]
			hash, e := auth.HashPassword(temp)
			if e != nil {
				return e
			}
			u, err = q.CreateInvitedUser(ctx, db.CreateInvitedUserParams{Email: email, PasswordHash: hash})
		}
		if err != nil {
			return err
		}
		if u.ID == a.UserID {
			return api.Forbidden("member access not permitted")
		}
		_, err = q.GetMembership(ctx, db.GetMembershipParams{OrganizationID: orgID, UserID: u.ID})
		if err == nil {
			return api.Conflict("membership already exists")
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		_, err = q.CreateMember(ctx, db.CreateMemberParams{OrganizationID: orgID, UserID: u.ID, Role: role})
		return err
	})
	if err != nil {
		s.memberPanelError(w, r, orgID, err)
		return
	}
	if temp != "" {
		s.setFlashPw(w, r, temp)
	}
	logFrom(r).Info("human account bootstrap added member", "org_id", orgID)
	s.flashOK(w, r, "flash.ok.member_added")
	http.Redirect(w, r, memberPanelPath(orgID), http.StatusSeeOther)
}

func (s *Server) memberJoinPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	render(w, r, http.StatusOK, templates.MemberJoin(""))
}

var memberConsentRate = newTokenLimiter(12, time.Minute)

func (s *Server) memberJoinSubmit(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	actor, err := api.CheckPanelMember(r.Context(), s.draftTx, memberSession(r, 0), false)
	if err != nil {
		s.memberPanelError(w, r, 0, err)
		return
	}
	if !memberConsentRate.allow(actor.UserID, time.Now()) {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "too many membership requests", http.StatusTooManyRequests)
		return
	}
	v, err := memberForm(w, r, []string{"org_id", "role", "confirm"})
	if err != nil {
		s.memberPanelError(w, r, 0, err)
		return
	}
	orgID, ok := api.MemberDecimal(v.Get("org_id"))
	if !ok || v.Get("confirm") != "1" {
		s.memberPanelError(w, r, 0, api.Invalid("invalid membership request"))
		return
	}
	id, err := api.IssueMemberJoin(r.Context(), s.draftTx, s.lockStockWrite, actor, orgID, v.Get("role"))
	if err != nil {
		s.memberPanelError(w, r, 0, err)
		return
	}
	render(w, r, http.StatusOK, templates.MemberJoin(id))
}
