package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/proshik/krill/internal/buildinfo"
	"github.com/proshik/krill/internal/selfupdate"
)

type Updates struct {
	Checker *selfupdate.Checker
	Updater *selfupdate.Updater
	pool    *pgxpool.Pool
}

type UpdateStatus struct {
	Current         string           `json:"current"`
	Latest          string           `json:"latest"`
	Available       bool             `json:"available"`
	Previous        string           `json:"previous"`
	Phase           selfupdate.Phase `json:"phase"`
	Target          string           `json:"target,omitempty"`
	Check           string           `json:"check"`
	InstallBlocked  string           `json:"install_blocked,omitempty"`
	RollbackBlocked string           `json:"rollback_blocked,omitempty"`
	Busy            string           `json:"busy,omitempty"`
}

func (s *Updates) overview(ctx context.Context) UpdateStatus {
	c, u := s.Checker, s.Updater
	st, job := c.State(), u.Status()
	out := UpdateStatus{Current: c.Current(), Latest: st.Latest.Tag, Check: "ok", Phase: job.Phase, Target: job.Tag}
	out.Available = selfupdate.Newer(out.Current, out.Latest)
	out.Previous, _ = u.Previous(ctx)
	var blocked string
	if ok, reason := u.Supported(); !ok {
		blocked = "unsupported_" + reason
	} else if !buildinfo.IsRelease(out.Current) {
		blocked = "not_release"
	} else if u.InstallerState() == selfupdate.InstallerWait {
		blocked = "update_running"
	} else if out.Busy = u.Busy(ctx); out.Busy != "" {
		blocked = "busy"
	}
	out.InstallBlocked, out.RollbackBlocked = blocked, blocked
	if out.Previous == "" && blocked == "" {
		out.RollbackBlocked = "no_previous"
	}
	switch {
	case st.Err != nil:
		out.Check = "failed"
		out.InstallBlocked = "check_failed"
	case out.Latest == "":
		out.Check = "not_checked"
		out.InstallBlocked = "not_checked"
	default:
		if err := st.InstallError(out.Current, out.Latest); err != nil {
			out.InstallBlocked = selfupdate.FailureReason(err)
		}
	}
	return out
}

func NewUpdates(checker *selfupdate.Checker, updater *selfupdate.Updater, pool *pgxpool.Pool) Updates {
	return Updates{Checker: checker, Updater: updater, pool: pool}
}

func (s *Updates) admit(ctx context.Context, id Identity, save func() error) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	unavailable := Unavailable("cannot verify update operator")
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return unavailable
	}
	defer func() {
		rollbackCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = tx.Rollback(rollbackCtx)
	}()
	// Match the ingress admission lock order. Check expiry after lock waits,
	// not against the transaction start timestamp.
	var allowed bool
	err = tx.QueryRow(ctx, `WITH grant_rows AS MATERIALIZED (
 SELECT t.expires_at FROM api_tokens t
 JOIN users u ON u.id=t.user_id JOIN members m ON m.user_id=t.user_id AND m.organization_id=t.org_id
 WHERE t.id=$1 AND t.user_id=$2 AND t.org_id=$3 AND t.level='operator'
 AND u.is_admin AND m.role IN ('owner','admin') FOR SHARE OF t,u,m
 ) SELECT EXISTS(SELECT 1 FROM grant_rows WHERE expires_at IS NULL OR expires_at>clock_timestamp())`, id.TokenID, id.UserID, id.OrgID).Scan(&allowed)
	if err != nil || ctx.Err() != nil {
		return unavailable
	}
	if !allowed {
		return Forbidden("live operator rights required")
	}
	if err := save(); err != nil {
		return err
	}
	// A disconnect after durable reservation must not abort the commit.
	// On a lost commit acknowledgement the UUID stays unknown and cannot rerun.
	commitCtx, stop := context.WithTimeout(context.Background(), 2*time.Second)
	defer stop()
	if err := tx.Commit(commitCtx); err != nil {
		return Unavailable("update reservation unconfirmed; check the same ID")
	}
	return nil
}

func UpdateFields(verb string) []string {
	switch verb {
	case "status", "check":
		return []string{}
	case "operation":
		return []string{"id"}
	case "install", "rollback":
		return []string{"id", "expected_tag"}
	}
	return nil
}

func updateArgs(verb string, raw []byte) (map[string]string, error) {
	fields := UpdateFields(verb)
	invalid := Invalid("expected one update request with the exact required fields")
	if fields == nil || len(raw) > 4096 {
		return nil, invalid
	}
	if len(raw) == 0 && len(fields) == 0 {
		return nil, nil
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return nil, invalid
	}
	args := map[string]string{}
	for d.More() {
		k, err := d.Token()
		key, ok := k.(string)
		var value string
		if err != nil || !ok || args[key] != "" || d.Decode(&value) != nil || value == "" {
			return nil, invalid
		}
		args[key] = value
	}
	if _, err := d.Token(); err != nil || d.Decode(new(json.RawMessage)) != io.EOF || len(args) != len(fields) {
		return nil, invalid
	}
	for _, field := range fields {
		if args[field] == "" {
			return nil, invalid
		}
	}
	return args, nil
}

// The boolean distinguishes a new admission (202) from a read or replay (200).
func (s *Updates) Call(ctx context.Context, id Identity, verb string, raw []byte) (any, bool, error) {
	if !id.CanOperateLink() {
		return nil, false, Forbidden("updates require an operator token and live organization and instance admin rights")
	}
	if s == nil || s.Checker == nil || s.Updater == nil {
		return nil, false, NotFound("instance updates unavailable")
	}
	args, err := updateArgs(verb, raw)
	if err != nil {
		return nil, false, err
	}
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	key := strings.ToLower(args["id"])
	var op selfupdate.Operation
	var started bool
	switch verb {
	case "status", "check":
		if verb == "check" {
			_, err := s.Checker.CheckNow(context.WithoutCancel(ctx))
			switch {
			case errors.Is(err, selfupdate.ErrThrottled):
				return nil, false, Conflict("check_throttled")
			case errors.Is(err, selfupdate.ErrNoRelease):
				return nil, false, NotFound("no_release")
			case err != nil:
				return nil, false, Unavailable("check_failed")
			}
		}
		return s.overview(ctx), false, nil
	case "operation":
		op, err = s.Updater.Operation(key)
	default:
		op, started, err = s.Updater.StartOperation(ctx, key, verb, args["expected_tag"], func(save func() error) error { return s.admit(ctx, id, save) })
	}
	var refusal *Error
	switch {
	case err == nil:
		return op, started, nil
	case errors.As(err, &refusal):
		return nil, false, refusal
	case errors.Is(err, selfupdate.ErrInvalidOperation):
		return nil, false, Invalid("expected a nonzero UUID and a release tag for mutations")
	case errors.Is(err, selfupdate.ErrOperationMissing):
		return nil, false, NotFound("no such update operation")
	default:
		reason := selfupdate.FailureReason(err)
		if reason == "update_failed" {
			return nil, false, Unavailable("cannot verify update operation")
		}
		return nil, false, Conflict(reason)
	}
}
