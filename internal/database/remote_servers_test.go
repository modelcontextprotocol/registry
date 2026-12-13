package database_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/modelcontextprotocol/registry/internal/database"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

func TestVisitLatestRemoteServers(t *testing.T) {
	db := database.NewTestDB(t).(*database.PostgreSQL)
	now := time.Now()
	remotes := []model.Transport{{Type: "streamable-http", URL: "https://example.com/mcp"}}
	for _, row := range []struct {
		name, version string
		latest        bool
		status        model.Status
		remotes       []model.Transport
	}{
		{"org.example/second", "1", true, model.StatusActive, remotes},
		{"com.example/first", "1", false, model.StatusActive, remotes},
		{"com.example/first", "2", true, model.StatusActive, remotes},
		{"com.example/deprecated", "1", true, model.StatusDeprecated, remotes},
		{"com.example/deleted", "1", true, model.StatusDeleted, remotes},
		{"com.example/local", "1", false, model.StatusActive, remotes},
		{"com.example/local", "2", true, model.StatusActive, nil},
	} {
		_, err := db.CreateServer(t.Context(), nil, &apiv0.ServerJSON{
			Name: row.name, Version: row.version, Description: "Example server",
			Remotes: row.remotes, Packages: []model.Package{{RegistryType: "npm"}},
		}, &apiv0.RegistryExtensions{
			IsLatest: row.latest, Status: row.status,
			PublishedAt: now, UpdatedAt: now, StatusChangedAt: now,
		})
		require.NoError(t, err)
	}

	var servers []apiv0.ServerJSON
	err := db.VisitLatestRemoteServers(t.Context(), func(server apiv0.ServerJSON) error {
		servers = append(servers, server)
		return nil
	})
	require.NoError(t, err)
	require.Len(t, servers, 2)
	require.Equal(t, "com.example/first", servers[0].Name)
	require.Equal(t, "2", servers[0].Version)
	require.Equal(t, "org.example/second", servers[1].Name)
	require.Equal(t, remotes, servers[0].Remotes)
	require.Empty(t, servers[0].Packages)
}
