package database_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/service"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

func TestGitHubNamespaceOwner(t *testing.T) {
	db := database.NewTestDB(t)
	ctx := t.Context()
	svc := service.NewRegistryService(db, &config.Config{})
	publish := func(ctx context.Context, name string) error {
		_, err := svc.CreateServer(ctx, &apiv0.ServerJSON{Name: name, Version: "1.0.0"})
		return err
	}
	const ns = "io.github.example"
	owner := database.WithGitHubOwner(ctx, ns, 101)
	other := database.WithGitHubOwner(ctx, ns, 202)
	abort := errors.New("abort publish")
	// A transaction that only reads must not bind the namespace.
	require.NoError(t, db.InTransaction(other, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "SELECT 1")
		return err
	}))
	require.NoError(t, db.InTransaction(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var count int
		err := tx.QueryRow(ctx, "SELECT count(*) FROM github_namespace_owners WHERE namespace=$1", ns).Scan(&count)
		require.Zero(t, count)
		return err
	}))
	require.ErrorIs(t, publish(other, "io.github.different/one"), database.ErrGitHubOwner)
	err := db.InTransaction(other, func(ctx context.Context, tx pgx.Tx) error {
		if err := db.AcquirePublishLock(ctx, tx, ns+"/one"); err != nil {
			return err
		}
		return abort
	})
	require.ErrorIs(t, err, abort)
	require.NoError(t, publish(owner, ns+"/one"))
	require.NoError(t, publish(owner, ns+"/two"))
	require.ErrorIs(t, publish(other, ns+"/three"), database.ErrGitHubOwner)
	require.ErrorIs(t, publish(database.WithGitHubOwner(ctx, "io.github.Example", 202), "io.github.Example/other"), database.ErrGitHubOwner)
	require.ErrorIs(t, publish(database.WithGitHubOwner(ctx, ns, 0), ns+"/four"), database.ErrGitHubOwner)

	// Simulate the cutover snapshot, including a namespace with all versions withdrawn.
	const legacy = "io.github.legacy"
	require.NoError(t, publish(ctx, legacy+"/one"))
	_, err = svc.UpdateAllVersionsStatus(ctx, legacy+"/one", &service.StatusChangeRequest{NewStatus: model.StatusDeleted})
	require.NoError(t, err)
	require.NoError(t, db.InTransaction(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "INSERT INTO github_namespace_owners(namespace) VALUES ($1)", legacy)
		return err
	}))
	verified := database.WithGitHubOwner(ctx, legacy, 303)
	otherLegacy := database.WithGitHubOwner(ctx, legacy, 404)
	require.ErrorIs(t, publish(database.WithGitHubOwner(ctx, legacy, 0), legacy+"/two"), database.ErrGitHubOwner)
	require.NoError(t, publish(otherLegacy, legacy+"/two"))
	require.NoError(t, publish(verified, legacy+"/three"))
	require.NoError(t, db.InTransaction(ctx, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "UPDATE github_namespace_owners SET owner_id = $2 WHERE namespace = $1 AND owner_id IS NULL", legacy, 303)
		require.EqualValues(t, 1, tag.RowsAffected(), "a legacy write must not assign ownership")
		return err
	}))
	require.ErrorIs(t, publish(otherLegacy, legacy+"/four"), database.ErrGitHubOwner)
	require.NoError(t, publish(verified, legacy+"/four"))
	_, err = svc.UpdateAllVersionsStatus(otherLegacy, legacy+"/one", &service.StatusChangeRequest{NewStatus: model.StatusActive})
	require.ErrorIs(t, err, database.ErrGitHubOwner)

	// A post-cutover import must not expand the exception list.
	const imported = "io.github.imported"
	require.NoError(t, publish(ctx, imported+"/one"))
	require.ErrorIs(t, publish(database.WithGitHubOwner(ctx, imported, 505), imported+"/two"), database.ErrGitHubOwner)
}

// A successful batch must still serialize publishes and keep cutover from
// racing with an existing grant. A denied write must not lock the server.
func TestGitHubPublishLocks(t *testing.T) {
	db := database.NewTestDB(t)
	const ns = "io.github.locked"
	for _, id := range []int64{101, 101, 202} {
		ctx := database.WithGitHubOwner(t.Context(), ns, id)
		require.NoError(t, db.InTransaction(ctx, func(ctx context.Context, tx pgx.Tx) error {
			err := db.AcquirePublishLock(ctx, tx, ns+"/server")
			if id == 101 {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, database.ErrGitHubOwner)
			}
			var server, ownership bool
			err = tx.QueryRow(ctx, `SELECT bool_or(locktype = 'advisory'),
				bool_or(relation = 'github_namespace_owners'::regclass AND mode = 'RowExclusiveLock')
				FROM pg_locks WHERE pid = pg_backend_pid() AND granted`).Scan(&server, &ownership)
			require.NoError(t, err)
			require.Equal(t, id == 101, server)
			if id == 101 {
				require.True(t, ownership)
			}
			return nil
		}))
	}
}

func TestConcurrentGitHubNamespaceClaim(t *testing.T) {
	svc := service.NewRegistryService(database.NewTestDB(t), &config.Config{})
	const ns = "io.github.concurrent"
	start := make(chan struct{})
	results := make(chan error, 2)
	for i, name := range []string{ns + "/one", ns + "/two"} {
		go func() {
			<-start
			ctx := database.WithGitHubOwner(t.Context(), ns, int64(i+1))
			_, err := svc.CreateServer(ctx, &apiv0.ServerJSON{Name: name, Version: "1.0.0"})
			results <- err
		}()
	}
	close(start)
	a, b := <-results, <-results
	if a != nil {
		a, b = b, a
	}
	require.NoError(t, a)
	require.ErrorIs(t, b, database.ErrGitHubOwner)
}

func TestGitHubCutoverReview(t *testing.T) {
	ctx := t.Context()
	db := database.NewTestDB(t)
	svc := service.NewRegistryService(db, &config.Config{})
	const ns = "io.github.pending"
	const name = ns + "/server"
	_, err := svc.CreateServer(ctx, &apiv0.ServerJSON{Name: name, Version: "1.0.0"})
	require.NoError(t, err)
	require.NoError(t, db.InTransaction(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO github_namespace_owners(namespace,cutover_at) VALUES ($1,now())`, ns)
		return err
	}))
	// No observation is a match for a login explicitly set aside for recovery.
	publisher := database.WithGitHubOwner(ctx, ns, 123)
	_, err = svc.CreateServer(publisher, &apiv0.ServerJSON{Name: ns + "/another", Version: "1.0.0"})
	require.ErrorIs(t, err, database.ErrGitHubOwner)
	change := &service.StatusChangeRequest{NewStatus: model.StatusDeleted}
	_, err = svc.UpdateServerStatus(publisher, name, "1.0.0", change)
	require.ErrorIs(t, err, database.ErrGitHubOwner)
	_, err = svc.UpdateAllVersionsStatus(publisher, name, change)
	require.ErrorIs(t, err, database.ErrGitHubOwner)
	visible, err := db.GetServerByNameAndVersion(ctx, nil, name, "1.0.0", false)
	require.NoError(t, err)
	require.Equal(t, model.StatusActive, visible.Meta.Official.Status)
	// Moderation continues to work independently.
	_, err = svc.UpdateServerStatus(ctx, name, "1.0.0", &service.StatusChangeRequest{NewStatus: model.StatusDeleted, Moderator: true})
	require.NoError(t, err)
}

// Simulate ownership and policy changes between request authorization and the
// write transaction. The fallback never grants a new server.
func TestGitHubExistingServer(t *testing.T) {
	ctx := t.Context()
	db := database.NewTestDB(t).(*database.PostgreSQL)
	svc := service.NewRegistryService(db, &config.Config{})
	const name = "io.github.former/server"
	const ns = "io.github.former"
	publish := func(ctx context.Context, name, version string) error {
		_, err := svc.CreateServer(ctx, &apiv0.ServerJSON{Name: name, Version: version})
		return err
	}
	change := func(sql string) {
		t.Helper()
		require.NoError(t, db.InTransaction(ctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, sql)
			return err
		}))
	}
	check := func(expected int64) {
		t.Helper()
		id, err := svc.GitHubServerOwnerID(ctx, name)
		require.NoError(t, err)
		require.Equal(t, expected, id)
	}
	scoped := database.WithGitHubExistingServer(ctx, name, 101)
	require.NoError(t, publish(ctx, name, "1.0.0"))
	require.ErrorIs(t, publish(scoped, name, "2.0.0"), database.ErrGitHubOwner)
	change("INSERT INTO github_namespace_owners(namespace) VALUES ('io.github.former')")
	check(0)
	require.ErrorIs(t, publish(scoped, name, "2.0.0"), database.ErrGitHubOwner)
	change("UPDATE github_namespace_owners SET cutover_at=now()")
	check(0)
	require.ErrorIs(t, publish(scoped, name, "2.0.0"), database.ErrGitHubOwner)
	change("UPDATE github_namespace_owners SET cutover_id=101")
	check(101)
	require.ErrorIs(t, publish(database.WithGitHubExistingServer(ctx, name, 202), name, "2.0.0"), database.ErrGitHubOwner)
	change("INSERT INTO github_namespace_rollout DEFAULT VALUES")
	check(0)
	require.ErrorIs(t, publish(scoped, name, "2.0.0"), database.ErrGitHubOwner)
	change("DELETE FROM github_namespace_rollout")
	require.NoError(t, publish(scoped, name, "2.0.0"))
	require.ErrorIs(t, publish(scoped, ns+"/new", "1.0.0"), database.ErrGitHubOwner)
	require.ErrorIs(t, publish(database.WithGitHubExistingServer(ctx, ns+"/new", 101), ns+"/new", "1.0.0"), database.ErrGitHubOwner)
	require.NoError(t, db.SetNamespaceBlocked(ctx, "io.github", true))
	check(0)
	require.ErrorIs(t, publish(scoped, name, "3.0.0"), database.ErrGitHubOwner)
	require.NoError(t, db.SetNamespaceBlocked(ctx, "io.github", false))
	check(101)
	// Recovery must supersede the reviewed ID even after a successful preflight.
	change("UPDATE github_namespace_owners SET owner_id=202 WHERE owner_id IS NULL AND cutover_id=101")
	check(202)
	require.ErrorIs(t, publish(scoped, name, "3.0.0"), database.ErrGitHubOwner)
	require.NoError(t, publish(database.WithGitHubExistingServer(ctx, name, 202), name, "3.0.0"))
}
