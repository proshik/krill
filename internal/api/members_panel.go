package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
)

type MemberSession struct {
	UserID       int64
	OrgID        int64
	MembershipID int64
	Cookie       string
	Role         string
}

func panelMemberGrant(ctx context.Context, tx pgx.Tx, a MemberSession, write, lock bool) (MemberSession, error) {
	query := `SELECT `
	if a.OrgID > 0 {
		query += `m.id,m.role,`
	}
	query += `s.expires_at FROM sessions s JOIN users u ON u.id=s.user_id `
	if a.OrgID > 0 {
		query += `JOIN members m ON m.user_id=u.id AND m.organization_id=$3 `
	}
	query += `WHERE s.token=$1 AND s.user_id=$2 AND NOT u.must_change_password`
	args := []any{a.Cookie, a.UserID}
	var expires time.Time
	var membership int64
	var role string
	dest := []any{&expires}
	if a.OrgID > 0 {
		args = append(args, a.OrgID)
		dest = []any{&membership, &role, &expires}
		if write {
			query += ` AND m.role IN ('owner','admin')`
		}
	}
	if lock {
		query += ` FOR SHARE OF s,u`
		if a.OrgID > 0 {
			query += `,m`
		}
	}
	err := tx.QueryRow(ctx, query, args...).Scan(dest...)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (!expires.After(time.Now()) || a.MembershipID != 0 && a.MembershipID != membership) {
		return MemberSession{}, memberDenied()
	}
	a.MembershipID, a.Role = membership, role
	return a, err
}

func CheckPanelMember(ctx context.Context, run deploy.ConfigTx, a MemberSession, write bool) (MemberSession, error) {
	var out MemberSession
	err := memberTransaction(ctx, run, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = panelMemberGrant(ctx, tx, a, write, false)
		return err
	})
	return out, err
}

func WithPanelMemberWrite(ctx context.Context, run deploy.ConfigTx, fence func(context.Context) (func(), error), a MemberSession, fn func(context.Context, pgx.Tx, MemberSession) error) error {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	release, err := fence(ctx)
	if err != nil {
		return memberQueryError(err)
	}
	defer release()
	return memberTransaction(ctx, run, func(ctx context.Context, tx pgx.Tx) error {
		if a.OrgID <= 0 || a.MembershipID <= 0 {
			return memberDenied()
		}
		if err := LockMemberOrganization(ctx, tx, a.OrgID); err != nil {
			return err
		}
		live, err := panelMemberGrant(ctx, tx, a, true, true)
		if err != nil {
			return err
		}
		if err := fn(ctx, tx, live); err != nil {
			return err
		}
		_, err = panelMemberGrant(ctx, tx, a, true, true)
		return err
	})
}

func ChangePanelMember(ctx context.Context, tx pgx.Tx, a MemberSession, action string, in MemberInput) (MemberReceipt, error) {
	if err := ValidateMemberInput(action, in, true); err != nil {
		return MemberReceipt{}, err
	}
	return changeMember(ctx, tx, a.OrgID, a.UserID, a.Role, true, action, in)
}

type PanelMemberView struct {
	MemberView
	Email              string
	MustChangePassword bool
}

func PanelMemberList(ctx context.Context, run deploy.ConfigTx, a MemberSession) ([]PanelMemberView, error) {
	var out []PanelMemberView
	err := memberTransaction(ctx, run, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := panelMemberGrant(ctx, tx, a, false, true); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT m.id,m.role,m.user_id=$2,m.xmin::text,u.email,u.must_change_password FROM members m JOIN users u ON u.id=m.user_id WHERE m.organization_id=$1 ORDER BY m.id`, a.OrgID, a.UserID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var m PanelMemberView
			var v string
			if err := rows.Scan(&m.MemberID, &m.Role, &m.Self, &v, &m.Email, &m.MustChangePassword); err != nil {
				return err
			}
			m.Revision = memberVersion(a.OrgID, m.MemberID, v)
			out = append(out, m)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		_, err = panelMemberGrant(ctx, tx, a, false, true)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func memberJoinDigest(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])
}

func IssueMemberJoin(ctx context.Context, run deploy.ConfigTx, fence func(context.Context) (func(), error), a MemberSession, orgID int64, role string) (string, error) {
	if a.OrgID != 0 || orgID <= 0 || role != "member" && role != "admin" {
		return "", Invalid("invalid membership request")
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	release, err := fence(ctx)
	if err != nil {
		return "", memberQueryError(err)
	}
	defer release()
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", memberQueryError(err)
	}
	id := hex.EncodeToString(random[:])
	digest := memberJoinDigest(id)
	err = memberTransaction(ctx, run, func(ctx context.Context, tx pgx.Tx) error {
		if err := LockMemberOrganization(ctx, tx, orgID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('krill-member-consent:' || $1::bigint::text,0))`, a.UserID); err != nil {
			return err
		}
		if _, err := panelMemberGrant(ctx, tx, a, false, true); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM member_join_requests WHERE expires_at<=clock_timestamp()`); err != nil {
			return err
		}
		// The response does not disclose whether an organization exists or a request was stored.
		if _, err := tx.Exec(ctx, `INSERT INTO member_join_requests(id,org_id,user_id,role,expires_at)
   SELECT $1,o.id,$3,$4,clock_timestamp()+interval '10 minutes' FROM organizations o WHERE o.id=$2
   AND (SELECT count(*) FROM member_join_requests WHERE user_id=$3)<16`, digest, orgID, a.UserID, role); err != nil {
			return err
		}
		_, err := panelMemberGrant(ctx, tx, a, false, true)
		return err
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

func acceptMemberJoin(ctx context.Context, tx pgx.Tx, orgID, actorID int64, in MemberInput) (MemberReceipt, error) {
	var out MemberReceipt
	var target int64
	var accepted *int64
	var expires time.Time
	key := memberJoinDigest(in.RequestID)
	err := tx.QueryRow(ctx, `SELECT j.user_id,j.accepted_member_id,j.expires_at FROM member_join_requests j JOIN users u ON u.id=j.user_id
  WHERE j.id=$1 AND j.org_id=$2 AND j.role=$3 AND NOT u.must_change_password FOR UPDATE OF j FOR SHARE OF u`, key, orgID, in.Role).Scan(&target, &accepted, &expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, memberMissing()
	}
	if err != nil {
		return out, err
	}
	checkExpiry := func() error {
		var live bool
		if err := tx.QueryRow(ctx, `SELECT clock_timestamp() < $1::timestamptz`, expires).Scan(&live); err != nil {
			return err
		}
		if !live {
			return memberMissing()
		}
		return nil
	}
	if err := checkExpiry(); err != nil {
		return out, err
	}
	if target == actorID {
		return out, memberDenied()
	}
	var version string
	if accepted != nil {
		err = tx.QueryRow(ctx, `SELECT id,role,xmin::text FROM members WHERE id=$1 AND organization_id=$2 AND user_id=$3 FOR SHARE`, *accepted, orgID, target).Scan(&out.MemberID, &out.Role, &version)
		if errors.Is(err, pgx.ErrNoRows) {
			return out, memberMissing()
		}
	} else {
		err = tx.QueryRow(ctx, `SELECT id,role,xmin::text FROM members WHERE organization_id=$1 AND user_id=$2 FOR SHARE`, orgID, target).Scan(&out.MemberID, &out.Role, &version)
		if errors.Is(err, pgx.ErrNoRows) {
			err = tx.QueryRow(ctx, `INSERT INTO members(organization_id,user_id,role) VALUES($1,$2,$3) RETURNING id,role,xmin::text`, orgID, target, in.Role).Scan(&out.MemberID, &out.Role, &version)
			out.Changed = true
		}
	}
	if err != nil {
		return out, err
	}
	if err := checkExpiry(); err != nil {
		return out, err
	}
	if accepted == nil && out.Role != in.Role {
		return out, Conflict("membership already has a different role")
	}
	if accepted == nil {
		if _, err := tx.Exec(ctx, `UPDATE member_join_requests SET accepted_member_id=$2 WHERE id=$1`, key, out.MemberID); err != nil {
			return out, err
		}
	}
	if err := checkExpiry(); err != nil {
		return out, err
	}
	out.Revision = memberVersion(orgID, out.MemberID, version)
	return out, nil
}

func MintPanelMemberToken(ctx context.Context, tx pgx.Tx, a MemberSession, params db.CreateAPITokenParams, access string) (db.ApiToken, error) {
	if params.UserID != a.UserID || params.OrgID != a.OrgID || a.MembershipID <= 0 {
		return db.ApiToken{}, memberDenied()
	}
	if access != "" && (a.Role != "owner" || params.Level != "read" || !params.ExpiresAt.Valid || access != "read" && access != "manage") {
		return db.ApiToken{}, memberDenied()
	}
	if params.Level == "operator" {
		allowed, err := db.New(tx).GetUserIsAdmin(ctx, a.UserID)
		if err != nil {
			return db.ApiToken{}, err
		}
		if !allowed {
			return db.ApiToken{}, memberDenied()
		}
	}
	var duplicate bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM api_tokens WHERE user_id=$1 AND org_id=$2 AND name=$3)`, a.UserID, a.OrgID, params.Name).Scan(&duplicate); err != nil {
		return db.ApiToken{}, err
	}
	if duplicate {
		return db.ApiToken{}, Conflict("token name already taken")
	}
	tok, err := db.New(tx).CreateAPIToken(ctx, params)
	if err != nil {
		return db.ApiToken{}, err
	}
	if access != "" {
		if _, err := tx.Exec(ctx, `INSERT INTO api_token_member_grants(token_id,member_id,access) VALUES($1,$2,$3)`, tok.ID, a.MembershipID, access); err != nil {
			return db.ApiToken{}, err
		}
	}
	return tok, nil
}
