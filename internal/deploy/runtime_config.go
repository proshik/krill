package deploy

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var ErrConfigTransactionsUnavailable = errors.New("transactional application store unavailable")

type ConfigTx func(context.Context, pgx.TxOptions, func(pgx.Tx) error) error

// PoolConfigTx lets the reduced ingress runtime edit drafts without a deployer.
func PoolConfigTx(pool *pgxpool.Pool) ConfigTx {
	return func(ctx context.Context, opts pgx.TxOptions, fn func(pgx.Tx) error) error {
		return pgx.BeginTxFunc(ctx, pool, opts, fn)
	}
}

// WithConfigTx uses the same database as the deployment snapshot.
func (d *Deployer) WithConfigTx(ctx context.Context, opts pgx.TxOptions, fn func(pgx.Tx) error) error {
	if d != nil {
		if store, ok := d.store.(*DBStore); ok && store.pool != nil {
			return pgx.BeginTxFunc(ctx, store.pool, opts, fn)
		}
	}
	return ErrConfigTransactionsUnavailable
}
