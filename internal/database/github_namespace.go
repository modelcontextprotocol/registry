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
	namespace string
	id        int64
}
type githubOwnerKey struct{}

// WithGitHubOwner scopes the verified permission to the write transaction.
func WithGitHubOwner(ctx context.Context, namespace string, id int64) context.Context {
	return context.WithValue(ctx, githubOwnerKey{}, githubOwner{strings.ToLower(namespace), id})
}

// A binding and the first publish commit together. The namespace primary key
// also serializes first publishes of different servers under the same login.
func acquireGitHubPublishLock(ctx context.Context, tx pgx.Tx, owner githubOwner, lockID int64) error {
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
				WHEN owner_id IS NOT NULL THEN owner_id = $2
				WHEN cutover_at IS NULL THEN true
				ELSE cutover_id = $2 END
			FROM github_namespace_owners WHERE namespace = $1 FOR SHARE
		))`, owner.namespace, owner.id, lockID).Exec(func(tag pgconn.CommandTag) error {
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
