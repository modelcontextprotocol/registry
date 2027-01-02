package database

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"

	"github.com/modelcontextprotocol/registry/internal/telemetry"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

// PostgreSQL is an implementation of the Database interface using PostgreSQL
type PostgreSQL struct {
	updatedPageHints updatedPageHints
	pool             *pgxpool.Pool
	poolMetrics      metric.Registration
	listingMetrics   metric.Int64Counter
}

// Executor is an interface for executing queries (satisfied by both pgx.Tx and pgxpool.Pool)
type Executor interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// getExecutor returns the appropriate executor (transaction or pool)
func (db *PostgreSQL) getExecutor(tx pgx.Tx) Executor {
	if tx != nil {
		return tx
	}
	return db.pool
}

// NewPostgreSQL creates a new instance of the PostgreSQL database
func NewPostgreSQL(ctx context.Context, connectionURI string) (*PostgreSQL, error) {
	return NewPostgreSQLWithPoolLimits(ctx, connectionURI, PoolLimits{MaxConns: 60, MinConns: 10})
}

// NewPostgreSQLWithPoolLimits sets an explicit per-replica connection budget.
func NewPostgreSQLWithPoolLimits(ctx context.Context, connectionURI string, limits PoolLimits) (*PostgreSQL, error) {
	if err := limits.Validate(); err != nil {
		return nil, err
	}
	// Parse connection config for pool settings
	config, err := pgxpool.ParseConfig(connectionURI)
	if err != nil {
		return nil, fmt.Errorf("failed to parse PostgreSQL config: %w", err)
	}

	// Keep the aggregate budget bounded when changing the replica count. The
	// default constructor retains the existing 60 maximum / 10 minimum.
	config.MaxConns = limits.MaxConns
	config.MinConns = limits.MinConns
	config.MaxConnIdleTime = 30 * time.Minute // Keep connections available for bursts
	config.MaxConnLifetime = 2 * time.Hour    // Refresh connections regularly for stability
	dbMetrics, err := telemetry.NewDatabaseMetrics(otel.Meter("mcp_registry.database"))
	if err != nil {
		return nil, fmt.Errorf("initialize database metrics: %w", err)
	}
	config.ConnConfig.Tracer = dbMetrics

	// Create connection pool with configured settings
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("failed to create PostgreSQL pool: %w", err)
	}
	initialized := false
	defer func() {
		if !initialized {
			pool.Close()
		}
	}()

	// Test the connection
	if err = pool.Ping(ctx); err != nil {
		return nil, fmt.Errorf("failed to ping PostgreSQL: %w", err)
	}

	// Run migrations using a single connection from the pool
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to acquire connection for migrations: %w", err)
	}
	defer conn.Release()

	migrator := NewMigrator(conn.Conn())
	if err := migrator.Migrate(ctx); err != nil {
		return nil, fmt.Errorf("failed to run database migrations: %w", err)
	}
	registration, err := dbMetrics.ObservePool(pool)
	if err != nil {
		return nil, fmt.Errorf("observe database pool: %w", err)
	}
	listingMetrics, err := otel.Meter("mcp_registry.database").Int64Counter("mcp_registry.db.listing_json.rows", metric.WithDescription("Listing rows served from prepared JSON or normalization fallback"))
	if err != nil {
		_ = registration.Unregister()
		return nil, fmt.Errorf("initialize listing metrics: %w", err)
	}
	initialized = true

	return &PostgreSQL{
		listingMetrics: listingMetrics,
		pool:           pool,
		poolMetrics:    registration,
	}, nil
}

// buildFilterConditions constructs WHERE clause conditions from a ServerFilter
//
//nolint:unparam // argIndex is always 1 currently but kept for API flexibility
func buildFilterConditions(filter *ServerFilter, argIndex int) ([]string, []any, int) {
	var conditions []string
	var args []any

	if filter == nil {
		return conditions, args, argIndex
	}

	if filter.Name != nil {
		conditions = append(conditions, fmt.Sprintf("server_name = $%d", argIndex))
		args = append(args, *filter.Name)
		argIndex++
	}
	if filter.RemoteURL != nil {
		// Use a JSONB containment predicate so the planner can use the GIN index
		// idx_servers_json_remotes on (value -> 'remotes'). The previously-used
		// EXISTS / jsonb_array_elements / ->> form is logically equivalent but
		// the planner can't translate the per-row array unfolding into a GIN
		// search — it falls back to scanning every row. The former URL uniqueness
		// check in the publish path ran this filter and was measured at ~10s on prod's
		// 21K-row table on 2026-04-28; the containment form is GIN-indexable and
		// completes in low single-digit ms.
		conditions = append(conditions, fmt.Sprintf("value -> 'remotes' @> jsonb_build_array(jsonb_build_object('url', $%d::text))", argIndex))
		args = append(args, *filter.RemoteURL)
		argIndex++
	}
	if filter.UpdatedSince != nil {
		conditions = append(conditions, fmt.Sprintf("updated_at > $%d", argIndex))
		args = append(args, *filter.UpdatedSince)
		argIndex++
	}
	if filter.SubstringName != nil {
		// Escape LIKE metacharacters so that user input cannot expand into
		// wildcard matches (e.g. `?search=_` matching every single-char name,
		// `?search=%` matching everything). Order matters: backslashes must be
		// escaped first so subsequent escape backslashes are not double-escaped.
		escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(*filter.SubstringName)
		conditions = append(conditions, fmt.Sprintf("server_name ILIKE $%d ESCAPE '\\'", argIndex))
		args = append(args, "%"+escaped+"%")
		argIndex++
		// check_server_name_format guarantees one namespace/path separator. A search
		// spanning it must match a suffix of the namespace. This narrows full
		// name searches before the original substring predicate is rechecked.
		if namespace, _, ok := strings.Cut(*filter.SubstringName, "/"); ok && len(namespace) >= 3 {
			reversed := []rune(namespace)
			for i, j := 0, len(reversed)-1; i < j; i, j = i+1, j-1 {
				reversed[i], reversed[j] = reversed[j], reversed[i]
			}
			prefix := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(string(reversed))
			conditions = append(conditions, fmt.Sprintf("lower(reverse(split_part(server_name, '/', 1))) LIKE lower($%d) ESCAPE '\\'", argIndex))
			args = append(args, prefix+"%")
			argIndex++
		}
	}
	if filter.Version != nil {
		conditions = append(conditions, fmt.Sprintf("version = $%d", argIndex))
		args = append(args, *filter.Version)
		argIndex++
	}
	if filter.IsLatest != nil {
		conditions = append(conditions, fmt.Sprintf("is_latest = $%d", argIndex))
		args = append(args, *filter.IsLatest)
		argIndex++
	}
	if filter.IncludeDeleted == nil || !*filter.IncludeDeleted {
		conditions = append(conditions, "status != 'deleted'")
	}

	return conditions, args, argIndex
}

// addCursorCondition adds pagination cursor condition to WHERE clause.
//
// The compound cursor uses a row-constructor comparison so PostgreSQL can seek
// directly into the (server_name, version) B-tree index. The OR-decomposed form
// `server_name > X OR (server_name = X AND version > Y)` is logically equivalent
// but PostgreSQL's planner cannot use it for an index seek — it scans the index
// from the start and filters everything before the cursor, making cost grow
// linearly with cursor depth (a 20K-row table at a deep cursor took ~760ms in
// prod). The row-constructor form `(server_name, version) > (X, Y)` is special-
// cased and stays constant-time regardless of cursor depth.
func addCursorCondition(cursor string, argIndex int) (string, []any, int) {
	if cursor == "" {
		return "", nil, argIndex
	}

	// Parse cursor format: "serverName:version"
	parts := strings.SplitN(cursor, ":", 2)
	if len(parts) == 2 {
		cursorServerName := parts[0]
		cursorVersion := parts[1]
		condition := fmt.Sprintf("(server_name, version) > ($%d, $%d)", argIndex, argIndex+1)
		return condition, []any{cursorServerName, cursorVersion}, argIndex + 2
	}

	// Fallback for malformed cursor - treat as server name only for backwards compatibility
	condition := fmt.Sprintf("server_name > $%d", argIndex)
	return condition, []any{cursor}, argIndex + 1
}

// filteredPageQuery fetches payloads only after selecting a filtered page's keys.
func filteredPageQuery(filter *ServerFilter, ordinary, whereClause string, limitExpression string, prepared bool, strategy updatedPageStrategy) string {
	if filter == nil || (filter.SubstringName == nil && filter.UpdatedSince == nil) {
		return ordinary
	}
	// Select the page using only its keys before fetching JSON payloads.
	payload := "s.value"
	if prepared {
		payload = listingPayload("s.")
	}
	if filter.UpdatedSince != nil && filter.SubstringName == nil {
		return updatedPageQuery(whereClause, limitExpression, payload, prepared, strategy)
	}
	// For substring searches, a small LIMIT can favor scanning most of the
	// ordered index over a selective GIN lookup. Plan for a larger key batch;
	// the outer LIMIT still defines the exact page before payload fetch.
	candidateLimit := fmt.Sprintf("GREATEST(%s, 8192)", limitExpression)
	return fmt.Sprintf(`
        WITH candidates AS MATERIALIZED (
            SELECT server_name, version FROM servers
            %s
            ORDER BY server_name, version
            LIMIT %s
        )
        SELECT s.server_name, s.version, s.status, s.status_changed_at, s.status_message,
               s.published_at, s.updated_at, s.is_latest, %s
        FROM (
            SELECT server_name, version FROM candidates
            ORDER BY server_name, version
            LIMIT %s
        ) page
        JOIN servers s USING (server_name, version)
        ORDER BY s.server_name, s.version
    `, whereClause, candidateLimit, payload, limitExpression)
}

// cacheUpdatedPage bounds the extra statement-cache shapes to the two common
// page sizes. Every shape respects the configured connection execution mode.
func cacheUpdatedPage(filter *ServerFilter, limit int) bool {
	return filter != nil && filter.UpdatedSince != nil &&
		filter.SubstringName == nil && filter.Name == nil && filter.Version == nil &&
		filter.IsLatest == nil && filter.RemoteURL == nil && (limit == 1 || limit == 100)
}

func filteredQueryArgs(filter *ServerFilter, args []any) []any {
	if filter != nil && filter.SubstringName != nil {
		// Search selectivity varies greatly. Use an unnamed
		// extended-protocol query so PostgreSQL plans for these parameter values
		// instead of reusing one generic plan for every term.
		return append([]any{pgx.QueryExecModeExec}, args...)
	}
	return args
}

func (db *PostgreSQL) ListServers(ctx context.Context, tx pgx.Tx, filter *ServerFilter, cursor string, limit int) (_ []*apiv0.ServerResponse, _ string, resultErr error) {
	diagnostic := telemetry.ListingFromContext(ctx)
	defer func() { diagnostic.DatabaseDone(resultErr) }()
	page, err := db.listServerRows(ctx, tx, filter, cursor, limit, false)
	if err != nil {
		return nil, "", err
	}
	results, err := decodeListingPage(ctx, page, diagnostic)
	if err != nil {
		return nil, "", err
	}
	if limit <= 0 {
		limit = 10
	}
	nextCursor := ""
	if len(results) > 0 && len(results) >= limit {
		last := results[len(results)-1]
		nextCursor = last.Server.Name + ":" + last.Server.Version
	}
	return results, nextCursor, nil
}

func (db *PostgreSQL) listServerRows(
	ctx context.Context,
	tx pgx.Tx,
	filter *ServerFilter,
	cursor string,
	limit int,
	prepared bool,
) ([]listingRow, error) {
	diagnostic := telemetry.ListingFromContext(ctx)
	operation := "list"
	switch {
	case filter != nil && filter.SubstringName != nil:
		operation = "list_search"
	case filter != nil && filter.UpdatedSince != nil:
		operation = "list_updated"
	case cursor != "":
		operation = "list_page"
	}
	ctx = telemetry.WithDatabaseOperation(ctx, operation)
	if limit <= 0 {
		limit = 10
	}

	shape := telemetry.ListingShape{Cursor: cursor != "", Limit: limit}
	if filter != nil {
		shape.Search = filter.SubstringName != nil
		shape.Updated = filter.UpdatedSince != nil
		shape.Latest = filter.IsLatest != nil && *filter.IsLatest
		shape.Version = filter.Version != nil
		shape.IncludeDeleted = filter.IncludeDeleted != nil && *filter.IncludeDeleted
	}
	diagnostic.SetShape(shape)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// Build WHERE clause conditions
	argIndex := 1
	whereConditions, args, argIndex := buildFilterConditions(filter, argIndex)

	// Add cursor pagination
	cursorCondition, cursorArgs, argIndex := addCursorCondition(cursor, argIndex)
	if cursorCondition != "" {
		whereConditions = append(whereConditions, cursorCondition)
		args = append(args, cursorArgs...)
	}

	// Build the WHERE clause
	whereClause := ""
	if len(whereConditions) > 0 {
		whereClause = "WHERE " + strings.Join(whereConditions, " AND ")
	}

	// Select prepared bytes only for HTTP serialization; typed callers retain JSONB.
	payload := "value"
	if prepared {
		payload = listingPayload("")
	}
	cachePage := cacheUpdatedPage(filter, limit)
	limitExpression := fmt.Sprintf("$%d", argIndex)
	if cachePage {
		// Only the validated constants 1 and 100 are embedded. Cutoffs and
		// cursors remain parameters. This gives generic plans an exact page
		// bound without forcing generic planning for other query shapes.
		limitExpression = fmt.Sprintf("%d", limit)
	}
	query := fmt.Sprintf(`
        SELECT server_name, version, status, status_changed_at, status_message, published_at, updated_at, is_latest, %s
        FROM servers
        %s
        ORDER BY server_name, version
        LIMIT %s
    `, payload, whereClause, limitExpression)
	strategy := db.chooseUpdatedPageStrategy(tx, filter, limit, cursorArgs)
	query = filteredPageQuery(filter, query, whereClause, limitExpression, prepared, strategy)
	if !cachePage {
		args = append(args, limit)
	}
	// Respect the connection's execution mode, including disabled caches.
	// Incremental queries retain binary results with the default pgx mode.
	args = filteredQueryArgs(filter, args)

	rows, err := db.getExecutor(tx).Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query servers: %w", err)
	}
	return db.readUpdatedPageRows(ctx, rows, diagnostic, prepared, strategy, filter)
}

type listingRow struct {
	metadata      apiv0.RegistryExtensions
	value         []byte
	name, version string
	prepared      bool
}

func readListingRows(ctx context.Context, rows pgx.Rows, diagnostic *telemetry.ListingDiagnostic, prepared bool, observation *updatedPageObservation) ([]listingRow, error) {
	defer rows.Close()

	// Copy the bounded page before decoding JSON. Exhausting/closing pooled rows
	// releases the connection, so application CPU work cannot keep it occupied.
	// Within a caller-owned transaction, closing rows only frees the transaction
	// for its next query; the caller still owns the transaction's connection.
	var page []listingRow
	diagnostic.Phase("row_fetch")
	for rows.Next() {
		diagnostic.Phase("row_fetch")
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var status string
		var row listingRow
		meta := &row.metadata
		// pgx scans JSONB/bytea into owned bytes, valid after Next and Close.
		dest := []any{&row.name, &row.version, &status, &meta.StatusChangedAt, &meta.StatusMessage,
			&meta.PublishedAt, &meta.UpdatedAt, &meta.IsLatest, &row.value}
		if prepared {
			dest = append(dest, &row.prepared)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("failed to scan server row: %w", err)
		}
		if observation != nil && observation.consume(row) {
			continue
		}
		diagnostic.RowReceived()
		meta.Status = model.Status(status)
		diagnostic.AddBytes(len(row.value))
		page = append(page, row)
		// The next Next/Close can wait on the database again.
		diagnostic.Phase("row_fetch")
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating rows: %w", err)
	}

	return page, nil
}

func decodeListingPage(ctx context.Context, page []listingRow, diagnostic *telemetry.ListingDiagnostic) ([]*apiv0.ServerResponse, error) {
	var results []*apiv0.ServerResponse
	diagnostic.Phase("row_decode")
	for i := range page {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var serverJSON apiv0.ServerJSON
		if err := json.Unmarshal(page[i].value, &serverJSON); err != nil {
			return nil, fmt.Errorf("failed to unmarshal server JSON: %w", err)
		}
		page[i].value = nil // Drop each copied payload as its decoded form replaces it.
		results = append(results, &apiv0.ServerResponse{
			Server: serverJSON,
			Meta:   apiv0.ResponseMeta{Official: &page[i].metadata},
		})
	}

	return results, nil
}

// GetServerByName retrieves the latest version of a server by server name
func (db *PostgreSQL) GetServerByName(ctx context.Context, tx pgx.Tx, serverName string, includeDeleted bool) (*apiv0.ServerResponse, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// Build filter conditions
	isLatest := true
	filter := &ServerFilter{
		Name:           &serverName,
		IsLatest:       &isLatest,
		IncludeDeleted: &includeDeleted,
	}

	argIndex := 1
	whereConditions, args, _ := buildFilterConditions(filter, argIndex)

	whereClause := ""
	if len(whereConditions) > 0 {
		whereClause = "WHERE " + strings.Join(whereConditions, " AND ")
	}

	query := fmt.Sprintf(`
		SELECT server_name, version, status, status_changed_at, status_message, published_at, updated_at, is_latest, value
		FROM servers
		%s
		ORDER BY published_at DESC
		LIMIT 1
	`, whereClause)

	var name, version, status string
	var statusChangedAt, publishedAt, updatedAt time.Time
	var statusMessage *string
	var valueJSON []byte

	err := db.getExecutor(tx).QueryRow(ctx, query, args...).Scan(&name, &version, &status, &statusChangedAt, &statusMessage, &publishedAt, &updatedAt, &isLatest, &valueJSON)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("failed to get server by name: %w", err)
	}

	// Parse the ServerJSON from JSONB
	var serverJSON apiv0.ServerJSON
	if err := json.Unmarshal(valueJSON, &serverJSON); err != nil {
		return nil, fmt.Errorf("failed to unmarshal server JSON: %w", err)
	}

	// Build ServerResponse with separated metadata
	serverResponse := &apiv0.ServerResponse{
		Server: serverJSON,
		Meta: apiv0.ResponseMeta{
			Official: &apiv0.RegistryExtensions{
				Status:          model.Status(status),
				StatusChangedAt: statusChangedAt,
				StatusMessage:   statusMessage,
				PublishedAt:     publishedAt,
				UpdatedAt:       updatedAt,
				IsLatest:        isLatest,
			},
		},
	}

	return serverResponse, nil
}

// GetServerByNameAndVersion retrieves a specific version of a server by server name and version
func (db *PostgreSQL) GetServerByNameAndVersion(ctx context.Context, tx pgx.Tx, serverName string, version string, includeDeleted bool) (*apiv0.ServerResponse, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// Build filter conditions
	filter := &ServerFilter{
		Name:           &serverName,
		Version:        &version,
		IncludeDeleted: &includeDeleted,
	}

	argIndex := 1
	whereConditions, args, _ := buildFilterConditions(filter, argIndex)

	whereClause := ""
	if len(whereConditions) > 0 {
		whereClause = "WHERE " + strings.Join(whereConditions, " AND ")
	}

	query := fmt.Sprintf(`
		SELECT server_name, version, status, status_changed_at, status_message, published_at, updated_at, is_latest, value
		FROM servers
		%s
		LIMIT 1
	`, whereClause)

	var name, vers, status string
	var statusChangedAt, publishedAt, updatedAt time.Time
	var statusMessage *string
	var isLatest bool
	var valueJSON []byte

	err := db.getExecutor(tx).QueryRow(ctx, query, args...).Scan(&name, &vers, &status, &statusChangedAt, &statusMessage, &publishedAt, &updatedAt, &isLatest, &valueJSON)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("failed to get server by name and version: %w", err)
	}

	// Parse the ServerJSON from JSONB
	var serverJSON apiv0.ServerJSON
	if err := json.Unmarshal(valueJSON, &serverJSON); err != nil {
		return nil, fmt.Errorf("failed to unmarshal server JSON: %w", err)
	}

	// Build ServerResponse with separated metadata
	serverResponse := &apiv0.ServerResponse{
		Server: serverJSON,
		Meta: apiv0.ResponseMeta{
			Official: &apiv0.RegistryExtensions{
				Status:          model.Status(status),
				StatusChangedAt: statusChangedAt,
				StatusMessage:   statusMessage,
				PublishedAt:     publishedAt,
				UpdatedAt:       updatedAt,
				IsLatest:        isLatest,
			},
		},
	}

	return serverResponse, nil
}

// ListRestoreCandidates omits the JSON payload when rechecking under the publish lock.
func (db *PostgreSQL) ListRestoreCandidates(ctx context.Context, tx pgx.Tx, name string, version *string, withContent bool) ([]RestoreCandidate, error) {
	rows, err := db.getExecutor(tx).Query(ctx, `SELECT version, updated_at, moderation_hold, CASE WHEN $3::boolean THEN value END
		FROM servers WHERE server_name = $1 AND ($2::varchar IS NULL OR version = $2) AND status = 'deleted'
		ORDER BY published_at DESC`, name, version, withContent)
	if err != nil {
		return nil, err
	}
	// Bound the JSON decoded into memory, independently of the number of
	// versions. The locked metadata-only recheck never fetches these bytes.
	remaining := 4 << 20
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (RestoreCandidate, error) {
		remaining -= len(row.RawValues()[3])
		if remaining < 0 {
			return RestoreCandidate{}, errors.New("restore exceeds 4 MiB of version data; restore individual versions first")
		}
		return pgx.RowToStructByPos[RestoreCandidate](row)
	})
}

// ListVersionMetadata includes deleted versions for the all-deleted fallback.
func (db *PostgreSQL) ListVersionMetadata(ctx context.Context, tx pgx.Tx, serverName string) ([]VersionMetadata, error) {
	rows, err := db.getExecutor(tx).Query(ctx, `SELECT version, status, published_at
		FROM servers WHERE server_name = $1 ORDER BY published_at DESC`, serverName)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[VersionMetadata])
}

// The cursor carries both ordering keys at PostgreSQL precision. This avoids
// re-reading the anchor row after a withdrawal or scanning past older pages.
func versionPageAnchor(serverName, cursor string) (time.Time, string, error) {
	rest, matches := strings.CutPrefix(cursor, serverName+":")
	stamp, version, ok := strings.Cut(rest, ":")
	micros, err := strconv.ParseInt(stamp, 10, 64)
	if !matches || !ok || err != nil || micros <= 0 || version == "" || strings.ContainsRune(version, 0) || !utf8.ValidString(version) {
		return time.Time{}, "", ErrInvalidInput
	}
	return time.UnixMicro(micros), version, nil
}

// ListServerVersions returns a page in descending publication order.
func (db *PostgreSQL) ListServerVersions(ctx context.Context, tx pgx.Tx, serverName string, includeDeleted bool, cursor string, limit int) ([]*apiv0.ServerResponse, string, error) {
	if limit < 1 || limit > 100 {
		return nil, "", ErrInvalidInput
	}
	// Page over the covering index first. Selecting value directly can make
	// PostgreSQL scan the global publication index and filter unrelated servers.
	where := "server_name = $1"
	args := []any{serverName, limit + 1}
	if !includeDeleted {
		where += " AND status != 'deleted'"
	}
	if cursor != "" {
		published, version, err := versionPageAnchor(serverName, cursor)
		if err != nil {
			return nil, "", err
		}
		where += " AND (published_at, version) < ($3, $4)"
		args = append(args, published, version)
	}
	query := `SELECT s.server_name, s.version, s.status, s.status_changed_at, s.status_message,
			s.published_at, s.updated_at, s.is_latest, s.value
		FROM (
			SELECT server_name, published_at, version FROM servers
			WHERE ` + where + `
			ORDER BY published_at DESC, version DESC LIMIT $2
		) page
		JOIN servers s USING (server_name, published_at, version)
		ORDER BY page.published_at DESC, page.version DESC`
	versions, err := db.queryServerVersions(ctx, tx, query, args...)
	if err != nil {
		return nil, "", err
	}
	if len(versions) == 0 && cursor == "" {
		return nil, "", ErrNotFound
	}
	if len(versions) <= limit {
		return versions, "", nil
	}
	last := versions[limit-1]
	next := fmt.Sprintf("%s:%d:%s", serverName, last.Meta.Official.PublishedAt.UnixMicro(), last.Server.Version)
	return versions[:limit], next, nil
}

// GetAllVersionsByServerName is for internal operations that require every version.
func (db *PostgreSQL) GetAllVersionsByServerName(ctx context.Context, tx pgx.Tx, serverName string, includeDeleted bool) ([]*apiv0.ServerResponse, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// Build filter conditions
	filter := &ServerFilter{
		Name:           &serverName,
		IncludeDeleted: &includeDeleted,
	}

	argIndex := 1
	whereConditions, args, _ := buildFilterConditions(filter, argIndex)

	whereClause := ""
	if len(whereConditions) > 0 {
		whereClause = "WHERE " + strings.Join(whereConditions, " AND ")
	}

	query := fmt.Sprintf(`
		SELECT server_name, version, status, status_changed_at, status_message, published_at, updated_at, is_latest, value
		FROM servers
		%s
		ORDER BY published_at DESC
	`, whereClause)

	versions, err := db.queryServerVersions(ctx, tx, query, args...)
	if err == nil && len(versions) == 0 {
		return nil, ErrNotFound
	}
	return versions, err
}

func (db *PostgreSQL) queryServerVersions(ctx context.Context, tx pgx.Tx, query string, args ...any) ([]*apiv0.ServerResponse, error) {
	rows, err := db.getExecutor(tx).Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query server versions: %w", err)
	}
	defer rows.Close()

	var results []*apiv0.ServerResponse
	for rows.Next() {
		var name, version, status string
		var statusChangedAt, publishedAt, updatedAt time.Time
		var statusMessage *string
		var isLatest bool
		var valueJSON []byte

		err := rows.Scan(&name, &version, &status, &statusChangedAt, &statusMessage, &publishedAt, &updatedAt, &isLatest, &valueJSON)
		if err != nil {
			return nil, fmt.Errorf("failed to scan server row: %w", err)
		}

		// Parse the ServerJSON from JSONB
		var serverJSON apiv0.ServerJSON
		if err := json.Unmarshal(valueJSON, &serverJSON); err != nil {
			return nil, fmt.Errorf("failed to unmarshal server JSON: %w", err)
		}

		// Build ServerResponse with separated metadata
		serverResponse := &apiv0.ServerResponse{
			Server: serverJSON,
			Meta: apiv0.ResponseMeta{
				Official: &apiv0.RegistryExtensions{
					Status:          model.Status(status),
					StatusChangedAt: statusChangedAt,
					StatusMessage:   statusMessage,
					PublishedAt:     publishedAt,
					UpdatedAt:       updatedAt,
					IsLatest:        isLatest,
				},
			},
		}

		results = append(results, serverResponse)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating rows: %w", err)
	}

	return results, nil
}

// CreateServer inserts a new server version with official metadata
func (db *PostgreSQL) CreateServer(ctx context.Context, tx pgx.Tx, serverJSON *apiv0.ServerJSON, officialMeta *apiv0.RegistryExtensions) (*apiv0.ServerResponse, error) {
	if tx == nil {
		return InTransactionT(ctx, db, func(ctx context.Context, tx pgx.Tx) (*apiv0.ServerResponse, error) {
			return db.CreateServer(ctx, tx, serverJSON, officialMeta)
		})
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// Validate inputs
	if serverJSON == nil || officialMeta == nil {
		return nil, fmt.Errorf("serverJSON and officialMeta are required")
	}

	if serverJSON.Name == "" || serverJSON.Version == "" {
		return nil, fmt.Errorf("server name and version are required")
	}

	// Marshal the ServerJSON to JSONB
	valueJSON, err := json.Marshal(serverJSON)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal server JSON: %w", err)
	}

	normalized, err := normalizeListingJSON(valueJSON)
	if err != nil {
		return nil, err
	}

	// Insert the new server version using composite primary key
	insertQuery := `
		INSERT INTO servers (server_name, version, status, status_changed_at, status_message, published_at, updated_at, is_latest, value, listing_value, listing_codec)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
	`

	_, err = db.getExecutor(tx).Exec(ctx, insertQuery,
		serverJSON.Name,
		serverJSON.Version,
		string(officialMeta.Status),
		officialMeta.StatusChangedAt,
		officialMeta.StatusMessage,
		officialMeta.PublishedAt,
		officialMeta.UpdatedAt,
		officialMeta.IsLatest,
		valueJSON,
		normalized.json,
		listingCodecVersion,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to insert server: %w", err)
	}

	// Return the complete ServerResponse
	serverResponse := &apiv0.ServerResponse{
		Server: *serverJSON,
		Meta: apiv0.ResponseMeta{
			Official: officialMeta,
		},
	}

	if err := checkEndpointWrites(ctx, tx, "publish", serverResponse); err != nil {
		return nil, err
	}
	return serverResponse, nil
}

// UpdateServer updates an existing server record with new server details
func (db *PostgreSQL) UpdateServer(ctx context.Context, tx pgx.Tx, serverName, version string, serverJSON *apiv0.ServerJSON) (*apiv0.ServerResponse, error) {
	if tx == nil {
		return InTransactionT(ctx, db, func(ctx context.Context, tx pgx.Tx) (*apiv0.ServerResponse, error) {
			return db.UpdateServer(ctx, tx, serverName, version, serverJSON)
		})
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// Validate inputs
	if serverJSON == nil {
		return nil, fmt.Errorf("serverJSON is required")
	}

	// Ensure the serverJSON matches the provided serverName and version
	if serverJSON.Name != serverName || serverJSON.Version != version {
		return nil, fmt.Errorf("%w: server name and version in JSON must match parameters", ErrInvalidInput)
	}

	// Marshal updated ServerJSON
	valueJSON, err := json.Marshal(serverJSON)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal updated server: %w", err)
	}

	normalized, err := normalizeListingJSON(valueJSON)
	if err != nil {
		return nil, err
	}

	// Update payload and its derived response together.
	query := `
		UPDATE servers
		SET value = $1, updated_at = NOW(), listing_value = $4, listing_codec = $5
		WHERE server_name = $2 AND version = $3
		RETURNING server_name, version, status, status_changed_at, status_message, published_at, updated_at, is_latest
	`

	var name, vers, status string
	var statusChangedAt, publishedAt, updatedAt time.Time
	var statusMessage *string
	var isLatest bool

	err = db.getExecutor(tx).QueryRow(ctx, query, valueJSON, serverName, version, normalized.json, listingCodecVersion).Scan(&name, &vers, &status, &statusChangedAt, &statusMessage, &publishedAt, &updatedAt, &isLatest)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("failed to update server: %w", err)
	}

	// Return the updated ServerResponse
	serverResponse := &apiv0.ServerResponse{
		Server: *serverJSON,
		Meta: apiv0.ResponseMeta{
			Official: &apiv0.RegistryExtensions{
				Status:          model.Status(status),
				StatusChangedAt: statusChangedAt,
				StatusMessage:   statusMessage,
				PublishedAt:     publishedAt,
				UpdatedAt:       updatedAt,
				IsLatest:        isLatest,
			},
		},
	}

	if err := checkEndpointWrites(ctx, tx, "edit", serverResponse); err != nil {
		return nil, err
	}
	return serverResponse, nil
}

// SetServerStatus updates the status of a specific server version
func (db *PostgreSQL) SetServerStatus(ctx context.Context, tx pgx.Tx, serverName, version string, status model.Status, statusMessage *string, moderator bool) (*apiv0.ServerResponse, error) {
	if tx == nil {
		return InTransactionT(ctx, db, func(ctx context.Context, tx pgx.Tx) (*apiv0.ServerResponse, error) {
			return db.SetServerStatus(ctx, tx, serverName, version, status, statusMessage, moderator)
		})
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// Update the status and related fields
	// Only update status_changed_at when status actually changes
	query := `
		UPDATE servers
		SET
			status = $1,
			status_changed_at = CASE WHEN status != $1::varchar THEN NOW() ELSE status_changed_at END,
			updated_at = CASE WHEN status != $1::varchar OR status_message IS DISTINCT FROM $4 THEN NOW() ELSE updated_at END,
			status_message = $4,
			moderation_hold = $5 AND $1::varchar = 'deleted'
		WHERE server_name = $2 AND version = $3 AND ($5 OR NOT moderation_hold)
		RETURNING server_name, version, status, value, published_at, updated_at, is_latest, status_changed_at, status_message
	`

	var name, vers, currentStatus string
	var publishedAt, updatedAt, statusChangedAt time.Time
	var isLatest bool
	var valueJSON []byte
	var resultStatusMessage *string

	err := db.getExecutor(tx).QueryRow(ctx, query, string(status), serverName, version, statusMessage, moderator).Scan(&name, &vers, &currentStatus, &valueJSON, &publishedAt, &updatedAt, &isLatest, &statusChangedAt, &resultStatusMessage)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, db.statusWriteMiss(ctx, tx, serverName, &version)
		}
		return nil, fmt.Errorf("failed to update server status: %w", err)
	}

	// Unmarshal the JSON data
	var serverJSON apiv0.ServerJSON
	if err := json.Unmarshal(valueJSON, &serverJSON); err != nil {
		return nil, fmt.Errorf("failed to unmarshal server JSON: %w", err)
	}

	// Return the updated ServerResponse
	serverResponse := &apiv0.ServerResponse{
		Server: serverJSON,
		Meta: apiv0.ResponseMeta{
			Official: &apiv0.RegistryExtensions{
				Status:          model.Status(currentStatus),
				StatusChangedAt: statusChangedAt,
				StatusMessage:   resultStatusMessage,
				PublishedAt:     publishedAt,
				UpdatedAt:       updatedAt,
				IsLatest:        isLatest,
			},
		},
	}

	if err := checkEndpointWrites(ctx, tx, "status", serverResponse); err != nil {
		return nil, err
	}
	return serverResponse, nil
}

// SetAllVersionsStatus updates the status of all versions of a server in a single query
func (db *PostgreSQL) SetAllVersionsStatus(ctx context.Context, tx pgx.Tx, serverName string, status model.Status, statusMessage *string, moderator bool) ([]*apiv0.ServerResponse, error) {
	if tx == nil {
		return InTransactionT(ctx, db, func(ctx context.Context, tx pgx.Tx) ([]*apiv0.ServerResponse, error) {
			return db.SetAllVersionsStatus(ctx, tx, serverName, status, statusMessage, moderator)
		})
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// Update the status and related fields for all versions
	// Only update rows where status or status_message actually changes
	// Only update status_changed_at when status actually changes
	query := `
		UPDATE servers
		SET
			status = $1,
			status_changed_at = CASE WHEN status != $1::varchar THEN NOW() ELSE status_changed_at END,
			updated_at = CASE WHEN status != $1::varchar OR status_message IS DISTINCT FROM $2 THEN NOW() ELSE updated_at END,
			status_message = $2,
			moderation_hold = $4 AND $1::varchar = 'deleted'
		WHERE server_name = $3
			AND ($4 OR NOT EXISTS (SELECT 1 FROM servers held WHERE held.server_name = $3 AND held.moderation_hold))
			AND (status != $1::varchar OR status_message IS DISTINCT FROM $2
				OR moderation_hold != ($4 AND $1::varchar = 'deleted'))
		RETURNING server_name, version, status, value, published_at, updated_at, is_latest, status_changed_at, status_message
	`

	rows, err := db.getExecutor(tx).Query(ctx, query, string(status), statusMessage, serverName, moderator)
	if err != nil {
		return nil, fmt.Errorf("failed to update all server versions status: %w", err)
	}
	defer rows.Close()

	var results []*apiv0.ServerResponse
	for rows.Next() {
		var name, vers, currentStatus string
		var publishedAt, updatedAt, statusChangedAt time.Time
		var isLatest bool
		var valueJSON []byte
		var resultStatusMessage *string

		if err := rows.Scan(&name, &vers, &currentStatus, &valueJSON, &publishedAt, &updatedAt, &isLatest, &statusChangedAt, &resultStatusMessage); err != nil {
			return nil, fmt.Errorf("failed to scan server row: %w", err)
		}

		// Unmarshal the JSON data
		var serverJSON apiv0.ServerJSON
		if err := json.Unmarshal(valueJSON, &serverJSON); err != nil {
			return nil, fmt.Errorf("failed to unmarshal server JSON: %w", err)
		}

		serverResponse := &apiv0.ServerResponse{
			Server: serverJSON,
			Meta: apiv0.ResponseMeta{
				Official: &apiv0.RegistryExtensions{
					Status:          model.Status(currentStatus),
					StatusChangedAt: statusChangedAt,
					StatusMessage:   resultStatusMessage,
					PublishedAt:     publishedAt,
					UpdatedAt:       updatedAt,
					IsLatest:        isLatest,
				},
			},
		}
		results = append(results, serverResponse)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating server rows: %w", err)
	}

	if len(results) == 0 {
		if moderator && status == model.StatusDeleted {
			// An idempotent takedown can change zero rows. The service re-reads
			// the versions under the same lock and reports a missing server.
			return results, nil
		}
		return nil, db.statusWriteMiss(ctx, tx, serverName, nil)
	}

	if err := checkEndpointWrites(ctx, tx, "status", results...); err != nil {
		return nil, err
	}
	return results, nil
}

// Distinguish a held target from a missing one only when the guarded write missed.
func (db *PostgreSQL) statusWriteMiss(ctx context.Context, tx pgx.Tx, name string, version *string) error {
	var held bool
	err := db.getExecutor(tx).QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM servers
		WHERE server_name = $1 AND ($2::varchar IS NULL OR version = $2) AND moderation_hold)`, name, version).Scan(&held)
	if err != nil {
		return err
	}
	if held {
		return ErrModerationHold
	}
	return ErrNotFound
}

// InTransaction executes a function within a database transaction
func (db *PostgreSQL) InTransaction(ctx context.Context, fn func(ctx context.Context, tx pgx.Tx) error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	tx, err := db.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	//nolint:contextcheck // Intentionally using separate context for rollback to ensure cleanup even if request is cancelled
	defer func() {
		rollbackCtx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
		defer cancel()
		if rbErr := tx.Rollback(rollbackCtx); rbErr != nil && !errors.Is(rbErr, pgx.ErrTxClosed) {
			log.Printf("failed to rollback transaction: %v", rbErr)
		}
	}()

	if action, ok := ctx.Value(moderationKey{}).(ModerationAction); ok {
		data, err := json.Marshal(action)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SELECT set_config('registry.moderation', $1, true)", string(data)); err != nil {
			return err
		}
	}
	if err := fn(ctx, tx); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}

	return nil
}

// AcquirePublishLock acquires an exclusive advisory lock for publishing a server
// This prevents race conditions when multiple versions are published concurrently
// Using pg_advisory_xact_lock which auto-releases on transaction end
func (db *PostgreSQL) AcquirePublishLock(ctx context.Context, tx pgx.Tx, serverName string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	lockID := hashServerName(serverName)
	// All publisher writes take this lock. Scope the ownership check to the
	// server being written, leaving unrelated transactions side-effect free.
	if owner, ok := ctx.Value(githubOwnerKey{}).(githubOwner); ok {
		namespace, _, found := strings.Cut(serverName, "/")
		if tx == nil || !found || strings.ToLower(namespace) != owner.namespace {
			return ErrGitHubOwner
		}
		if owner.existingServer != "" {
			if owner.existingServer != serverName {
				return ErrGitHubOwner
			}
			return acquireExistingGitHubLock(ctx, tx, owner, lockID)
		}
		return acquireGitHubPublishLock(ctx, tx, owner, lockID, serverName)
	}

	if _, err := db.getExecutor(tx).Exec(ctx, "SELECT pg_advisory_xact_lock($1)", lockID); err != nil {
		return fmt.Errorf("failed to acquire publish lock: %w", err)
	}

	return nil
}

// hashServerName creates a consistent hash of the server name for advisory locking
// We use FNV-1a hash and mask to 63 bits to fit in PostgreSQL's bigint range
func hashServerName(name string) int64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	hash := uint64(offset64)
	for i := 0; i < len(name); i++ {
		hash ^= uint64(name[i])
		hash *= prime64
	}
	return int64(hash & 0x7FFFFFFFFFFFFFFF)
}

// GetCurrentLatestVersion retrieves the current latest version of a server by server name
func (db *PostgreSQL) GetCurrentLatestVersion(ctx context.Context, tx pgx.Tx, serverName string) (*apiv0.ServerResponse, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	executor := db.getExecutor(tx)

	query := `
		SELECT server_name, version, status, status_changed_at, status_message, published_at, updated_at, is_latest, value
		FROM servers
		WHERE server_name = $1 AND is_latest = true
	`

	row := executor.QueryRow(ctx, query, serverName)

	var name, version, status string
	var statusChangedAt, publishedAt, updatedAt time.Time
	var statusMessage *string
	var isLatest bool
	var jsonValue []byte

	err := row.Scan(&name, &version, &status, &statusChangedAt, &statusMessage, &publishedAt, &updatedAt, &isLatest, &jsonValue)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("failed to scan server row: %w", err)
	}

	// Parse the JSON value to get the server details
	var serverJSON apiv0.ServerJSON
	if err := json.Unmarshal(jsonValue, &serverJSON); err != nil {
		return nil, fmt.Errorf("failed to unmarshal server JSON: %w", err)
	}

	// Build ServerResponse with separated metadata
	serverResponse := &apiv0.ServerResponse{
		Server: serverJSON,
		Meta: apiv0.ResponseMeta{
			Official: &apiv0.RegistryExtensions{
				Status:          model.Status(status),
				StatusChangedAt: statusChangedAt,
				StatusMessage:   statusMessage,
				PublishedAt:     publishedAt,
				UpdatedAt:       updatedAt,
				IsLatest:        isLatest,
			},
		},
	}

	return serverResponse, nil
}

// CountServerVersions counts the number of versions for a server
func (db *PostgreSQL) CountServerVersions(ctx context.Context, tx pgx.Tx, serverName string) (int, error) {
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}

	executor := db.getExecutor(tx)

	query := `SELECT COUNT(*) FROM servers WHERE server_name = $1`

	var count int
	err := executor.QueryRow(ctx, query, serverName).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("failed to count server versions: %w", err)
	}

	return count, nil
}

// CheckVersionExists checks if a specific version exists for a server
func (db *PostgreSQL) CheckVersionExists(ctx context.Context, tx pgx.Tx, serverName, version string) (bool, error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}

	executor := db.getExecutor(tx)

	query := `SELECT EXISTS(SELECT 1 FROM servers WHERE server_name = $1 AND version = $2)`

	var exists bool
	err := executor.QueryRow(ctx, query, serverName, version).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("failed to check version existence: %w", err)
	}

	return exists, nil
}

// UnmarkAsLatest marks the current latest version of a server as no longer latest
func (db *PostgreSQL) UnmarkAsLatest(ctx context.Context, tx pgx.Tx, serverName string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	executor := db.getExecutor(tx)

	query := `UPDATE servers SET is_latest = false, updated_at = NOW() WHERE server_name = $1 AND is_latest = true`

	_, err := executor.Exec(ctx, query, serverName)
	if err != nil {
		return fmt.Errorf("failed to unmark latest version: %w", err)
	}

	return nil
}

// SetLatestVersion sets is_latest=true on the given version and false on all other versions
// of the same server. Passing an empty version clears is_latest for all rows.
//
// The clear and set are issued as separate statements because the unique partial index
// idx_unique_latest_per_server is non-deferrable and Postgres checks it row-by-row within
// a single UPDATE, which would trip when flipping one row's flag off and another's on.
func (db *PostgreSQL) SetLatestVersion(ctx context.Context, tx pgx.Tx, serverName, version string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	executor := db.getExecutor(tx)

	if _, err := executor.Exec(ctx,
		`UPDATE servers SET is_latest = false, updated_at = NOW() WHERE server_name = $1 AND is_latest = true AND version <> $2`,
		serverName, version,
	); err != nil {
		return fmt.Errorf("failed to clear previous latest version: %w", err)
	}

	if version == "" {
		return nil
	}

	if _, err := executor.Exec(ctx,
		`UPDATE servers SET is_latest = true, updated_at = NOW() WHERE server_name = $1 AND version = $2 AND is_latest = false`,
		serverName, version,
	); err != nil {
		return fmt.Errorf("failed to set latest version: %w", err)
	}

	return nil
}

// Close closes the database connection
func (db *PostgreSQL) Close() error {
	var err error
	if db.poolMetrics != nil {
		err = db.poolMetrics.Unregister()
	}
	db.pool.Close()
	return err
}
