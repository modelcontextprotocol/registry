package database_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/service"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

func TestGitHubRestrictedGrant(t *testing.T) {
	db := database.NewTestDB(t)
	ctx := t.Context()
	svc := service.NewRegistryService(db, &config.Config{})
	const ns = "io.github.example"
	const current = ns + "/current"
	const old = ns + "/old"
	publish := func(ctx context.Context, key, v string) error {
		_, err := svc.CreateServer(ctx, &apiv0.ServerJSON{Name: key, Version: v})
		return err
	}
	change := func(q string) {
		t.Helper()
		require.NoError(t, db.InTransaction(ctx, func(ctx context.Context, tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, q, ns)
			if err == nil {
				require.EqualValues(t, 1, tag.RowsAffected())
			}
			return err
		}))
	}
	require.NoError(t, publish(ctx, current, "1.0.0"))
	require.NoError(t, publish(ctx, old, "1.0.0"))
	_, err := svc.UpdateAllVersionsStatus(ctx, old, &service.StatusChangeRequest{NewStatus: model.StatusDeleted})
	require.NoError(t, err)
	change("INSERT INTO github_namespace_owners(namespace,cutover_id,cutover_at) VALUES ($1,101,now())")
	direct := database.WithGitHubOwner(ctx, ns, 101)
	stale := database.WithGitHubExistingServer(ctx, current, 101)
	id, err := db.GitHubServerOwnerID(ctx, current)
	require.NoError(t, err)
	require.EqualValues(t, 101, id)
	change("UPDATE github_namespace_owners SET require_login=true,reserved_servers=ARRAY[namespace||'/old'] WHERE namespace=$1")
	for _, key := range []string{old, current} {
		id, err = db.GitHubServerOwnerID(ctx, key)
		require.NoError(t, err)
		require.Zero(t, id)
	}
	require.ErrorIs(t, publish(stale, current, "2.0.0"), database.ErrGitHubOwner)
	require.ErrorIs(t, publish(database.WithGitHubOwner(ctx, ns, 202), current, "2.0.0"), database.ErrGitHubOwner)
	require.ErrorIs(t, publish(direct, old, "2.0.0"), database.ErrGitHubOwner)
	_, err = svc.UpdateAllVersionsStatus(direct, old, &service.StatusChangeRequest{NewStatus: model.StatusActive})
	require.ErrorIs(t, err, database.ErrGitHubOwner)
	require.NoError(t, publish(direct, current, "2.0.0"))
	require.NoError(t, publish(direct, ns+"/new", "1.0.0"))
	change("UPDATE github_namespace_owners SET owner_id=303,require_login=false,reserved_servers='{}' WHERE namespace=$1")
	require.ErrorIs(t, publish(direct, current, "3.0.0"), database.ErrGitHubOwner)
	require.NoError(t, publish(database.WithGitHubExistingServer(ctx, current, 303), current, "3.0.0"))
}
