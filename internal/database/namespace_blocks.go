package database

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// NamespaceBlockStore holds the registry-wide publisher policy.
type NamespaceBlockStore interface {
	ListBlockedNamespaces(context.Context) ([]string, error)
	SetNamespaceBlocked(ctx context.Context, namespace string, blocked bool) error
}

func (db *PostgreSQL) ListBlockedNamespaces(ctx context.Context) ([]string, error) {
	rows, err := db.pool.Query(ctx, "SELECT namespace FROM blocked_namespaces ORDER BY namespace")
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func (db *PostgreSQL) SetNamespaceBlocked(ctx context.Context, namespace string, blocked bool) error {
	query := "DELETE FROM blocked_namespaces WHERE namespace = $1"
	if blocked {
		query = "INSERT INTO blocked_namespaces (namespace) VALUES ($1) ON CONFLICT DO NOTHING"
	}
	_, err := db.pool.Exec(ctx, query, namespace)
	return err
}
