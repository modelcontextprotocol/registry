package database_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/service"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
)

// Run the actual operator script against a disposable test database. Exercise
// authorization between batches so an accepted write cannot silently bind a
// deferred name or let a stale grant override a later match.
func TestGitHubPhasedCutover(t *testing.T) {
	if _, err := exec.LookPath("psql"); err != nil {
		t.Skip("requires psql for the cutover script")
	}
	db := database.NewTestDB(t)
	ctx := t.Context()
	var cfg *pgx.ConnConfig
	require.NoError(t, db.InTransaction(ctx, func(ctx context.Context, tx pgx.Tx) error {
		cfg = tx.Conn().Config()
		_, err := tx.Exec(ctx, "INSERT INTO github_namespace_owners(namespace) VALUES ('io.github.one'), ('io.github.two')")
		return err
	}))
	script, err := os.ReadFile("../../scripts/github-namespace-cutover.sql")
	require.NoError(t, err)
	dir := t.TempDir()
	run := func(rows string, apply bool, rejection string) {
		t.Helper()
		const header = "namespace,decision,login_id,observed_at,evidence\n"
		require.NoError(t, os.WriteFile(dir+"/reviewed-cutover.csv", []byte(header+rows), 0600))
		runOwnerScript(t, cfg, dir, script, apply, rejection)
	}
	write := func(name string, id int64) error {
		return db.InTransaction(database.WithGitHubOwner(ctx, name, id), func(ctx context.Context, tx pgx.Tx) error {
			return db.AcquirePublishLock(ctx, tx, name+"/server")
		})
	}
	row := func(fields string) string {
		return "io.github." + fields + "," + time.Now().UTC().Format(time.RFC3339) + ",fixture\n"
	}
	match, deferTwo := row("one,match,101"), row("two,defer,")
	run(match, true, "Missing pending")
	run(match+deferTwo, false, "")
	require.NoError(t, write("io.github.one", 202))
	run(match+deferTwo, true, "")
	run(match+deferTwo, true, "")
	require.NoError(t, write("io.github.one", 101))
	require.ErrorIs(t, write("io.github.one", 202), database.ErrGitHubOwner)
	require.NoError(t, write("io.github.two", 202))
	require.NoError(t, write("io.github.two", 303))

	run(row("one,defer,")+deferTwo, true, "Existing cutover differs")
	run(row("two,match,101"), true, "ID already associated")
	run(row("two,match,303"), true, "")
	require.NoError(t, write("io.github.two", 303))
	require.ErrorIs(t, write("io.github.two", 202), database.ErrGitHubOwner)
}

func runOwnerScript(t *testing.T, cfg *pgx.ConnConfig, dir string, script []byte, apply bool, rejection string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "psql", "-X", "-w", "-f", "-")
	cmd.Dir = dir
	cmd.Stdin = bytes.NewReader(script)
	cmd.Env = []string{"PGHOST=" + cfg.Host, fmt.Sprintf("PGPORT=%d", cfg.Port),
		"PGUSER=" + cfg.User, "PGPASSWORD=" + cfg.Password, "PGDATABASE=" + cfg.Database, "PGSSLMODE=disable"}
	if apply {
		cmd.Args = append(cmd.Args, "-v", "apply=1")
	}
	out, err := cmd.CombinedOutput()
	if rejection == "" {
		require.NoError(t, err, "%s", out)
	} else {
		require.Error(t, err)
		require.Contains(t, string(out), rejection)
	}
}

func TestGitHubRollingActivation(t *testing.T) {
	if _, err := exec.LookPath("psql"); err != nil {
		t.Skip("requires psql for activation")
	}
	db := database.NewTestDB(t)
	ctx := t.Context()
	const ns = "io.github.during"
	var cfg *pgx.ConnConfig
	require.NoError(t, db.InTransaction(ctx, func(ctx context.Context, tx pgx.Tx) error {
		cfg = tx.Conn().Config()
		_, err := tx.Exec(ctx, "INSERT INTO github_namespace_rollout DEFAULT VALUES")
		return err
	}))
	script, err := os.ReadFile("../../scripts/github-namespace-activate.sql")
	require.NoError(t, err)
	svc := service.NewRegistryService(db, &config.Config{})
	publish := func(id int64, version string) error {
		_, err := svc.CreateServer(database.WithGitHubOwner(ctx, ns, id), &apiv0.ServerJSON{Name: ns + "/server", Version: version})
		return err
	}
	dir := t.TempDir()
	require.NoError(t, publish(0, "1.0.0"))
	runOwnerScript(t, cfg, dir, script, false, "")
	require.NoError(t, publish(0, "1.0.1"))
	require.NoError(t, publish(101, "1.0.2"))
	runOwnerScript(t, cfg, dir, script, true, "")
	require.ErrorIs(t, publish(0, "1.0.3"), database.ErrGitHubOwner)
	require.NoError(t, publish(202, "1.0.4"))

	// The review behind a match predates a live publication. Keep the
	// grant unchanged and require a fresh review or an explicit deferral.
	batch, err := os.ReadFile("../../scripts/github-namespace-cutover.sql")
	require.NoError(t, err)
	before := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	rows := "namespace,decision,login_id,observed_at,evidence\n" + ns + ",match,101," + before + ",fixture\n"
	require.NoError(t, os.WriteFile(dir+"/reviewed-cutover.csv", []byte(rows), 0600))
	runOwnerScript(t, cfg, dir, batch, true, "Changed, held or blocked")
	require.NoError(t, publish(202, "1.0.5"))
	require.NoError(t, db.InTransaction(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var count int
		err := tx.QueryRow(ctx, "SELECT count(*) FROM github_namespace_owners WHERE namespace=$1 AND owner_id IS NULL AND cutover_at IS NULL", ns).Scan(&count)
		require.Equal(t, 1, count)
		return err
	}))
}
