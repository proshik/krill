package api

import (
	"context"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/envtext"
	"github.com/proshik/krill/internal/oplock"
)

// Link and metrics writers must reserve the name space before reading env_text.
func EnvReservationLock(appID int64) string { return "app-env:" + strconv.FormatInt(appID, 10) }

type EnvEdit struct {
	Key    string  `json:"key"`
	Value  *string `json:"value,omitempty"`
	Remove bool    `json:"remove,omitempty"`
}

type EnvBatch struct {
	Edits []EnvEdit `json:"edits"`
}

func (s *Service) saveSingleEnv(ctx context.Context, app db.Application, edit EnvEdit) error {
	key := EnvReservationLock(app.ID)
	if err := oplock.Acquire(ctx, key); err != nil {
		return runtimeError(err)
	}
	defer oplock.Release(key)
	err := s.envTx(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
		q := db.New(tx)
		if _, err := q.LockApplicationRow(ctx, app.ID); err != nil {
			return err
		}
		current, err := q.GetApplication(ctx, app.ID)
		if err != nil {
			return err
		}
		if current.EnvironmentID != app.EnvironmentID {
			return NotFound("application not found")
		}
		// Both transports carry the live bearer in context. A role can change
		// while the writer waits for the name reservation or the app row.
		id, bearer := IdentityFrom(ctx)
		if bearer {
			if err := lockRuntimeGrant(ctx, tx, id); err != nil {
				return err
			}
			chain, err := q.GetApplicationChain(ctx, app.ID)
			if err != nil {
				return err
			}
			if chain.OrgID != id.OrgID {
				return NotFound("application not found")
			}
		}
		if err := saveEnvEdits(ctx, q, current, []EnvEdit{edit}); err != nil {
			return err
		}
		if bearer {
			return lockRuntimeGrant(ctx, tx, id)
		}
		return nil
	})
	return runtimeError(err)
}

func (b *EnvBatch) save(ctx context.Context, q *db.Queries, app db.Application) error {
	if _, duplicates := envtext.Map(app.EnvText); len(duplicates) > 0 {
		return Conflict("duplicate env keys; resolve in the panel first")
	}
	return saveEnvEdits(ctx, q, app, b.Edits)
}

var (
	ErrLinkedEnv    = Conflict("a linked variable would override the literal")
	ErrDuplicateEnv = Conflict("duplicate env keys")
	ErrMetricsEnv   = Conflict("reserved metrics variable")
)

func linkedEnv(ctx context.Context, q *db.Queries, appID int64) (map[string]bool, error) {
	links, err := q.ListDBLinksByApplication(ctx, appID)
	if err != nil {
		return nil, err
	}
	buckets, err := q.ListBucketLinksByApplication(ctx, appID)
	if err != nil {
		return nil, err
	}
	linked := map[string]bool{}
	for _, l := range links {
		linked[l.VarName] = true
	}
	for _, l := range buckets {
		linked[l.VarName] = true
	}
	return linked, nil
}

// SaveEnvForm replaces the locked draft. Only the panel may explicitly
// classify keys; an absent classification preserves surviving public keys.
func SaveEnvForm(ctx context.Context, q *db.Queries, app db.Application, text string, public []string) error {
	keys, duplicates := envtext.Map(text)
	if len(duplicates) != 0 {
		return ErrDuplicateEnv
	}
	if _, exists := keys[app.MetricsTokenEnv]; app.MetricsEnabled && exists {
		return ErrMetricsEnv
	}
	linked, err := linkedEnv(ctx, q, app.ID)
	if err != nil {
		return err
	}
	for key := range keys {
		if linked[key] {
			return ErrLinkedEnv
		}
	}
	return saveEnvText(ctx, q, app, text, public)
}

func saveEnvEdits(ctx context.Context, q *db.Queries, app db.Application, edits []EnvEdit) error {
	linked, err := linkedEnv(ctx, q, app.ID)
	if err != nil {
		return err
	}
	text := app.EnvText
	for _, e := range edits {
		if !e.Remove && linked[e.Key] {
			return ErrLinkedEnv
		}
		var value string
		if e.Value != nil {
			value = *e.Value
		}
		if strings.ContainsRune(value, 0) {
			return Invalid("invalid env value")
		}
		if err := validateEnvEdit(app, e.Key, value, e.Remove); err != nil {
			return err
		}
		text, err = editEnvLine(text, e.Key, value, e.Remove)
		if err != nil {
			return err
		}
	}
	return saveEnvText(ctx, q, app, text, nil)
}

func saveEnvText(ctx context.Context, q *db.Queries, app db.Application, text string, public []string) error {
	if public == nil {
		// Prune stale metadata BEFORE adding any key: a recreated key is secret.
		public = envtext.PublicKeys(app.EnvText, app.EnvPublicKeys)
	}
	return q.UpdateApplicationEnvClassified(ctx, db.UpdateApplicationEnvClassifiedParams{ID: app.ID, EnvText: text, EnvPublicKeys: envtext.PublicKeys(text, public)})
}
