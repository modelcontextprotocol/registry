//nolint:testpackage
package service

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/validators"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

// countingDB fails unexpected writes. Simulate a change between validation and locking.
type restoreDB struct {
	countingDB
	rows         []*apiv0.ServerResponse
	onLock       func()
	held         string
	contentReads []bool
}

func (d *restoreDB) ListRestoreCandidates(_ context.Context, _ pgx.Tx, _ string, version *string, withContent bool) ([]database.RestoreCandidate, error) {
	d.contentReads = append(d.contentReads, withContent)
	var result []database.RestoreCandidate
	for _, row := range d.rows {
		v := row.Server.Version
		if row.Meta.Official.Status != model.StatusDeleted || (version != nil && v != *version) {
			continue
		}
		candidate := database.RestoreCandidate{Version: v, UpdatedAt: row.Meta.Official.UpdatedAt, Held: d.held == v}
		if withContent {
			candidate.Server = &row.Server
		}
		result = append(result, candidate)
	}
	return result, nil
}

func (d *restoreDB) AcquirePublishLock(context.Context, pgx.Tx, string) error {
	if d.onLock != nil {
		d.onLock()
	}
	return nil
}

func TestRestoreChecksBeforeTransaction(t *testing.T) {
	bad := &apiv0.ServerResponse{
		Server: *serverWithUnvalidatablePackage(),
		Meta:   apiv0.ResponseMeta{Official: &apiv0.RegistryExtensions{Status: model.StatusDeleted}},
	}
	good := &apiv0.ServerResponse{
		Server: apiv0.ServerJSON{Name: bad.Server.Name, Version: "2.0.0"},
		Meta:   apiv0.ResponseMeta{Official: &apiv0.RegistryExtensions{Status: model.StatusDeleted}},
	}
	db := &restoreDB{rows: []*apiv0.ServerResponse{bad}}
	svc := NewRegistryService(db, &config.Config{EnableRegistryValidation: true})
	for _, status := range []model.Status{model.StatusActive, model.StatusDeprecated} {
		change := &StatusChangeRequest{NewStatus: status}
		_, err := svc.UpdateServerStatus(t.Context(), bad.Server.Name, bad.Server.Version, change)
		require.ErrorContains(t, err, "unsupported registry type")
		_, err = svc.UpdateServer(t.Context(), bad, &bad.Server, change)
		require.ErrorContains(t, err, "unsupported registry type")
	}
	db.rows = []*apiv0.ServerResponse{good, bad}
	bad.Server.Packages = nil
	bad.Server.Remotes = []model.Transport{{Type: model.TransportTypeStreamableHTTP, URL: "https://localhost/mcp"}}
	_, err := svc.UpdateAllVersionsStatus(t.Context(), bad.Server.Name, &StatusChangeRequest{NewStatus: model.StatusActive})
	require.ErrorIs(t, err, validators.ErrInvalidRemoteURL)
	require.Zero(t, db.transactions)
}

func TestRestoreRejectsConcurrentChanges(t *testing.T) {
	row := &apiv0.ServerResponse{
		Server: apiv0.ServerJSON{Name: "com.example/server", Version: "1.0.0"},
		Meta:   apiv0.ResponseMeta{Official: &apiv0.RegistryExtensions{Status: model.StatusDeleted}},
	}
	db := &restoreDB{rows: []*apiv0.ServerResponse{row}}
	svc := NewRegistryService(db, &config.Config{EnableRegistryValidation: true})
	change := &StatusChangeRequest{NewStatus: model.StatusActive}

	db.onLock = func() { row.Meta.Official.UpdatedAt = time.Now() }
	_, err := svc.UpdateServerStatus(t.Context(), row.Server.Name, row.Server.Version, change)
	require.ErrorIs(t, err, ErrEditConflict)

	db.contentReads = nil
	row.Meta.Official.Status = model.StatusActive
	db.onLock = func() { row.Meta.Official.Status = model.StatusDeleted }
	_, err = svc.UpdateAllVersionsStatus(t.Context(), row.Server.Name, change)
	require.ErrorIs(t, err, ErrEditConflict)
	require.Equal(t, []bool{true, false}, db.contentReads, "lock recheck must request metadata only")
}

func TestRestoreOfflineURLPolicy(t *testing.T) {
	row := &apiv0.ServerResponse{
		Server: apiv0.ServerJSON{Name: "com.example/server", Version: "1.0.0",
			Remotes: []model.Transport{{Type: model.TransportTypeStreamableHTTP, URL: "https://localhost/mcp"}}},
		Meta: apiv0.ResponseMeta{Official: &apiv0.RegistryExtensions{Status: model.StatusDeleted}},
	}
	db := &restoreDB{rows: []*apiv0.ServerResponse{row}}
	svc := NewRegistryService(db, &config.Config{})
	change := &StatusChangeRequest{NewStatus: model.StatusActive}
	_, err := svc.UpdateServerStatus(t.Context(), row.Server.Name, row.Server.Version, change)
	require.ErrorIs(t, err, validators.ErrInvalidRemoteURL)
	_, err = svc.UpdateAllVersionsStatus(t.Context(), row.Server.Name, change)
	require.ErrorIs(t, err, validators.ErrInvalidRemoteURL)
	_, err = svc.UpdateServer(t.Context(), row, &row.Server, change)
	require.ErrorIs(t, err, validators.ErrInvalidRemoteURL)
	require.Zero(t, db.transactions)

	private := NewRegistryService(db, &config.Config{AllowPrivateRemoteURLs: true})
	_, err = private.UpdateServerStatus(t.Context(), row.Server.Name, row.Server.Version, change)
	require.ErrorIs(t, err, errUnexpectedCall) // Reached the write.
	require.Equal(t, 1, db.transactions)
}

func TestRestoreChecksAllHoldsBeforeValidation(t *testing.T) {
	bad := &apiv0.ServerResponse{
		Server: *serverWithUnvalidatablePackage(),
		Meta:   apiv0.ResponseMeta{Official: &apiv0.RegistryExtensions{Status: model.StatusDeleted}},
	}
	held := *bad
	held.Server.Version = "2.0.0"
	db := &restoreDB{rows: []*apiv0.ServerResponse{bad, &held}, held: held.Server.Version}
	svc := NewRegistryService(db, &config.Config{EnableRegistryValidation: true})
	change := &StatusChangeRequest{NewStatus: model.StatusActive}
	_, err := svc.UpdateServerStatus(t.Context(), held.Server.Name, held.Server.Version, change)
	require.ErrorIs(t, err, database.ErrModerationHold)
	_, err = svc.UpdateServer(t.Context(), &held, &held.Server, change)
	require.ErrorIs(t, err, database.ErrModerationHold)
	_, err = svc.UpdateAllVersionsStatus(t.Context(), held.Server.Name, change)
	require.ErrorIs(t, err, database.ErrModerationHold)
	change.Moderator = true
	_, err = svc.UpdateAllVersionsStatus(t.Context(), held.Server.Name, change)
	require.ErrorContains(t, err, "unsupported registry type")
	require.Zero(t, db.transactions)
}
