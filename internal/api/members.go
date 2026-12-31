package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
)

const MemberBodyLimit = 4096
const (
	MemberAdd    = "add"
	MemberRole   = "role"
	MemberRemove = "remove"
)

type MemberView struct {
	MemberID int64  `json:"member_id"`
	Role     string `json:"role"`
	Self     bool   `json:"self"`
	Revision string `json:"revision"`
}

type MemberPage struct {
	Members   []MemberView `json:"members"`
	NextAfter int64        `json:"next_after"`
}

type MemberReceipt struct {
	MemberID int64  `json:"member_id"`
	Role     string `json:"role"`
	Revision string `json:"revision"`
	Changed  bool   `json:"changed"`
	Removed  bool   `json:"removed"`
}

type MemberInput struct {
	MemberID  int64
	RequestID string
	Role      string
	Revision  string
	Confirm   bool
}

func MemberDecimal(raw string) (int64, bool) {
	n, err := strconv.ParseInt(raw, 10, 64)
	return n, err == nil && n > 0 && strconv.FormatInt(n, 10) == raw
}

func memberHex(v string) bool {
	if len(v) != 64 {
		return false
	}
	for _, b := range []byte(v) {
		if !(b >= '0' && b <= '9' || b >= 'a' && b <= 'f') {
			return false
		}
	}
	return true
}

func ValidateMemberInput(action string, in MemberInput, panel bool) error {
	editable := in.Role == "member" || in.Role == "admin"
	if in.Confirm && (action == MemberAdd && in.MemberID == 0 && editable && memberHex(in.RequestID) ||
		action == MemberRole && in.MemberID > 0 && memberHex(in.Revision) && (editable || panel && in.Role == "owner") ||
		action == MemberRemove && in.MemberID > 0 && memberHex(in.Revision)) {
		return nil
	}
	return Invalid("invalid membership request")
}

func DecodeMemberInput(action string, id int64, raw []byte) (MemberInput, error) {
	in := MemberInput{MemberID: id}
	fields := map[string]any{"confirm": &in.Confirm}
	switch action {
	case MemberAdd:
		fields["request_id"], fields["role"] = &in.RequestID, &in.Role
	case MemberRole:
		fields["role"] = &in.Role
		fallthrough
	case MemberRemove:
		if id == 0 {
			fields["member_id"] = &in.MemberID
		}
		fields["expected_revision"] = &in.Revision
	}
	if len(raw) > MemberBodyLimit || !validRuntimeUnicode(raw) || !exactObject(raw, fields) || len(fields) != 0 {
		return MemberInput{}, Invalid("invalid membership request")
	}
	return in, ValidateMemberInput(action, in, false)
}

func DecodeMemberList(raw []byte) (int64, error) {
	if len(raw) == 0 {
		return 0, nil
	}
	var after int64
	if len(raw) > MemberBodyLimit || !validRuntimeUnicode(raw) || !exactObject(raw, map[string]any{"after": &after}) || after < 0 {
		return 0, Invalid("invalid member cursor")
	}
	return after, nil
}

func memberVersion(orgID, memberID int64, version string) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "member:%d:%d:%s", orgID, memberID, version))
	return hex.EncodeToString(sum[:])
}

func memberQueryError(err error) error {
	if err == nil {
		return nil
	}
	var public *Error
	if errors.As(err, &public) {
		return public
	}
	return &Error{Code: CodeInternal, Message: "membership operation unavailable"}
}

func memberDenied() error  { return Forbidden("member access not permitted") }
func memberMissing() error { return NotFound("membership target not found") }

func memberBearer(ctx context.Context, tx pgx.Tx, id Identity, manage, lock bool) (int64, error) {
	if id.Level != LevelRead || id.TokenID <= 0 || id.OrgID <= 0 || id.UserID <= 0 {
		return 0, memberDenied()
	}
	query := `SELECT m.id,t.expires_at FROM api_tokens t
 JOIN api_token_member_grants g ON g.token_id=t.id
 JOIN members m ON m.id=g.member_id AND m.organization_id=t.org_id AND m.user_id=t.user_id
 JOIN users u ON u.id=m.user_id
 WHERE t.id=$1 AND t.org_id=$2 AND t.user_id=$3 AND t.level='read'
 AND t.expires_at IS NOT NULL AND NOT u.must_change_password
 AND ((g.access='manage' AND m.role='owner') OR (NOT $4::boolean AND g.access='read' AND m.role IN ('owner','admin')))`
	if lock {
		query += ` FOR SHARE OF t,g,m,u`
	}
	var memberID int64
	var expires time.Time
	err := tx.QueryRow(ctx, query, id.TokenID, id.OrgID, id.UserID, manage).Scan(&memberID, &expires)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !expires.After(time.Now()) {
		return 0, memberDenied()
	}
	return memberID, err
}

func memberTransaction(ctx context.Context, run deploy.ConfigTx, fn func(context.Context, pgx.Tx) error) error {
	if run == nil {
		return memberQueryError(errors.New("missing membership transaction"))
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	return memberQueryError(run(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error { return fn(ctx, tx) }))
}

func LockMemberOrganization(ctx context.Context, tx pgx.Tx, orgID int64) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('krill-members:' || $1::bigint::text,0))`, orgID)
	return err
}

func (s *Service) CheckMemberAccess(ctx context.Context, id Identity, write bool) error {
	return memberTransaction(ctx, s.envTx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := memberBearer(ctx, tx, id, write, false)
		return err
	})
}

func (s *Service) ListOrganizationMembers(ctx context.Context, id Identity, after int64) (MemberPage, error) {
	page := MemberPage{Members: make([]MemberView, 0)}
	if after < 0 {
		return page, Invalid("invalid member cursor")
	}
	err := memberTransaction(ctx, s.envTx, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := memberBearer(ctx, tx, id, false, true); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT id,role,user_id=$2,xmin::text FROM members WHERE organization_id=$1 AND id>$3 ORDER BY id LIMIT 101`, id.OrgID, id.UserID, after)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var m MemberView
			var v string
			if err := rows.Scan(&m.MemberID, &m.Role, &m.Self, &v); err != nil {
				return err
			}
			m.Revision = memberVersion(id.OrgID, m.MemberID, v)
			page.Members = append(page.Members, m)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(page.Members) > 100 {
			page.Members = page.Members[:100]
			page.NextAfter = page.Members[99].MemberID
		}
		_, err = memberBearer(ctx, tx, id, false, true)
		return err
	})
	if err != nil {
		return MemberPage{}, err
	}
	return page, nil
}

func (s *Service) ChangeOrganizationMembers(ctx context.Context, id Identity, action string, pathMember int64, raw []byte) (MemberReceipt, error) {
	var out MemberReceipt
	if err := s.CheckMemberAccess(ctx, id, true); err != nil {
		return out, err
	}
	in, err := DecodeMemberInput(action, pathMember, raw)
	if err != nil {
		return out, err
	}
	release, err := s.LockResourceWrite(ctx)
	if err != nil {
		return out, memberQueryError(err)
	}
	defer release()
	err = memberTransaction(ctx, s.envTx, func(ctx context.Context, tx pgx.Tx) error {
		if err := LockMemberOrganization(ctx, tx, id.OrgID); err != nil {
			return err
		}
		if _, err := memberBearer(ctx, tx, id, true, true); err != nil {
			return err
		}
		result, err := changeMember(ctx, tx, id.OrgID, id.UserID, "owner", false, action, in)
		if err != nil {
			return err
		}
		out = result
		_, err = memberBearer(ctx, tx, id, true, true)
		return err
	})
	if err != nil {
		return MemberReceipt{}, err
	}
	return out, nil
}

func changeMember(ctx context.Context, tx pgx.Tx, orgID, userID int64, actorRole string, panel bool, action string, in MemberInput) (MemberReceipt, error) {
	var out MemberReceipt
	if action == MemberAdd {
		return acceptMemberJoin(ctx, tx, orgID, userID, in)
	}
	var targetUser int64
	var version string
	read := func() error {
		err := tx.QueryRow(ctx, `SELECT user_id,role,xmin::text FROM members WHERE organization_id=$1 AND id=$2`, orgID, in.MemberID).Scan(&targetUser, &out.Role, &version)
		if errors.Is(err, pgx.ErrNoRows) {
			return memberMissing()
		}
		if err != nil {
			return err
		}
		if targetUser == userID || (out.Role == "owner" || in.Role == "owner") && (!panel || actorRole != "owner") {
			return memberDenied()
		}
		out.MemberID = in.MemberID
		out.Revision = memberVersion(orgID, in.MemberID, version)
		if out.Revision != in.Revision {
			return Conflict("membership changed; read the members again")
		}
		return nil
	}
	if err := read(); err != nil {
		return out, err
	}
	if action == MemberRole && out.Role == in.Role {
		return out, nil
	}
	if out.Role == "owner" {
		n, err := db.New(tx).CountOwners(ctx, orgID)
		if err != nil {
			return out, err
		}
		if n <= 1 {
			return out, Conflict("last owner cannot be changed or removed")
		}
	}
	// Take PAT locks before the membership lock needed by the revocation trigger.
	rows, err := tx.Query(ctx, `SELECT id FROM api_tokens WHERE org_id=$1 AND user_id=$2 ORDER BY id FOR UPDATE`, orgID, targetUser)
	if err != nil {
		return out, err
	}
	for rows.Next() {
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return out, err
	}
	if err := read(); err != nil {
		return out, err
	}
	if action == MemberRemove {
		tag, err := tx.Exec(ctx, `DELETE FROM members WHERE organization_id=$1 AND id=$2 AND xmin::text=$3`, orgID, in.MemberID, version)
		if err != nil {
			return out, err
		}
		if tag.RowsAffected() != 1 {
			return out, Conflict("membership changed; read the members again")
		}
		out.Removed = true
	} else {
		err := tx.QueryRow(ctx, `UPDATE members SET role=$3 WHERE organization_id=$1 AND id=$2 AND xmin::text=$4 RETURNING role,xmin::text`, orgID, in.MemberID, in.Role, version).Scan(&out.Role, &version)
		if errors.Is(err, pgx.ErrNoRows) {
			return out, Conflict("membership changed; read the members again")
		}
		if err != nil {
			return out, err
		}
		out.Revision = memberVersion(orgID, in.MemberID, version)
	}
	out.Changed = true
	return out, nil
}
