package database

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/registry/internal/egress"
)

var _ egress.Budget = (*PostgreSQL)(nil)

// ReserveProbe atomically admits a whole probe before any network I/O.
// Serialize only admission, never network access. The next READ COMMITTED
// statement sees the previous replica's committed reservation after the lock.
// The global allowance bounds the rolling ledger to about 1,200 rows.
func (db *PostgreSQL) ReserveProbe(ctx context.Context, p egress.Probe) (bool, error) {
	if p.Requests < 1 || p.Requests > 3 {
		return false, ErrInvalidInput
	}
	var allowed bool
	err := pgx.BeginTxFunc(ctx, db.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('registry.publication_probes', 0))`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM publication_probes WHERE reserved_at <= statement_timestamp()-interval '5 minutes'
  AND cooldown_until <= statement_timestamp()`); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
  INSERT INTO publication_probes(endpoint,namespace,host,ip,requests)
  SELECT $1,$2,$3,$4,$5::smallint
  WHERE NOT EXISTS (SELECT FROM publication_probes
    WHERE (host=$3 OR ip=$4) AND cooldown_until > statement_timestamp())
  AND (SELECT coalesce(sum(requests),0)+$5 <= 120
          AND coalesce(sum(requests) FILTER(WHERE namespace=$2),0)+$5 <= 30
          AND coalesce(sum(requests) FILTER(WHERE host=$3),0)+$5 <= 12
          AND coalesce(sum(requests) FILTER(WHERE ip=$4),0)+$5 <= 24
       FROM publication_probes WHERE reserved_at > statement_timestamp()-interval '1 minute')
  ON CONFLICT (endpoint) DO NOTHING`, p.Endpoint[:], p.Namespace[:], p.Host[:], p.IP[:], p.Requests)
		allowed = tag.RowsAffected() == 1
		return err
	})
	return allowed && err == nil, err
}

func (db *PostgreSQL) CooldownProbe(ctx context.Context, p egress.Probe, delay time.Duration) error {
	if delay <= 0 {
		return ErrInvalidInput
	}
	_, err := db.pool.Exec(ctx, `UPDATE publication_probes
 SET cooldown_until=greatest(cooldown_until,statement_timestamp()+$2::interval)
 WHERE endpoint=$1`, p.Endpoint[:], min(delay, egress.MaxCooldown))
	return err
}
