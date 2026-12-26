package main

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/docker/docker/client"
	"github.com/jackc/pgx/v5"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/link"
	"github.com/proshik/krill/internal/selfupdate"
	"github.com/proshik/krill/internal/traefik"
)

func lockIngressOperation(ctx context.Context, store operationStore) (func(), error) {
	reservation, err := selfupdate.ReserveHostUpdates()
	if err != nil {
		return nil, err
	}
	if err := checkIngressUpdateActors(ctx); err != nil {
		reservation.Close()
		return nil, err
	}
	op, err := store.lock()
	if err != nil {
		reservation.Close()
		return nil, err
	}
	return func() { op.Close(); reservation.Close() }, nil
}

var errIngressOperator = api.Forbidden("ingress operator rights unavailable")

func (c *ingressController) commitAs(actor actionRecord) traefik.IngressCommit {
	return func(ctx context.Context, save func() error) error {
		// The journal lock also gates admission. Never wait for another writer's
		// transaction or an exhausted connection pool for a full request timeout.
		ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
		return pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
			if !actor.authorized(ctx, tx) {
				return errIngressOperator
			}
			return save()
		})
	}
}

func (a actionRecord) authorized(ctx context.Context, q db.DBTX) bool {
	// Relay writes keep all three rows locked through commit. Check wall time
	// after waiting for the locks, not the transaction's start time.
	var allowed bool
	err := q.QueryRow(ctx, `WITH grant_rows AS MATERIALIZED (
 SELECT t.expires_at FROM api_tokens t
 JOIN users u ON u.id=t.user_id JOIN members m ON m.user_id=t.user_id AND m.organization_id=t.org_id
 WHERE t.id=$1 AND t.user_id=$2 AND t.org_id=$3 AND t.level='operator'
 AND u.is_admin AND m.role IN ('owner','admin') FOR SHARE OF t,u,m
) SELECT EXISTS(SELECT 1 FROM grant_rows WHERE expires_at IS NULL OR expires_at>clock_timestamp())`, a.TokenID, a.UserID, a.OrgID).Scan(&allowed)
	return err == nil && allowed
}

func (c *ingressController) mutate(ctx context.Context, id api.Identity, verb string, in api.IngressCommand, engine *client.Client, store operationStore) (out api.IngressResult, dispatch string, err error) {
	t, v, err := operationTrial(ctx, engine, store)
	if err != nil {
		return out, "", err
	}
	b, err := store.loadForTrial(ctx, c.cfg, v)
	if err != nil {
		return out, "", err
	}
	op := b.current()
	if op == nil && v.Plan.OperationID != "" {
		return out, "", errOperationStorage
	}
	if op != nil {
		if err := op.reconcile(v); err != nil {
			return out, "", err
		}
	}
	if verb == "prepare" {
		for _, prev := range b.Entries {
			if prev.RequestID == in.RequestID {
				if prev.Previous != in.ExpectedHead {
					return out, "", api.Conflict("request ID already consumed")
				}
				return prev.result(b.head()), "", nil
			}
		}
		if c.trial != nil || in.ExpectedHead != b.head() || v.Epoch != "" && !v.Released {
			return out, "", api.Conflict("ingress head or owner changed")
		}
		if op != nil && (op.Start.State == "submitted" || op.Start.State == "running") {
			if !canReplaceDispatch(ctx, &op.Start) {
				return out, "", api.Conflict("previous start unresolved")
			}
			op.Start.State = "interrupted"
		}
		if err := verifyTransitionHost(ctx); err != nil {
			return out, "", err
		}
		plan, binding, err := c.prepared(ctx, engine, v.Epoch)
		if err != nil {
			return out, "", err
		}
		op = &ingressOperation{ID: newIngressID(), RequestID: in.RequestID, Previous: in.ExpectedHead, Host: plan.Host, Binding: binding, Prepare: newAction(id)}
		op.Prepare.State = "succeeded"
		op.Prepare.Expires = op.Prepare.At.Add(10 * time.Minute)
		b.Entries = append(b.Entries, op)
		if len(b.Entries) > 17 {
			b.Entries = b.Entries[1:]
		}
		return op.result(b.head()), "", store.save(b)
	}
	if op == nil || op.ID != in.OperationID {
		return out, "", api.Conflict("stale ingress operation")
	}
	actor := newAction(id)
	actor.Invocation = os.Getenv("INVOCATION_ID")
	actor.State = "submitted"
	actor.Dispatch = newIngressID()
	actor.Expires = actor.At.Add(30 * time.Second)
	if existing := op.action(verb, in.Attempt); existing != nil && existing.State != "" {
		if verb == "confirm" && (op.lastReturn() != nil || op.Released) {
			return out, "", api.Conflict("confirmation no longer current")
		}
		if !existing.claimable(existing.Dispatch, actor.Invocation) || existing.TokenID != id.TokenID || op.Released {
			return op.result(b.head()), "", nil
		}
		inactive, err := dispatchInactive(ctx, existing.Dispatch)
		if err != nil {
			return out, "", err
		}
		if !inactive {
			return op.result(b.head()), "", nil
		}
		actor = *existing
	}
	if err := verifyTransitionHost(ctx); err != nil {
		return out, "", err
	}
	if !actor.authorized(ctx, c.pool) {
		return out, "", api.Forbidden("ingress operator rights unavailable")
	}
	if verb == "start" {
		if c.trial != nil || v.Epoch != "" && !v.Released || op.Released || !time.Now().Before(op.Prepare.Expires) {
			return out, "", api.Conflict("fresh ingress preparation required")
		}
		_, binding, err := c.prepared(ctx, engine, v.Epoch)
		if err != nil {
			return out, "", err
		}
		if binding != op.Binding {
			return out, "", api.Conflict("prepared ingress changed")
		}
		op.Start = actor
		if err := store.save(b); err != nil {
			return out, "", err
		}
	} else {
		if t == nil || v.Epoch == "" || v.Released || v.Plan.OperationID != op.ID || v.Plan.ManagementBinding != managementBinding(c.cfg) || v.Plan.App == nil || v.Rotation != nil || v.Handoff != "" {
			return out, "", api.Conflict("expected the current settled ingress owner")
		}
		if verb == "confirm" {
			result, err := c.confirm(ctx, engine, store, b, v, id)
			return result, "", err
		}
		if verb != "return" {
			return out, "", api.Invalid("unsupported ingress command")
		}
		if err := returnPrerequisites(ctx, engine, c.cfg, v); err != nil {
			return out, "", err
		}
		last := op.lastReturn()
		if last == nil && in.Attempt != 1 || last != nil && in.Attempt != last.Attempt && in.Attempt != last.Attempt+1 {
			return out, "", api.Conflict("invalid ingress return attempt")
		}
		if last == nil || in.Attempt != last.Attempt {
			if last != nil {
				if !canReplaceDispatch(ctx, last) {
					return out, "", api.Conflict("previous return unresolved")
				}
				if last.State == "submitted" || last.State == "running" {
					last.State = "interrupted"
				}
			}
			actor.Attempt = in.Attempt
			op.Returns = append(op.Returns, actor)
			if len(op.Returns) > 16 {
				op.Returns = op.Returns[1:]
			}
		}
		if err := t.BeginReturn(ctx, v, c.commitAs(actor), func() error { return store.save(b) }); err != nil {
			if errors.Is(err, errIngressOperator) {
				return out, "", errIngressOperator
			}
			return out, "", api.Unavailable("return outcome uncertain; inspect operation " + op.ID)
		}
	}
	out = op.result(b.head())
	out.Accepted = true
	return out, actor.Dispatch, nil
}

// Caller owns operator.lock. A queued unit can only claim its exact, unexpired
// dispatch in the originating krill.service invocation.
func canReplaceDispatch(ctx context.Context, a *actionRecord) bool {
	if a.claimable(a.Dispatch, os.Getenv("INVOCATION_ID")) {
		return false
	}
	idle, err := dispatchInactive(ctx, a.Dispatch)
	return err == nil && idle
}

func (c *ingressController) confirm(ctx context.Context, engine *client.Client, store operationStore, b operationBook, v traefik.InstalledIngressView, id api.Identity) (api.IngressResult, error) {
	op := b.current()
	if c.trial == nil || c.steady == nil || !c.steady() || c.link.ClientStatus().State != link.StateConnected || op.lastReturn() != nil || op.Start.State != "succeeded" || op.Task == "" || v.Draining || v.Phase != traefik.InstalledIngressPending || !time.Now().Before(v.Due) {
		return api.IngressResult{}, api.Conflict("witnessed pending trial required")
	}
	prep, domain, org, node, err := fixedIngressScope(ctx, engine, c.cfg, c.pool, v.Plan, true)
	if err != nil || node != v.Plan.App.Binding.NodeID || domain.ID != v.Plan.App.DomainID || org != v.Plan.App.Binding.OrgID || prep.AuthorizeReplica(ctx, v.Plan.App.Binding) != nil {
		return api.IngressResult{}, api.Conflict("ingress grant or target changed")
	}
	op.Confirm = newAction(id)
	op.Confirm.Invocation = os.Getenv("INVOCATION_ID")
	op.Confirm.Expires = v.Due
	op.Confirm.State = "running"
	if err := store.save(b); err != nil {
		return api.IngressResult{}, err
	}
	err = confirmInstalledApp(ctx, c.trial, v, c.commitAs(op.Confirm))
	if errors.Is(err, errIngressOperator) {
		op.Confirm = actionRecord{}
		if saveErr := store.save(b); saveErr != nil {
			return api.IngressResult{}, saveErr
		}
		return api.IngressResult{}, errIngressOperator
	}
	op.Confirm.State = "succeeded"
	if err != nil {
		op.Confirm.State = "failed"
		op.Confirm.Reason = "confirmation_unverified"
	}
	if saveErr := store.save(b); saveErr != nil {
		return api.IngressResult{}, saveErr
	}
	if err != nil {
		return api.IngressResult{}, api.Conflict("confirmation unverified; inspect operation")
	}
	return op.result(b.head()), nil
}

func returnPrerequisites(ctx context.Context, engine *client.Client, cfg config.Config, v traefik.InstalledIngressView) error {
	if v.Plan.App == nil || v.Plan.ManagementBinding != managementBinding(cfg) || v.Plan.Host != cfg.IngressPrepareHost {
		return errOperationStorage
	}
	pool, _, _, err := openIngressDB(ctx, cfg, v.Plan)
	if err != nil {
		return err
	}
	defer pool.Close()
	cluster, node, err := verifySingleIngressManager(ctx, engine)
	if err != nil || node != v.Plan.App.Binding.NodeID {
		return errOperationStorage
	}
	prep, err := link.NewIngressReplicaPreparation(link.NewStore(pool), v.Plan.Host, cluster, node)
	if err != nil {
		return err
	}
	if _, err := prep.Prepare(ctx); err != nil {
		return api.Conflict("stock preparation would fail; local recovery required")
	}
	d, err := db.New(pool).GetDomain(ctx, v.Plan.App.DomainID)
	if err != nil || d.Host != v.Plan.Host || d.ApplicationID != v.Plan.App.Binding.AppID {
		return errors.New("installed ingress target changed")
	}
	return nil
}
