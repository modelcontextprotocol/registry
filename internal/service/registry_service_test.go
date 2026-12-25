//nolint:testpackage
package service

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/database"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

func TestGetServerByName(t *testing.T) {
	ctx := context.Background()
	testDB := database.NewTestDB(t)
	service := NewRegistryService(testDB, &config.Config{EnableRegistryValidation: false})

	// Create multiple versions of the same server
	_, err := service.CreateServer(ctx, &apiv0.ServerJSON{
		Schema:      model.CurrentSchemaURL,
		Name:        "com.example/test-server",
		Description: "Test server v1",
		Version:     "1.0.0",
	})
	require.NoError(t, err)

	_, err = service.CreateServer(ctx, &apiv0.ServerJSON{
		Schema:      model.CurrentSchemaURL,
		Name:        "com.example/test-server",
		Description: "Test server v2",
		Version:     "2.0.0",
	})
	require.NoError(t, err)

	tests := []struct {
		name        string
		serverName  string
		expectError bool
		errorMsg    string
		checkResult func(*testing.T, *apiv0.ServerResponse)
	}{
		{
			name:        "get latest version by server name",
			serverName:  "com.example/test-server",
			expectError: false,
			checkResult: func(t *testing.T, result *apiv0.ServerResponse) {
				t.Helper()
				assert.Equal(t, "2.0.0", result.Server.Version) // Should get latest version
				assert.Equal(t, "Test server v2", result.Server.Description)
				assert.True(t, result.Meta.Official.IsLatest)
			},
		},
		{
			name:        "server not found",
			serverName:  "com.example/non-existent",
			expectError: true,
			errorMsg:    "record not found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := service.GetServerByName(ctx, tt.serverName, false)

			if tt.expectError {
				assert.Error(t, err)
				if tt.errorMsg != "" {
					assert.Contains(t, err.Error(), tt.errorMsg)
				}
				assert.Nil(t, result)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, result)
				if tt.checkResult != nil {
					tt.checkResult(t, result)
				}
			}
		})
	}
}

func TestGetServerByNameAndVersion(t *testing.T) {
	ctx := context.Background()
	testDB := database.NewTestDB(t)
	service := NewRegistryService(testDB, &config.Config{EnableRegistryValidation: false})

	serverName := "com.example/versioned-server"

	// Create multiple versions of the same server
	_, err := service.CreateServer(ctx, &apiv0.ServerJSON{
		Schema:      model.CurrentSchemaURL,
		Name:        serverName,
		Description: "Versioned server v1",
		Version:     "1.0.0",
	})
	require.NoError(t, err)

	_, err = service.CreateServer(ctx, &apiv0.ServerJSON{
		Schema:      model.CurrentSchemaURL,
		Name:        serverName,
		Description: "Versioned server v2",
		Version:     "2.0.0",
	})
	require.NoError(t, err)

	tests := []struct {
		name        string
		serverName  string
		version     string
		expectError bool
		errorMsg    string
		checkResult func(*testing.T, *apiv0.ServerResponse)
	}{
		{
			name:        "get specific version 1.0.0",
			serverName:  serverName,
			version:     "1.0.0",
			expectError: false,
			checkResult: func(t *testing.T, result *apiv0.ServerResponse) {
				t.Helper()
				assert.Equal(t, "1.0.0", result.Server.Version)
				assert.Equal(t, "Versioned server v1", result.Server.Description)
				assert.False(t, result.Meta.Official.IsLatest)
			},
		},
		{
			name:        "get specific version 2.0.0",
			serverName:  serverName,
			version:     "2.0.0",
			expectError: false,
			checkResult: func(t *testing.T, result *apiv0.ServerResponse) {
				t.Helper()
				assert.Equal(t, "2.0.0", result.Server.Version)
				assert.Equal(t, "Versioned server v2", result.Server.Description)
				assert.True(t, result.Meta.Official.IsLatest)
			},
		},
		{
			name:        "version not found",
			serverName:  serverName,
			version:     "3.0.0",
			expectError: true,
			errorMsg:    "record not found",
		},
		{
			name:        "server not found",
			serverName:  "com.example/non-existent",
			version:     "1.0.0",
			expectError: true,
			errorMsg:    "record not found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := service.GetServerByNameAndVersion(ctx, tt.serverName, tt.version, false)

			if tt.expectError {
				assert.Error(t, err)
				if tt.errorMsg != "" {
					assert.Contains(t, err.Error(), tt.errorMsg)
				}
				assert.Nil(t, result)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, result)
				if tt.checkResult != nil {
					tt.checkResult(t, result)
				}
			}
		})
	}
}

func TestGetAllVersionsByServerName(t *testing.T) {
	ctx := context.Background()
	testDB := database.NewTestDB(t)
	service := NewRegistryService(testDB, &config.Config{EnableRegistryValidation: false})

	serverName := "com.example/multi-version-server"

	// Create multiple versions of the same server
	_, err := service.CreateServer(ctx, &apiv0.ServerJSON{
		Schema:      model.CurrentSchemaURL,
		Name:        serverName,
		Description: "Multi-version server v1",
		Version:     "1.0.0",
	})
	require.NoError(t, err)

	_, err = service.CreateServer(ctx, &apiv0.ServerJSON{
		Schema:      model.CurrentSchemaURL,
		Name:        serverName,
		Description: "Multi-version server v2",
		Version:     "2.0.0",
	})
	require.NoError(t, err)

	_, err = service.CreateServer(ctx, &apiv0.ServerJSON{
		Schema:      model.CurrentSchemaURL,
		Name:        serverName,
		Description: "Multi-version server v2.1",
		Version:     "2.1.0",
	})
	require.NoError(t, err)

	tests := []struct {
		name        string
		serverName  string
		expectError bool
		errorMsg    string
		checkResult func(*testing.T, []*apiv0.ServerResponse)
	}{
		{
			name:        "get all versions of server",
			serverName:  serverName,
			expectError: false,
			checkResult: func(t *testing.T, result []*apiv0.ServerResponse) {
				t.Helper()
				assert.Len(t, result, 3)

				// Collect versions
				versions := make([]string, 0, len(result))
				latestCount := 0
				for _, server := range result {
					versions = append(versions, server.Server.Version)
					assert.Equal(t, serverName, server.Server.Name)
					if server.Meta.Official.IsLatest {
						latestCount++
					}
				}

				// Verify all versions are present
				assert.Contains(t, versions, "1.0.0")
				assert.Contains(t, versions, "2.0.0")
				assert.Contains(t, versions, "2.1.0")

				// Only one should be marked as latest
				assert.Equal(t, 1, latestCount)
			},
		},
		{
			name:        "server not found",
			serverName:  "com.example/non-existent",
			expectError: true,
			errorMsg:    "record not found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := service.GetAllVersionsByServerName(ctx, tt.serverName, false)

			if tt.expectError {
				assert.Error(t, err)
				if tt.errorMsg != "" {
					assert.Contains(t, err.Error(), tt.errorMsg)
				}
				assert.Empty(t, result)
			} else {
				assert.NoError(t, err)
				assert.NotEmpty(t, result)
				if tt.checkResult != nil {
					tt.checkResult(t, result)
				}
			}
		})
	}
}

func TestCreateServerConcurrentVersionsNoRace(t *testing.T) {
	ctx := context.Background()
	testDB := database.NewTestDB(t)
	service := NewRegistryService(testDB, &config.Config{EnableRegistryValidation: false})

	const concurrency = 100
	serverName := "com.example/test-concurrent"
	results := make([]*apiv0.ServerResponse, concurrency)
	errors := make([]error, concurrency)

	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			result, err := service.CreateServer(ctx, &apiv0.ServerJSON{
				Schema:      model.CurrentSchemaURL,
				Name:        serverName,
				Description: fmt.Sprintf("Version %d", idx),
				Version:     fmt.Sprintf("1.0.%d", idx),
			})
			results[idx] = result
			errors[idx] = err
		}(i)
	}
	wg.Wait()

	// All publishes should succeed
	for i, err := range errors {
		assert.NoError(t, err, "create server %d failed", i)
	}

	// All results should have the same server name
	for i, result := range results {
		if result != nil {
			assert.Equal(t, serverName, result.Server.Name, "version %d has different server name", i)
		}
	}

	// Query database to check the final state after all creates complete
	allVersions, err := service.GetAllVersionsByServerName(ctx, serverName, false)
	require.NoError(t, err, "failed to get all versions")

	latestCount := 0
	var latestVersion string
	for _, r := range allVersions {
		if r.Meta.Official.IsLatest {
			latestCount++
			latestVersion = r.Server.Version
		}
	}

	assert.Equal(t, 1, latestCount, "should have exactly one latest version in database, found version: %s", latestVersion)
	assert.Len(t, allVersions, concurrency, "should have all %d versions", concurrency)
}

func TestUpdateServer(t *testing.T) {
	ctx := context.Background()
	testDB := database.NewTestDB(t)
	service := NewRegistryService(testDB, &config.Config{EnableRegistryValidation: false})

	serverName := "com.example/update-test-server"
	version := "1.0.0"

	// Create initial server
	_, err := service.CreateServer(ctx, &apiv0.ServerJSON{
		Schema:      model.CurrentSchemaURL,
		Name:        serverName,
		Description: "Original description",
		Version:     version,
		Remotes: []model.Transport{
			{Type: "streamable-http", URL: "https://original.example.com/mcp"},
		},
	})
	require.NoError(t, err)

	tests := []struct {
		name          string
		serverName    string
		version       string
		updatedServer *apiv0.ServerJSON
		statusChange  *StatusChangeRequest
		expectError   bool
		errorMsg      string
		checkResult   func(*testing.T, *apiv0.ServerResponse)
	}{
		{
			name:       "successful server update",
			serverName: serverName,
			version:    version,
			updatedServer: &apiv0.ServerJSON{
				Schema:      model.CurrentSchemaURL,
				Name:        serverName,
				Description: "Updated description",
				Version:     version,
				Remotes: []model.Transport{
					{Type: "streamable-http", URL: "https://updated.example.com/mcp"},
				},
			},
			expectError: false,
			checkResult: func(t *testing.T, result *apiv0.ServerResponse) {
				t.Helper()
				assert.Equal(t, "Updated description", result.Server.Description)
				assert.Len(t, result.Server.Remotes, 1)
				assert.Equal(t, "https://updated.example.com/mcp", result.Server.Remotes[0].URL)
				assert.NotZero(t, result.Meta.Official.UpdatedAt)
			},
		},
		{
			name:       "update with status change",
			serverName: serverName,
			version:    version,
			updatedServer: &apiv0.ServerJSON{
				Schema:      model.CurrentSchemaURL,
				Name:        serverName,
				Description: "Updated with status change",
				Version:     version,
			},
			statusChange: &StatusChangeRequest{
				NewStatus: model.StatusDeprecated,
			},
			expectError: false,
			checkResult: func(t *testing.T, result *apiv0.ServerResponse) {
				t.Helper()
				assert.Equal(t, "Updated with status change", result.Server.Description)
				assert.Equal(t, model.StatusDeprecated, result.Meta.Official.Status)
			},
		},
		{
			name:       "update non-existent server",
			serverName: "com.example/non-existent",
			version:    "1.0.0",
			updatedServer: &apiv0.ServerJSON{
				Schema:      model.CurrentSchemaURL,
				Name:        "com.example/non-existent",
				Description: "Should fail",
				Version:     "1.0.0",
			},
			expectError: true,
			errorMsg:    "record not found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			previous, err := service.GetServerByNameAndVersion(ctx, tt.serverName, tt.version, true)
			if tt.expectError {
				// Simulate a previously observed version that disappeared before commit.
				require.ErrorIs(t, err, database.ErrNotFound)
				previous = &apiv0.ServerResponse{Server: *tt.updatedServer, Meta: apiv0.ResponseMeta{Official: &apiv0.RegistryExtensions{Status: model.StatusActive}}}
			} else {
				require.NoError(t, err)
			}
			result, err := service.UpdateServer(ctx, previous, tt.updatedServer, tt.statusChange)

			if tt.expectError {
				assert.Error(t, err)
				if tt.errorMsg != "" {
					assert.Contains(t, err.Error(), tt.errorMsg)
				}
				assert.Nil(t, result)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, result)
				if tt.checkResult != nil {
					tt.checkResult(t, result)
				}
			}
		})
	}
}

func TestUpdateServerRejectsStaleEdits(t *testing.T) {
	ctx := context.Background()
	svc := NewRegistryService(database.NewTestDB(t), &config.Config{})
	req := &apiv0.ServerJSON{Name: "com.example/edit-race", Version: "1.0.0", Description: "original"}
	_, err := svc.CreateServer(ctx, req)
	require.NoError(t, err)
	observed, err := svc.GetServerByNameAndVersion(ctx, req.Name, req.Version, false)
	require.NoError(t, err)

	newer := *req
	newer.Description = "newer"
	updated, err := svc.UpdateServer(ctx, observed, &newer, nil)
	require.NoError(t, err)
	_, err = svc.UpdateServer(ctx, observed, req, nil)
	require.ErrorIs(t, err, ErrEditConflict)

	deleted, err := svc.UpdateServerStatus(ctx, req.Name, req.Version, &StatusChangeRequest{NewStatus: model.StatusDeleted})
	require.NoError(t, err)
	_, err = svc.UpdateServer(ctx, updated, req, nil)
	require.ErrorIs(t, err, ErrEditConflict)

	_, err = svc.UpdateServerStatus(ctx, req.Name, req.Version, &StatusChangeRequest{NewStatus: model.StatusActive})
	require.NoError(t, err)
	_, err = svc.UpdateServer(ctx, deleted, req, nil)
	require.ErrorIs(t, err, ErrEditConflict, "an edit that skipped validation for a deleted version must not overwrite a restored one")
	current, err := svc.GetServerByNameAndVersion(ctx, req.Name, req.Version, false)
	require.NoError(t, err)
	require.Equal(t, newer.Description, current.Server.Description)
}

func TestUpdateServer_SkipValidationForDeletedServers(t *testing.T) {
	ctx := context.Background()
	testDB := database.NewTestDB(t)
	// Enable registry validation to test that it gets skipped for deleted servers
	service := NewRegistryService(testDB, &config.Config{EnableRegistryValidation: true})

	serverName := "com.example/validation-skip-test"
	version := "1.0.0"

	// Create server with invalid package configuration (this would fail registry validation)
	invalidServer := &apiv0.ServerJSON{
		Schema:      model.CurrentSchemaURL,
		Name:        serverName,
		Description: "Server with invalid package for testing validation skip",
		Version:     version,
		Packages: []model.Package{
			{
				RegistryType: "npm",
				Identifier:   "non-existent-package-for-validation-test",
				Version:      "1.0.0",
				Transport:    model.Transport{Type: "stdio"},
			},
		},
	}

	// Create initial server (validation disabled for creation in this test)
	originalConfig := service.(*registryServiceImpl).cfg.EnableRegistryValidation
	service.(*registryServiceImpl).cfg.EnableRegistryValidation = false
	_, err := service.CreateServer(ctx, invalidServer)
	require.NoError(t, err, "failed to create server with validation disabled")
	service.(*registryServiceImpl).cfg.EnableRegistryValidation = originalConfig

	// First, set server to deleted status
	deletedStatusChange := &StatusChangeRequest{
		NewStatus: model.StatusDeleted,
	}
	previous, err := service.GetServerByNameAndVersion(ctx, serverName, version, true)
	require.NoError(t, err)
	_, err = service.UpdateServer(ctx, previous, invalidServer, deletedStatusChange)
	require.NoError(t, err, "should be able to set server to deleted (validation should be skipped)")

	// Verify server is now deleted (need includeDeleted=true to find it)
	updatedServer, err := service.GetServerByNameAndVersion(ctx, serverName, version, true)
	require.NoError(t, err)
	assert.Equal(t, model.StatusDeleted, updatedServer.Meta.Official.Status)

	// Now try to update a deleted server - validation should be skipped
	updatedInvalidServer := &apiv0.ServerJSON{
		Schema:      model.CurrentSchemaURL,
		Name:        serverName,
		Description: "Updated description for deleted server",
		Version:     version,
		Packages: []model.Package{
			{
				RegistryType: "npm",
				Identifier:   "another-non-existent-package-for-validation-test",
				Version:      "2.0.0",
				Transport:    model.Transport{Type: "stdio"},
			},
		},
	}

	// This should succeed despite invalid packages because server is deleted
	result, err := service.UpdateServer(ctx, updatedServer, updatedInvalidServer, nil)
	assert.NoError(t, err, "updating deleted server should skip registry validation")
	assert.NotNil(t, result)
	assert.Equal(t, "Updated description for deleted server", result.Server.Description)
	assert.Equal(t, model.StatusDeleted, result.Meta.Official.Status)

	// Test updating a server being set to deleted status
	activeServer := &apiv0.ServerJSON{
		Schema:      model.CurrentSchemaURL,
		Name:        "com.example/being-deleted-test",
		Description: "Server being deleted",
		Version:     "1.0.0",
		Packages: []model.Package{
			{
				RegistryType: "npm",
				Identifier:   "yet-another-non-existent-package",
				Version:      "1.0.0",
				Transport:    model.Transport{Type: "stdio"},
			},
		},
	}

	// Create active server (with validation disabled)
	service.(*registryServiceImpl).cfg.EnableRegistryValidation = false
	_, err = service.CreateServer(ctx, activeServer)
	require.NoError(t, err)
	service.(*registryServiceImpl).cfg.EnableRegistryValidation = originalConfig

	// Update server and set to deleted in same operation - should skip validation
	newDeletedStatusChange := &StatusChangeRequest{
		NewStatus: model.StatusDeleted,
	}
	previous, err = service.GetServerByNameAndVersion(ctx, activeServer.Name, activeServer.Version, true)
	require.NoError(t, err)
	result2, err := service.UpdateServer(ctx, previous, activeServer, newDeletedStatusChange)
	assert.NoError(t, err, "updating server being set to deleted should skip registry validation")
	assert.NotNil(t, result2)
	assert.Equal(t, model.StatusDeleted, result2.Meta.Official.Status)
}

func TestListServers(t *testing.T) {
	ctx := context.Background()
	testDB := database.NewTestDB(t)
	service := NewRegistryService(testDB, &config.Config{EnableRegistryValidation: false})

	// Create test servers
	testServers := []struct {
		name        string
		version     string
		description string
	}{
		{"com.example/server-alpha", "1.0.0", "Alpha server"},
		{"com.example/server-beta", "1.0.0", "Beta server"},
		{"com.example/server-gamma", "2.0.0", "Gamma server"},
	}

	for _, server := range testServers {
		_, err := service.CreateServer(ctx, &apiv0.ServerJSON{
			Schema:      model.CurrentSchemaURL,
			Name:        server.name,
			Description: server.description,
			Version:     server.version,
		})
		require.NoError(t, err)
	}

	tests := []struct {
		name          string
		filter        *database.ServerFilter
		cursor        string
		limit         int
		expectedCount int
		expectError   bool
	}{
		{
			name:          "list all servers",
			filter:        nil,
			limit:         10,
			expectedCount: 3,
		},
		{
			name: "filter by name",
			filter: &database.ServerFilter{
				Name: stringPtr("com.example/server-alpha"),
			},
			limit:         10,
			expectedCount: 1,
		},
		{
			name: "filter by version",
			filter: &database.ServerFilter{
				Version: stringPtr("1.0.0"),
			},
			limit:         10,
			expectedCount: 2,
		},
		{
			name:          "pagination with limit",
			filter:        nil,
			limit:         2,
			expectedCount: 2,
		},
		{
			name:   "cursor pagination",
			filter: nil,
			cursor: "com.example/server-alpha",
			limit:  10,
			// Should return servers after 'server-alpha' alphabetically
			expectedCount: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			results, nextCursor, err := service.ListServers(ctx, tt.filter, tt.cursor, tt.limit)

			if tt.expectError {
				assert.Error(t, err)
				return
			}

			assert.NoError(t, err)
			assert.Len(t, results, tt.expectedCount)

			// Test cursor behavior
			if tt.limit < len(testServers) && len(results) == tt.limit {
				assert.NotEmpty(t, nextCursor, "Should return next cursor when results are limited")
			}
		})
	}
}

func TestVersionComparison(t *testing.T) {
	ctx := context.Background()
	testDB := database.NewTestDB(t)
	service := NewRegistryService(testDB, &config.Config{EnableRegistryValidation: false})

	serverName := "com.example/version-comparison-server"

	// Create versions in non-chronological order to test version comparison logic
	versions := []struct {
		version     string
		description string
		delay       time.Duration // Delay to simulate different publish times
	}{
		{"2.0.0", "Version 2.0.0", 0},
		{"1.0.0", "Version 1.0.0", 10 * time.Millisecond},
		{"2.1.0", "Version 2.1.0", 20 * time.Millisecond},
		{"1.5.0", "Version 1.5.0", 30 * time.Millisecond},
	}

	for _, v := range versions {
		if v.delay > 0 {
			time.Sleep(v.delay)
		}
		_, err := service.CreateServer(ctx, &apiv0.ServerJSON{
			Schema:      model.CurrentSchemaURL,
			Name:        serverName,
			Description: v.description,
			Version:     v.version,
		})
		require.NoError(t, err, "Failed to create version %s", v.version)
	}

	// Get the latest version - should be 2.1.0 based on semantic versioning
	latest, err := service.GetServerByName(ctx, serverName, false)
	require.NoError(t, err)

	assert.Equal(t, "2.1.0", latest.Server.Version, "Latest version should be 2.1.0")
	assert.True(t, latest.Meta.Official.IsLatest)

	// Verify only one version is marked as latest
	allVersions, err := service.GetAllVersionsByServerName(ctx, serverName, false)
	require.NoError(t, err)

	latestCount := 0
	for _, version := range allVersions {
		if version.Meta.Official.IsLatest {
			latestCount++
		}
	}
	assert.Equal(t, 1, latestCount, "Exactly one version should be marked as latest")
}

func TestUpdateServerStatus_RestoreToActive(t *testing.T) {
	ctx := context.Background()
	testDB := database.NewTestDB(t)
	service := NewRegistryService(testDB, &config.Config{EnableRegistryValidation: false})

	// Create and delete a server
	server := &apiv0.ServerJSON{
		Schema:      model.CurrentSchemaURL,
		Name:        "com.example/unique-url-server",
		Description: "Server with unique URL",
		Version:     "1.0.0",
		Remotes: []model.Transport{
			{Type: "streamable-http", URL: "https://unique.example.com/mcp"},
		},
	}
	_, err := service.CreateServer(ctx, server)
	require.NoError(t, err)

	// Delete the server
	_, err = service.UpdateServerStatus(ctx, "com.example/unique-url-server", "1.0.0", &StatusChangeRequest{
		NewStatus: model.StatusDeleted,
	})
	require.NoError(t, err)

	// Restore to active without changing the server configuration.
	result, err := service.UpdateServerStatus(ctx, "com.example/unique-url-server", "1.0.0", &StatusChangeRequest{
		NewStatus: model.StatusActive,
	})
	assert.NoError(t, err)
	assert.NotNil(t, result)
	assert.Equal(t, model.StatusActive, result.Meta.Official.Status)
}

func TestRecalculateLatest_PromotesNextHighestWhenLatestSoftDeleted(t *testing.T) {
	ctx := context.Background()
	testDB := database.NewTestDB(t)
	service := NewRegistryService(testDB, &config.Config{EnableRegistryValidation: false})

	serverName := "com.example/delete-latest-server"

	// Publish 1.0.0, then 0.0.59. 1.0.0 is latest.
	_, err := service.CreateServer(ctx, &apiv0.ServerJSON{
		Schema: model.CurrentSchemaURL, Name: serverName, Description: "v1", Version: "1.0.0",
	})
	require.NoError(t, err)
	_, err = service.CreateServer(ctx, &apiv0.ServerJSON{
		Schema: model.CurrentSchemaURL, Name: serverName, Description: "v0.0.59", Version: "0.0.59",
	})
	require.NoError(t, err)

	// Soft-delete 1.0.0.
	_, err = service.UpdateServerStatus(ctx, serverName, "1.0.0", &StatusChangeRequest{
		NewStatus: model.StatusDeleted,
	})
	require.NoError(t, err)

	// 0.0.59 should now be latest.
	latest, err := service.GetServerByName(ctx, serverName, false)
	require.NoError(t, err)
	assert.Equal(t, "0.0.59", latest.Server.Version)
	assert.True(t, latest.Meta.Official.IsLatest)
}

func TestRecalculateLatest_ReproFromIssue1081(t *testing.T) {
	ctx := context.Background()
	testDB := database.NewTestDB(t)
	service := NewRegistryService(testDB, &config.Config{EnableRegistryValidation: false})

	serverName := "com.example/issue-1081-repro"

	// 1. Publish 1.0.0.
	_, err := service.CreateServer(ctx, &apiv0.ServerJSON{
		Schema: model.CurrentSchemaURL, Name: serverName, Description: "v1", Version: "1.0.0",
	})
	require.NoError(t, err)

	// 2. Publish 0.0.59 — expected not latest at this point.
	_, err = service.CreateServer(ctx, &apiv0.ServerJSON{
		Schema: model.CurrentSchemaURL, Name: serverName, Description: "v0.0.59", Version: "0.0.59",
	})
	require.NoError(t, err)

	// 3. Delete 1.0.0.
	_, err = service.UpdateServerStatus(ctx, serverName, "1.0.0", &StatusChangeRequest{
		NewStatus: model.StatusDeleted,
	})
	require.NoError(t, err)

	// 4. /versions/latest must not 404.
	latest, err := service.GetServerByName(ctx, serverName, false)
	require.NoError(t, err)
	assert.Equal(t, "0.0.59", latest.Server.Version)

	// 5. Publish 0.0.60 — should become latest because compare now excludes deleted 1.0.0.
	_, err = service.CreateServer(ctx, &apiv0.ServerJSON{
		Schema: model.CurrentSchemaURL, Name: serverName, Description: "v0.0.60", Version: "0.0.60",
	})
	require.NoError(t, err)

	latest, err = service.GetServerByName(ctx, serverName, false)
	require.NoError(t, err)
	assert.Equal(t, "0.0.60", latest.Server.Version)
	assert.True(t, latest.Meta.Official.IsLatest)

	// Only one row should be flagged latest.
	all, err := service.GetAllVersionsByServerName(ctx, serverName, true)
	require.NoError(t, err)
	latestCount := 0
	for _, v := range all {
		if v.Meta.Official.IsLatest {
			latestCount++
		}
	}
	assert.Equal(t, 1, latestCount)
}

func TestRecalculateLatest_AllDeletedKeepsHighestAsLatest(t *testing.T) {
	ctx := context.Background()
	testDB := database.NewTestDB(t)
	service := NewRegistryService(testDB, &config.Config{EnableRegistryValidation: false})

	serverName := "com.example/all-deleted-server"

	_, err := service.CreateServer(ctx, &apiv0.ServerJSON{
		Schema: model.CurrentSchemaURL, Name: serverName, Description: "v1", Version: "1.0.0",
	})
	require.NoError(t, err)
	_, err = service.CreateServer(ctx, &apiv0.ServerJSON{
		Schema: model.CurrentSchemaURL, Name: serverName, Description: "v2", Version: "2.0.0",
	})
	require.NoError(t, err)

	// Delete all versions in one call.
	_, err = service.UpdateAllVersionsStatus(ctx, serverName, &StatusChangeRequest{
		NewStatus: model.StatusDeleted,
	})
	require.NoError(t, err)

	// Public lookup (includeDeleted=false) must now 404.
	_, err = service.GetServerByName(ctx, serverName, false)
	require.ErrorIs(t, err, database.ErrNotFound)

	// Admin lookup (includeDeleted=true) must still find the server: the highest deleted
	// version keeps is_latest=true so the server remains addressable for restore flows.
	latest, err := service.GetServerByName(ctx, serverName, true)
	require.NoError(t, err)
	assert.Equal(t, "2.0.0", latest.Server.Version)
	assert.True(t, latest.Meta.Official.IsLatest)
}

func TestRecalculateLatest_RestoringHigherVersionPromotesIt(t *testing.T) {
	ctx := context.Background()
	testDB := database.NewTestDB(t)
	service := NewRegistryService(testDB, &config.Config{EnableRegistryValidation: false})

	serverName := "com.example/restore-server"

	// Publish 2.0.0 and 1.0.0 — 2.0.0 is latest.
	_, err := service.CreateServer(ctx, &apiv0.ServerJSON{
		Schema: model.CurrentSchemaURL, Name: serverName, Description: "v2", Version: "2.0.0",
	})
	require.NoError(t, err)
	_, err = service.CreateServer(ctx, &apiv0.ServerJSON{
		Schema: model.CurrentSchemaURL, Name: serverName, Description: "v1", Version: "1.0.0",
	})
	require.NoError(t, err)

	// Delete 2.0.0 — 1.0.0 gets promoted.
	_, err = service.UpdateServerStatus(ctx, serverName, "2.0.0", &StatusChangeRequest{
		NewStatus: model.StatusDeleted,
	})
	require.NoError(t, err)
	latest, err := service.GetServerByName(ctx, serverName, false)
	require.NoError(t, err)
	require.Equal(t, "1.0.0", latest.Server.Version)

	// Restore 2.0.0 — it should reclaim latest.
	_, err = service.UpdateServerStatus(ctx, serverName, "2.0.0", &StatusChangeRequest{
		NewStatus: model.StatusActive,
	})
	require.NoError(t, err)
	latest, err = service.GetServerByName(ctx, serverName, false)
	require.NoError(t, err)
	assert.Equal(t, "2.0.0", latest.Server.Version)
	assert.True(t, latest.Meta.Official.IsLatest)
}

type latestRegressionDB struct {
	database.Database
	servers               map[string]map[string]*apiv0.ServerResponse
	currentLatestOverride *apiv0.ServerResponse
}

func newLatestRegressionDB() *latestRegressionDB {
	return &latestRegressionDB{servers: make(map[string]map[string]*apiv0.ServerResponse)}
}

func (d *latestRegressionDB) InTransaction(ctx context.Context, fn func(context.Context, pgx.Tx) error) error {
	return fn(ctx, nil)
}

func (d *latestRegressionDB) AcquirePublishLock(context.Context, pgx.Tx, string) error { return nil }

func (d *latestRegressionDB) CountServerVersions(_ context.Context, _ pgx.Tx, name string) (int, error) {
	return len(d.servers[name]), nil
}

func (d *latestRegressionDB) CheckVersionExists(_ context.Context, _ pgx.Tx, name, version string) (bool, error) {
	_, exists := d.servers[name][version]
	return exists, nil
}

func (d *latestRegressionDB) GetCurrentLatestVersion(_ context.Context, _ pgx.Tx, name string) (*apiv0.ServerResponse, error) {
	if d.currentLatestOverride != nil {
		return d.currentLatestOverride, nil
	}
	for _, server := range d.servers[name] {
		if server.Meta.Official != nil && server.Meta.Official.IsLatest {
			return server, nil
		}
	}
	return nil, database.ErrNotFound
}

func (d *latestRegressionDB) UnmarkAsLatest(_ context.Context, _ pgx.Tx, name string) error {
	for _, server := range d.servers[name] {
		if server.Meta.Official != nil {
			server.Meta.Official.IsLatest = false
		}
	}
	return nil
}

func (d *latestRegressionDB) CreateServer(_ context.Context, _ pgx.Tx, serverJSON *apiv0.ServerJSON, meta *apiv0.RegistryExtensions) (*apiv0.ServerResponse, error) {
	if d.servers[serverJSON.Name] == nil {
		d.servers[serverJSON.Name] = make(map[string]*apiv0.ServerResponse)
	}
	metaCopy := *meta
	server := &apiv0.ServerResponse{Server: *serverJSON, Meta: apiv0.ResponseMeta{Official: &metaCopy}}
	d.servers[serverJSON.Name][serverJSON.Version] = server
	return server, nil
}

func (d *latestRegressionDB) GetServerByName(_ context.Context, _ pgx.Tx, name string, includeDeleted bool) (*apiv0.ServerResponse, error) {
	for _, server := range d.servers[name] {
		if server.Meta.Official != nil && server.Meta.Official.IsLatest && (includeDeleted || server.Meta.Official.Status != model.StatusDeleted) {
			return server, nil
		}
	}
	return nil, database.ErrNotFound
}

func (d *latestRegressionDB) GetServerByNameAndVersion(_ context.Context, _ pgx.Tx, name, version string, includeDeleted bool) (*apiv0.ServerResponse, error) {
	server := d.servers[name][version]
	if server == nil || (!includeDeleted && server.Meta.Official.Status == model.StatusDeleted) {
		return nil, database.ErrNotFound
	}
	return server, nil
}

func (d *latestRegressionDB) SetServerStatus(_ context.Context, _ pgx.Tx, name, version string, status model.Status, _ *string, _ bool) (*apiv0.ServerResponse, error) {
	server := d.servers[name][version]
	if server == nil {
		return nil, database.ErrNotFound
	}
	server.Meta.Official.Status = status
	return server, nil
}

func (d *latestRegressionDB) ListVersionMetadata(_ context.Context, _ pgx.Tx, name string) ([]database.VersionMetadata, error) {
	versions := make([]database.VersionMetadata, 0, len(d.servers[name]))
	for _, server := range d.servers[name] {
		versions = append(versions, database.VersionMetadata{
			Version: server.Server.Version, Status: server.Meta.Official.Status, PublishedAt: server.Meta.Official.PublishedAt,
		})
	}
	return versions, nil
}

func (d *latestRegressionDB) SetLatestVersion(_ context.Context, _ pgx.Tx, name, version string) error {
	for candidate, server := range d.servers[name] {
		if server.Meta.Official != nil {
			server.Meta.Official.IsLatest = candidate == version
		}
	}
	return nil
}

func TestCreateServerPromotesNewVersionWhenCurrentLatestIsDeleted(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name          string
		initialStatus model.Status
		newVersion    string
		wantNewLatest bool
		wantLatest    string
	}{
		{name: "deleted latest promotes lower semver", initialStatus: model.StatusDeleted, newVersion: "1.0.0", wantNewLatest: true, wantLatest: "1.0.0"},
		{name: "deleted latest promotes non-semver", initialStatus: model.StatusDeleted, newVersion: "snapshot", wantNewLatest: true, wantLatest: "snapshot"},
		{name: "active latest remains latest", initialStatus: model.StatusActive, newVersion: "1.0.0", wantNewLatest: false, wantLatest: "2.0.0"},
		{name: "deprecated latest remains latest", initialStatus: model.StatusDeprecated, newVersion: "1.0.0", wantNewLatest: false, wantLatest: "2.0.0"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newLatestRegressionDB()
			svc := NewRegistryService(db, &config.Config{EnableRegistryValidation: false})
			serverName := "com.example/latest-regression"

			_, err := svc.CreateServer(ctx, &apiv0.ServerJSON{
				Schema: model.CurrentSchemaURL, Name: serverName, Description: "higher version", Version: "2.0.0",
			})
			require.NoError(t, err)

			if tt.initialStatus != model.StatusActive {
				_, err = svc.UpdateServerStatus(ctx, serverName, "2.0.0", &StatusChangeRequest{NewStatus: tt.initialStatus})
				require.NoError(t, err)
			}

			_, err = svc.CreateServer(ctx, &apiv0.ServerJSON{
				Schema: model.CurrentSchemaURL, Name: serverName, Description: "new version", Version: tt.newVersion,
			})
			require.NoError(t, err)

			newVersion, err := svc.GetServerByNameAndVersion(ctx, serverName, tt.newVersion, false)
			require.NoError(t, err)
			assert.Equal(t, tt.wantNewLatest, newVersion.Meta.Official.IsLatest)

			currentLatest, err := svc.GetServerByName(ctx, serverName, false)
			require.NoError(t, err)
			assert.Equal(t, tt.wantLatest, currentLatest.Server.Version)

			previous, err := svc.GetServerByNameAndVersion(ctx, serverName, "2.0.0", true)
			require.NoError(t, err)
			assert.Equal(t, !tt.wantNewLatest, previous.Meta.Official.IsLatest)
		})
	}
}

func TestCreateServerPromotesNewVersionWhenMultipleVersionsAreDeleted(t *testing.T) {
	ctx := context.Background()
	db := newLatestRegressionDB()
	svc := NewRegistryService(db, &config.Config{EnableRegistryValidation: false})
	serverName := "com.example/multiple-deleted-latest"

	for _, version := range []string{"1.0.0", "2.0.0"} {
		_, err := svc.CreateServer(ctx, &apiv0.ServerJSON{
			Schema: model.CurrentSchemaURL, Name: serverName, Description: version, Version: version,
		})
		require.NoError(t, err)
	}
	for _, version := range []string{"1.0.0", "2.0.0"} {
		_, err := svc.UpdateServerStatus(ctx, serverName, version, &StatusChangeRequest{NewStatus: model.StatusDeleted})
		require.NoError(t, err)
	}

	_, err := svc.CreateServer(ctx, &apiv0.ServerJSON{
		Schema: model.CurrentSchemaURL, Name: serverName, Description: "lower version", Version: "0.5.0",
	})
	require.NoError(t, err)

	latest, err := svc.GetServerByName(ctx, serverName, false)
	require.NoError(t, err)
	assert.Equal(t, "0.5.0", latest.Server.Version)
	assert.True(t, latest.Meta.Official.IsLatest)
	for _, version := range []string{"1.0.0", "2.0.0"} {
		deleted, getErr := svc.GetServerByNameAndVersion(ctx, serverName, version, true)
		require.NoError(t, getErr)
		assert.Equal(t, model.StatusDeleted, deleted.Meta.Official.Status)
		assert.False(t, deleted.Meta.Official.IsLatest)
	}
}

func TestCreateServerPromotesLaterHigherVersionAfterDeletedLatest(t *testing.T) {
	ctx := context.Background()
	db := newLatestRegressionDB()
	svc := NewRegistryService(db, &config.Config{EnableRegistryValidation: false})
	serverName := "com.example/later-higher-version"
	for _, version := range []string{"2.0.0"} {
		_, err := svc.CreateServer(ctx, &apiv0.ServerJSON{
			Schema: model.CurrentSchemaURL, Name: serverName, Description: version, Version: version,
		})
		require.NoError(t, err)
	}
	_, err := svc.UpdateServerStatus(ctx, serverName, "2.0.0", &StatusChangeRequest{NewStatus: model.StatusDeleted})
	require.NoError(t, err)
	_, err = svc.CreateServer(ctx, &apiv0.ServerJSON{
		Schema: model.CurrentSchemaURL, Name: serverName, Description: "1.0.0", Version: "1.0.0",
	})
	require.NoError(t, err)
	intermediate, err := svc.GetServerByName(ctx, serverName, false)
	require.NoError(t, err)
	assert.Equal(t, "1.0.0", intermediate.Server.Version)
	assert.True(t, intermediate.Meta.Official.IsLatest)

	_, err = svc.CreateServer(ctx, &apiv0.ServerJSON{
		Schema: model.CurrentSchemaURL, Name: serverName, Description: "3.0.0", Version: "3.0.0",
	})
	require.NoError(t, err)

	latest, err := svc.GetServerByName(ctx, serverName, false)
	require.NoError(t, err)
	assert.Equal(t, "3.0.0", latest.Server.Version)
	assert.True(t, latest.Meta.Official.IsLatest)
	older, err := svc.GetServerByNameAndVersion(ctx, serverName, "1.0.0", false)
	require.NoError(t, err)
	assert.False(t, older.Meta.Official.IsLatest)
	deleted, err := svc.GetServerByNameAndVersion(ctx, serverName, "2.0.0", true)
	require.NoError(t, err)
	assert.False(t, deleted.Meta.Official.IsLatest)
}

func TestCreateServerWithLatestOfficialMetadataNilUsesNormalComparison(t *testing.T) {
	ctx := context.Background()
	db := newLatestRegressionDB()
	svc := NewRegistryService(db, &config.Config{EnableRegistryValidation: false})
	serverName := "com.example/latest-without-official-meta"
	_, err := svc.CreateServer(ctx, &apiv0.ServerJSON{
		Schema: model.CurrentSchemaURL, Name: serverName, Description: "higher version", Version: "2.0.0",
	})
	require.NoError(t, err)
	db.servers[serverName]["2.0.0"].Meta.Official = nil
	db.currentLatestOverride = db.servers[serverName]["2.0.0"]

	_, err = svc.CreateServer(ctx, &apiv0.ServerJSON{
		Schema: model.CurrentSchemaURL, Name: serverName, Description: "lower version", Version: "1.0.0",
	})
	require.NoError(t, err)

	assert.False(t, db.servers[serverName]["1.0.0"].Meta.Official.IsLatest)
	newer, err := svc.GetServerByNameAndVersion(ctx, serverName, "1.0.0", false)
	require.NoError(t, err)
	assert.True(t, newer.Meta.Official != nil)
	assert.False(t, newer.Meta.Official.IsLatest)
}

// Helper functions
func stringPtr(s string) *string {
	return &s
}
