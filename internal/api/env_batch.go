package api

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/envtext"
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
	edits := []EnvEdit{edit}
	err := s.dep.WithConfigTx(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		if _, err := q.LockApplicationRow(ctx, app.ID); err != nil {
			return err
		}
		current, err := q.GetApplication(ctx, app.ID)
		if err != nil {
			return err
		}
		return saveEnvEdits(ctx, q, current, edits)
	})
	if errors.Is(err, deploy.ErrConfigTransactionsUnavailable) {
		err = saveEnvEdits(ctx, s.q, app, edits)
	}
	return runtimeError(err)
}

func (b *EnvBatch) save(ctx context.Context, q *db.Queries, app db.Application) error {
	if _, duplicates := envtext.Map(app.EnvText); len(duplicates) > 0 {
		return Conflict("duplicate env keys; resolve in the panel first")
	}
	links, err := q.ListDBLinksByApplication(ctx, app.ID)
	if err != nil {
		return err
	}
	buckets, err := q.ListBucketLinksByApplication(ctx, app.ID)
	if err != nil {
		return err
	}
	linked := map[string]bool{}
	for _, l := range links {
		linked[l.VarName] = true
	}
	for _, l := range buckets {
		linked[l.VarName] = true
	}
	for _, edit := range b.Edits {
		if !edit.Remove && linked[edit.Key] {
			return Conflict("a linked variable would override the literal")
		}
	}
	return saveEnvEdits(ctx, q, app, b.Edits)
}

func saveEnvEdits(ctx context.Context, q *db.Queries, app db.Application, edits []EnvEdit) error {
	text := app.EnvText
	for _, e := range edits {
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
		var err error
		text, err = editEnvLine(text, e.Key, value, e.Remove)
		if err != nil {
			return err
		}
	}
	// Prune stale metadata BEFORE adding any key: a recreated key is secret.
	public := envtext.PublicKeys(app.EnvText, app.EnvPublicKeys)
	return q.UpdateApplicationEnvClassified(ctx, db.UpdateApplicationEnvClassifiedParams{ID: app.ID, EnvText: text, EnvPublicKeys: envtext.PublicKeys(text, public)})
}
