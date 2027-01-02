package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/modelcontextprotocol/registry/internal/database"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/require"
)

// An aggregator that syncs with updated_since must see a version whose
// isLatest flag changed, or it keeps two versions marked latest.
func createVersion(t *testing.T, db database.Database, name, version string, latest bool, at time.Time) {
	t.Helper()
	_, err := db.CreateServer(context.Background(), nil,
		&apiv0.ServerJSON{Name: name, Description: "latest flag sync test", Version: version},
		&apiv0.RegistryExtensions{
			Status:          model.StatusActive,
			StatusChangedAt: at,
			PublishedAt:     at,
			UpdatedAt:       at,
			IsLatest:        latest,
		})
	require.NoError(t, err)
}

func latestByVersionSince(t *testing.T, db database.Database, name string, since time.Time) map[string]bool {
	t.Helper()
	got := map[string]bool{}
	cursor := ""
	for {
		page, next, err := db.ListServers(context.Background(), nil,
			&database.ServerFilter{Name: &name, UpdatedSince: &since}, cursor, 1)
		require.NoError(t, err)
		for _, s := range page {
			got[s.Server.Version] = s.Meta.Official.IsLatest
		}
		if next == "" {
			return got
		}
		cursor = next
	}
}

func TestUnmarkAsLatestIsSeenByUpdatedSince(t *testing.T) {
	db := database.NewTestDB(t)
	name := "com.example/unmark-latest-sync"
	createVersion(t, db, name, "1.0.0", true, time.Now().Add(-time.Hour))

	since := time.Now().Add(-time.Minute)
	require.NoError(t, db.UnmarkAsLatest(context.Background(), nil, name))

	got := latestByVersionSince(t, db, name, since)
	latest, seen := got["1.0.0"]
	require.True(t, seen, "the version whose isLatest was cleared must appear in an updated_since sync")
	require.False(t, latest)
}

func TestSetLatestVersionIsSeenByUpdatedSince(t *testing.T) {
	db := database.NewTestDB(t)
	name := "com.example/set-latest-sync"
	old := time.Now().Add(-time.Hour)
	createVersion(t, db, name, "1.0.0", true, old)
	createVersion(t, db, name, "2.0.0", false, old)
	createVersion(t, db, name, "0.9.0", false, old)

	since := time.Now().Add(-time.Minute)
	require.NoError(t, db.SetLatestVersion(context.Background(), nil, name, "2.0.0"))

	got := latestByVersionSince(t, db, name, since)
	require.Equal(t, map[string]bool{"1.0.0": false, "2.0.0": true}, got,
		"both versions whose isLatest changed must appear in an updated_since sync")
}
