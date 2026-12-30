package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"regexp"
	"strconv"
	"sync"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/notify"
	"github.com/proshik/krill/internal/secret"
)

const (
	NotificationPair        = "pair"
	NotificationEnableInfra = "enable-infrastructure"
	NotificationTest        = "test"
	NotificationDigest      = "digest"
	NotificationInfraDigest = "infrastructure-digest"
	notificationPlanTTL     = 5 * time.Minute
)

var notificationID = regexp.MustCompile(`^[a-f0-9]{32}$`)
var notificationBot = regexp.MustCompile(`^[0-9]{1,20}:[A-Za-z0-9_-]{1,128}$`)

func notificationRequiresInfra(kind string) bool {
	return kind == NotificationEnableInfra || kind == NotificationInfraDigest
}
func ValidNotificationKind(kind string) bool {
	switch kind {
	case NotificationPair, NotificationEnableInfra, NotificationTest, NotificationDigest, NotificationInfraDigest:
		return true
	}
	return false
}

func validNotificationChat(chat string) bool {
	id, err := strconv.ParseInt(chat, 10, 64)
	return err == nil && id != 0 && strconv.FormatInt(id, 10) == chat
}

type NotificationPrepare struct {
	Kind     string `json:"kind"`
	Revision int64  `json:"revision"`
	ChatID   string `json:"chat_id"`
	BotToken string `json:"bot_token,omitempty"`
}

type NotificationPlan struct {
	ID       string   `json:"id"`
	Kind     string   `json:"kind"`
	Revision int64    `json:"revision"`
	Parts    []string `json:"parts"`
}

type NotificationConfirm struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Revision int64  `json:"revision"`
}

type NotificationReceipt struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Revision int64  `json:"revision"`
	Parts    int16  `json:"parts"`
	Accepted int16  `json:"accepted"`
	State    string `json:"state"`
}

func DecodeNotificationPrepare(raw []byte) (NotificationPrepare, error) {
	var in NotificationPrepare
	fields := map[string]any{"kind": &in.Kind, "revision": &in.Revision, "chat_id": &in.ChatID, "bot_token": &in.BotToken}
	if len(raw) > NotificationBodyLimit || !validRuntimeUnicode(raw) || !exactObject(raw, fields) || fields["kind"] != nil || fields["revision"] != nil || fields["chat_id"] != nil || (in.Kind == NotificationPair) != (fields["bot_token"] == nil) {
		return NotificationPrepare{}, Invalid("invalid_notification_request")
	}
	return in, nil
}

func DecodeNotificationConfirm(raw []byte) (NotificationConfirm, error) {
	var in NotificationConfirm
	if !notificationObject(raw, map[string]any{"id": &in.ID, "kind": &in.Kind, "revision": &in.Revision}) {
		return in, Invalid("invalid_notification_request")
	}
	return in, nil
}

type notificationPlan struct {
	NotificationPlan
	orgID      int64
	actor      string
	expires    time.Time
	chat       string
	ciphertext string
	timer      *time.Timer
}

type notificationPlans struct {
	mu   sync.Mutex
	byID map[string]notificationPlan
}

func (p *notificationPlans) add(plan notificationPlan, now time.Time) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	count := 0
	for id, old := range p.byID {
		if !now.Before(old.expires) {
			p.remove(id)
		} else if old.orgID == plan.orgID {
			count++
		}
	}
	if _, exists := p.byID[plan.ID]; exists || count >= 8 || len(p.byID) >= 128 {
		return Conflict("notification_busy")
	}
	if p.byID == nil {
		p.byID = make(map[string]notificationPlan)
	}
	id, expires := plan.ID, plan.expires
	plan.timer = time.AfterFunc(time.Until(expires), func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.byID[id].expires == expires {
			p.remove(id)
		}
	})
	p.byID[id] = plan
	return nil
}

func (p *notificationPlans) find(in NotificationConfirm, a NotificationActor) (notificationPlan, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	plan, ok := p.byID[in.ID]
	if ok && !time.Now().Before(plan.expires) {
		p.remove(in.ID)
		ok = false
	}
	if !ok || plan.actor != a.binding() || plan.orgID != a.orgID || plan.Kind != in.Kind || plan.Revision != in.Revision {
		return notificationPlan{}, NotFound("notification operation not found")
	}
	return plan, nil
}

func (p *notificationPlans) forget(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.remove(id)
}

func (p *notificationPlans) remove(id string) {
	if old, exists := p.byID[id]; exists {
		old.timer.Stop()
		delete(p.byID, id)
	}
}

func notificationEncryptedToken(row db.NotificationChannel) (string, error) {
	if !secret.Enabled() || row.BotToken == "" || row.ChatID == "" {
		return "", Conflict("channel_not_ready")
	}
	token, err := secret.Dec(row.BotToken)
	if err != nil || token == row.BotToken || !notificationBot.MatchString(token) {
		return "", Conflict("channel_not_ready")
	}
	return token, nil
}

func notificationTarget(row db.NotificationChannel, rev int64, kind, chat string) error {
	if row.Revision != rev {
		return Conflict("stale_revision")
	}
	if kind == NotificationPair {
		return nil
	}
	if _, err := notificationEncryptedToken(row); err != nil {
		return err
	}
	if row.ChatID != chat {
		return Conflict("recipient_mismatch")
	}
	if (kind == NotificationDigest || kind == NotificationInfraDigest) && !row.Enabled || kind == NotificationInfraDigest && !row.NotifyInfra {
		return Conflict("channel_not_ready")
	}
	return nil
}

func (s *Notifications) Prepare(ctx context.Context, a NotificationActor, in NotificationPrepare) (NotificationPlan, error) {
	var out NotificationPlan
	infra := notificationRequiresInfra(in.Kind)
	if err := a.Authorize(true, infra); err != nil {
		return out, err
	}
	if !ValidNotificationKind(in.Kind) || in.Revision < 0 || !validNotificationChat(in.ChatID) || in.Kind != NotificationPair && in.BotToken != "" {
		return out, Invalid("invalid_notification_request")
	}
	if !secret.Enabled() {
		return out, Conflict("protected_input_required")
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	release, err := s.lock(ctx)
	if err != nil {
		return out, err
	}
	defer release()
	privileged := infra || a.session == ""
	load := func() (db.NotificationChannel, error) {
		var row db.NotificationChannel
		err := s.inspect(ctx, a, privileged, func(ctx context.Context, q *db.Queries) error {
			var err error
			row, err = notificationRow(q.GetNotificationChannel(ctx, db.GetNotificationChannelParams{OrgID: a.orgID, Type: "telegram"}))
			if err != nil {
				return err
			}
			return notificationTarget(row, in.Revision, in.Kind, in.ChatID)
		})
		return row, err
	}
	row, err := load()
	if err != nil {
		return out, err
	}
	out = NotificationPlan{Kind: in.Kind, Revision: in.Revision, Parts: []string{}}
	plan := notificationPlan{orgID: a.orgID, actor: a.binding(), chat: in.ChatID}
	switch in.Kind {
	case NotificationPair:
		if !notificationBot.MatchString(in.BotToken) {
			return NotificationPlan{}, Invalid("invalid_notification_request")
		}
		plan.ciphertext = secret.Enc(in.BotToken)
		if plan.ciphertext == in.BotToken {
			return NotificationPlan{}, Unavailable("notifications_unavailable")
		}
	case NotificationTest:
		out.Parts = []string{"Krill: test message"}
	case NotificationDigest, NotificationInfraDigest:
		if s.digest == nil {
			return NotificationPlan{}, Unavailable("notifications_unavailable")
		}
		row.BotToken, row.ChatID = "", ""
		ch, err := notify.ChannelFromRow(row)
		if err != nil {
			return NotificationPlan{}, Unavailable("notifications_unavailable")
		}
		ch.NotifyInfra = infra
		out.Parts, err = s.digest(ctx, ch, time.Now())
		if err != nil {
			return NotificationPlan{}, Unavailable("notifications_unavailable")
		}
		if len(out.Parts) == 0 || len(out.Parts) > 8 {
			return NotificationPlan{}, Conflict("notification_preview_too_large")
		}
		for _, part := range out.Parts {
			if len(part) == 0 || len(part) > 14000 {
				return NotificationPlan{}, Conflict("notification_preview_too_large")
			}
			for _, r := range part {
				if (unicode.IsControl(r) && r != '\n') || unicode.Is(unicode.Cf, r) {
					return NotificationPlan{}, Unavailable("notifications_unavailable")
				}
			}
		}
	}
	if _, err = load(); err != nil {
		return NotificationPlan{}, err
	}
	var id [16]byte
	if _, err = rand.Read(id[:]); err != nil {
		return NotificationPlan{}, Unavailable("notifications_unavailable")
	}
	out.ID = hex.EncodeToString(id[:])
	now := time.Now()
	plan.NotificationPlan = out
	plan.expires = now.Add(notificationPlanTTL)
	if err = s.plans.add(plan, now); err != nil {
		return NotificationPlan{}, err
	}
	return out, nil
}

func notificationReceipt(ctx context.Context, q *db.Queries, a NotificationActor, id string) (NotificationReceipt, error) {
	row, err := q.GetNotificationOperation(ctx, db.GetNotificationOperationParams{ID: id, OrgID: a.orgID, Actor: a.binding()})
	if err != nil {
		return NotificationReceipt{}, err
	}
	return NotificationReceipt{ID: row.ID, Kind: row.Kind, Revision: row.Revision, Parts: row.PartCount, Accepted: row.AcceptedParts, State: row.State}, nil
}

func (s *Notifications) Receipt(ctx context.Context, a NotificationActor, id string) (NotificationReceipt, error) {
	var out NotificationReceipt
	if err := a.Authorize(true, false); err != nil {
		return out, err
	}
	if !notificationID.MatchString(id) {
		return out, NotFound("notification operation not found")
	}
	err := s.inspect(ctx, a, a.session == "" || a.operator, func(ctx context.Context, q *db.Queries) error {
		var err error
		out, err = notificationReceipt(ctx, q, a, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return NotFound("notification operation not found")
		}
		if err != nil {
			return err
		}
		return a.Authorize(true, notificationRequiresInfra(out.Kind))
	})
	return out, err
}

func notificationDeadlineOpen(now, deadline time.Time) bool {
	// The database's pending slot ages even on systems whose monotonic clock stops during sleep.
	return now.Before(deadline) && now.Before(deadline.Round(0))
}

func (s *Notifications) Confirm(ctx context.Context, a NotificationActor, in NotificationConfirm) (NotificationReceipt, error) {
	var out NotificationReceipt
	infra := notificationRequiresInfra(in.Kind)
	if err := a.Authorize(true, infra); err != nil {
		return out, err
	}
	if !ValidNotificationKind(in.Kind) || in.Revision < 0 {
		return out, Invalid("invalid_notification_request")
	}
	if !notificationID.MatchString(in.ID) {
		return out, NotFound("notification operation not found")
	}
	// A stalled process must not acquire a fresh send window after the receipt's slot expires.
	started := time.Now()
	admit, cancel := context.WithDeadline(ctx, started.Add(5*time.Second))
	defer cancel()
	release, err := s.lock(admit)
	if err != nil {
		return out, err
	}
	defer release()
	var plan notificationPlan
	var token string
	fresh := false
	err = s.write(admit, a, infra || a.session == "", func(q *db.Queries) error {
		var err error
		out, err = notificationReceipt(admit, q, a, in.ID)
		if err == nil {
			if out.Kind != in.Kind || out.Revision != in.Revision {
				return NotFound("notification operation not found")
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		row, err := notificationRow(q.LockNotificationChannel(admit, a.orgID))
		if err != nil {
			return err
		}
		plan, err = s.plans.find(in, a)
		if err != nil {
			return err
		}
		if err = notificationTarget(row, in.Revision, in.Kind, plan.chat); err != nil {
			return err
		}
		if !secret.Enabled() {
			return Conflict("protected_input_required")
		}
		out = NotificationReceipt{ID: in.ID, Kind: in.Kind, Revision: in.Revision, Parts: int16(len(plan.Parts)), State: "saved"}
		switch in.Kind {
		case NotificationPair:
			if err = q.SaveNotificationPair(admit, db.SaveNotificationPairParams{OrgID: a.orgID, BotToken: plan.ciphertext, ChatID: plan.chat}); err != nil {
				return err
			}
		case NotificationEnableInfra:
			if err = q.EnableNotificationInfrastructure(admit, a.orgID); err != nil {
				return err
			}
		default:
			if s.send == nil {
				return Unavailable("notifications_unavailable")
			}
			busy, err := q.NotificationDeliveryBusy(admit, a.orgID)
			if err != nil {
				return err
			}
			if busy {
				return Conflict("notification_busy")
			}
			token, err = notificationEncryptedToken(row)
			if err != nil {
				return err
			}
			out.State = "pending"
		}
		if err = q.PruneNotificationOperations(admit, a.orgID); err != nil {
			return err
		}
		if err = q.AdmitNotificationOperation(admit, db.AdmitNotificationOperationParams{ID: out.ID, OrgID: a.orgID, Actor: a.binding(), Kind: out.Kind, Revision: out.Revision, PartCount: out.Parts, State: out.State}); err != nil {
			return err
		}
		fresh = true
		return nil
	})
	if fresh {
		s.plans.forget(in.ID)
	}
	if err != nil {
		return NotificationReceipt{}, err
	}
	if !fresh || out.State != "pending" {
		return out, nil
	}
	deadline := started.Add(20 * time.Second)
	ctx, cancelSend := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	defer cancelSend()
	if s.stopping.Err() != nil {
		cancelSend()
	}
	stop := context.AfterFunc(s.stopping, cancelSend)
	defer stop()
	out.State = "sent"
	for _, part := range plan.Parts {
		if ctx.Err() != nil || !notificationDeadlineOpen(time.Now(), deadline) {
			out.State = "unknown"
			break
		}
		switch s.send(ctx, token, plan.chat, part) {
		case notify.ManualSent:
			out.Accepted++
			continue
		case notify.ManualRejected:
			out.State = "rejected"
			if out.Accepted > 0 {
				out.State = "partial"
			}
		default:
			out.State = "unknown"
		}
		break
	}
	finish, cancelFinish := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancelFinish()
	err = s.tx(finish, pgx.TxOptions{}, func(tx pgx.Tx) error {
		return db.New(tx).FinishNotificationDelivery(finish, db.FinishNotificationDeliveryParams{ID: out.ID, State: out.State, AcceptedParts: out.Accepted})
	})
	if err != nil {
		return NotificationReceipt{}, notificationError(err)
	}
	return out, nil
}
