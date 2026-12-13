package database

import (
	"context"

	"github.com/jackc/pgx/v5"

	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
)

// VisitLatestRemoteServers reads the entire public remote listing in one statement
// snapshot. A deprecated or package-only latest version must not resurrect an
// older remote. Stable ordering keeps the catalog ETag reproducible.
func (db *PostgreSQL) VisitLatestRemoteServers(ctx context.Context, visit func(apiv0.ServerJSON) error) error {
	rows, err := db.pool.Query(ctx, `
		SELECT value - 'packages' - '_meta'
		FROM servers
		WHERE is_latest AND status = 'active' AND value->'remotes'->0 IS NOT NULL
		ORDER BY server_name`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		server, err := pgx.RowTo[apiv0.ServerJSON](rows)
		if err != nil {
			return err
		}
		if err := visit(server); err != nil {
			return err
		}
	}
	return rows.Err()
}
