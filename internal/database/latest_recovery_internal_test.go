package database

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/require"
)

func TestLatestChangeAndModerationRecovery(t *testing.T) {
	for _, change := range []string{"latest only", "edit", "status", "before verification"} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			db := NewTestDB(t).(*PostgreSQL)
			enableCleanup(t, db)
			v, rows := readyForCleanup(t, db)
			name := rows[1].Evidence.Server
			// A later publication changes which version clients should discover.
			publish := func() {
				t.Helper()
				now := time.Now()
				require.NoError(t, db.UnmarkAsLatest(ctx, nil, name))
				_, err := db.CreateServer(ctx, nil,
					&apiv0.ServerJSON{Name: name, Version: "1.0.1", Description: "next"},
					&apiv0.RegistryExtensions{Status: model.StatusActive, PublishedAt: now, StatusChangedAt: now, UpdatedAt: now, IsLatest: true})
				require.NoError(t, err)
			}
			if change == "before verification" {
				publish()
				require.NoError(t, db.SaveSweepVerification(ctx, v, onlyVersion))
				// Applying a new action still requires fresh evidence.
				require.NotEmpty(t, v.Decisions[1].Deferred)
				require.Zero(t, v.Decisions[1].ActionID)
				return
			}
			require.NoError(t, db.SaveSweepVerification(ctx, v, onlyVersion))
			id := v.Decisions[1].ActionID
			require.Positive(t, id)
			publish()
			switch change {
			case "edit":
				edited := *rows[1].Listing
				edited.Packages = nil
				edited.Description = "Updated by publisher"
				// NOW() is shared by the flag change and edit in this transaction.
				require.NoError(t, db.InTransaction(ctx, func(ctx context.Context, tx pgx.Tx) error {
					if err := db.SetLatestVersion(ctx, tx, name, "1.0.0"); err != nil {
						return err
					}
					_, err := db.UpdateServer(ctx, tx, name, "1.0.0", &edited)
					return err
				}))
			case "status":
				_, err := db.SetServerStatus(ctx, nil, name, "1.0.0", model.StatusDeprecated, nil, false)
				require.NoError(t, err)
			}
			// Further flag changes must not lose or resurrect an undo.
			require.NoError(t, db.SetLatestVersion(ctx, nil, name, "1.0.0"))
			require.NoError(t, db.SetLatestVersion(ctx, nil, name, "1.0.1"))
			targets, err := recoveryTargets(ctx, db.pool)
			require.NoError(t, err)
			eligible := false
			for _, target := range targets {
				if target.ActionID == id {
					eligible = true
				}
			}
			require.Equal(t, change == "latest only", eligible)
			err = db.UndoAutomation(ctx, id, "moderator", "restore after test", onlyVersion)
			if change != "latest only" {
				require.ErrorIs(t, err, ErrFindingChanged)
				return
			}
			require.NoError(t, err)
			entry, err := db.GetServerByNameAndVersion(ctx, nil, name, "1.0.0", false)
			require.NoError(t, err)
			require.Equal(t, *rows[1].Listing, entry.Server)
			require.False(t, entry.Meta.Official.IsLatest)
		})
	}
}
