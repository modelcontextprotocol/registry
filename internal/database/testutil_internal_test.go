package database

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestExistingTemplateWaitsForInitializer(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	initializer, err := pgx.Connect(ctx, testAdminURI)
	require.NoError(t, err)
	defer initializer.Close(ctx)
	other, err := pgx.Connect(ctx, testAdminURI)
	require.NoError(t, err)
	defer other.Close(ctx)

	// Simulate the window after CREATE DATABASE but before the initializer
	// has disconnected from the template, without modifying a shared database.
	require.NoError(t, ensureTemplateDB(ctx, other))
	_, err = initializer.Exec(ctx, "SELECT pg_advisory_lock(hashtext($1))", templateDBName)
	require.NoError(t, err)
	_, err = other.Exec(ctx, "SET lock_timeout = '100ms'")
	require.NoError(t, err)

	err = ensureTemplateDB(ctx, other)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "55P03", pgErr.Code) // lock_not_available
}
