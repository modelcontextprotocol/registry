package database

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var ErrGitHubOwner = errors.New("GitHub namespace ownership could not be verified. Sign in again or contact the registry maintainers for recovery")

type githubOwner struct {
	namespace      string
	existingServer string
	id             int64
}
type githubOwnerKey struct{}

// WithGitHubOwner scopes the verified permission to the write transaction.
func WithGitHubOwner(ctx context.Context, namespace string, id int64) context.Context {
	return context.WithValue(ctx, githubOwnerKey{}, githubOwner{namespace: strings.ToLower(namespace), id: id})
}

// WithGitHubExistingServer confines a matching owner ID to one existing server.
func WithGitHubExistingServer(ctx context.Context, name string, id int64) context.Context {
	namespace, _, _ := strings.Cut(name, "/")
	return context.WithValue(ctx, githubOwnerKey{}, githubOwner{namespace: strings.ToLower(namespace), id: id, existingServer: name})
}

// Recheck the block on the normalized namespace in the write transaction.
// Verified ownership supersedes the reviewed ID. Deferred and paused rows have neither.
const githubServerOwnerIDSQL = `SELECT COALESCE(o.owner_id, o.cutover_id) FROM github_namespace_owners o
	WHERE o.namespace = lower(split_part($1::text, '/', 1))
	  AND NOT o.require_login
	  AND (o.owner_id IS NOT NULL OR o.cutover_id IS NOT NULL)
	  AND NOT EXISTS (SELECT 1 FROM github_namespace_rollout)
	  AND EXISTS (SELECT 1 FROM servers WHERE server_name = $1)
	  AND NOT EXISTS (SELECT 1 FROM blocked_namespaces b
	      WHERE o.namespace = b.namespace OR starts_with(o.namespace, b.namespace || '.'))`

func (db *PostgreSQL) GitHubServerOwnerID(ctx context.Context, serverName string) (int64, error) {
	var id int64
	err := db.pool.QueryRow(ctx, githubServerOwnerIDSQL, serverName).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// Recheck after validation and hold the ownership row through the write.
// This path never claims a namespace or falls back to a login-only grant.
func acquireExistingGitHubLock(ctx context.Context, tx pgx.Tx, owner githubOwner, lockID int64) error {
	tag, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($3)
		WHERE $2::bigint = (`+githubServerOwnerIDSQL+` FOR SHARE)`, owner.existingServer, owner.id, lockID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrGitHubOwner
	}
	return nil
}

// A binding and the first publish commit together. The namespace primary key
// also serializes first publishes of different servers under the same login.
func acquireGitHubPublishLock(ctx context.Context, tx pgx.Tx, owner githubOwner, lockID int64, serverName string) error {
	// Send one batch, but keep separate READ COMMITTED snapshots. A writer
	// that waits for activation must see the reservations in the next statement.
	batch := &pgx.Batch{}
	batch.Queue(`SELECT 1 FROM github_namespace_rollout FOR SHARE`)

	// Keep the ownership table write lock for cutover, even for an existing
	// namespace. Never claim a pre-existing, untracked listing.
	batch.Queue(`INSERT INTO github_namespace_owners (namespace, owner_id)
		SELECT $1::text, $2::bigint
		WHERE $2::bigint > 0 AND NOT EXISTS (SELECT 1 FROM github_namespace_rollout)
		  AND NOT EXISTS (
			SELECT 1 FROM servers
			WHERE lower(reverse(split_part(server_name, '/', 1))) = reverse($1::text)
		) ON CONFLICT (namespace) DO NOTHING`, owner.namespace, owner.id)

	// Recheck after a concurrent first publish. Lock the server only when
	// rollout is still pending or the grant is valid for this namespace.
	var locked bool
	batch.Queue(`SELECT pg_advisory_xact_lock($3)
		WHERE EXISTS (SELECT 1 FROM github_namespace_rollout)
		   OR ($2::bigint > 0 AND (
			SELECT CASE
				WHEN $4::text = ANY(reserved_servers) THEN false
				WHEN owner_id IS NOT NULL THEN owner_id = $2
				WHEN cutover_at IS NULL THEN true
				ELSE cutover_id = $2 END
			FROM github_namespace_owners WHERE namespace = $1 FOR SHARE
		))`, owner.namespace, owner.id, lockID, serverName).Exec(func(tag pgconn.CommandTag) error {
		locked = tag.RowsAffected() == 1
		return nil
	})
	if err := tx.SendBatch(ctx, batch).Close(); err != nil {
		return err
	}
	if !locked {
		return ErrGitHubOwner
	}
	return nil
}
