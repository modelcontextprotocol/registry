package database

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"

	"github.com/modelcontextprotocol/registry/internal/telemetry"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
)

// NewCatalogReader opens at most one read-only connection. The publisher
// never runs migrations or borrows connections from a request pool.
func NewCatalogReader(ctx context.Context, uri string) (*PostgreSQL, error) {
	cfg, err := pgxpool.ParseConfig(uri)
	if err != nil {
		return nil, err
	}
	cfg.MaxConns, cfg.MinConns = 1, 0
	cfg.MaxConnIdleTime = time.Minute
	cfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	cfg.ConnConfig.RuntimeParams["application_name"] = "ai-catalog-publisher"
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = "55000"
	tracer, err := telemetry.NewDatabaseMetrics(otel.Meter("mcp_registry.database"))
	if err != nil {
		return nil, err
	}
	cfg.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &PostgreSQL{pool: pool}, nil
}

// VisitLatestRemoteServers reads the entire public remote listing in one statement
// snapshot. A deprecated or package-only latest version must not resurrect an
// older remote. Stable ordering keeps the catalog ETag reproducible.
func (db *PostgreSQL) VisitLatestRemoteServers(ctx context.Context, visit func(apiv0.ServerJSON) error) error {
	ctx = telemetry.WithDatabaseOperation(ctx, "ai_catalog")
	rows, err := db.pool.Query(ctx, `
		SELECT value - ARRAY['packages', '_meta']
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
