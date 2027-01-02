package service_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/service"
	"github.com/modelcontextprotocol/registry/internal/validators"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/require"
)

func TestPublishPolicyWithoutRestart(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"id":"MAL-2026-1","affected":[{"package":{"ecosystem":"npm","name":"demo"},"versions":["2.0.0"]}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"results":[{"vulns":[{"id":"MAL-2026-1"}]}]}`)
	}))
	defer upstream.Close()
	ctx := t.Context()
	db := database.NewTestDB(t).(*database.PostgreSQL)
	cfg := &config.Config{MalwareCheckMode: config.MalwareCheckReport, OSVAPIURL: upstream.URL, EnableRegistryValidation: true}
	svc := service.NewRegistryService(db, cfg)
	entry := apiv0.ServerJSON{Name: "com.example/test", Version: "1.0.0", Schema: model.CurrentSchemaURL, Description: "Example listing", Packages: []model.Package{{RegistryType: "npm", Identifier: "demo", Version: "2.0.0", RegistryBaseURL: "https://npm.example.com", Transport: model.Transport{Type: model.TransportTypeStdio}}}}
	// Ownership fails locally on the custom URL, so this test never contacts npm.
	_, err := svc.CreateServer(ctx, &entry)
	require.NotErrorIs(t, err, validators.ErrKnownMalware)
	_, err = db.SetAutomationRule(ctx, 1, "publish", true, "admin", "test refusal")
	require.NoError(t, err)
	_, err = svc.CreateServer(ctx, &entry)
	require.ErrorIs(t, err, validators.ErrKnownMalware)
	require.Equal(t, config.MalwareCheckReport, cfg.MalwareCheckMode)
	// Seed a previously withdrawn package and a visible sibling under an
	// older policy. Restores must honor the current publication rule.
	seed := service.NewRegistryService(db, &config.Config{})
	withdrawn := entry
	withdrawn.Name = "com.example/restore"
	_, err = seed.CreateServer(ctx, &withdrawn)
	require.NoError(t, err)
	_, err = seed.UpdateServerStatus(ctx, withdrawn.Name, withdrawn.Version, &service.StatusChangeRequest{NewStatus: model.StatusDeleted})
	require.NoError(t, err)
	sibling := withdrawn
	sibling.Version = "2.0.0"
	sibling.Packages = nil
	sibling.WebsiteURL = "https://example.com"
	_, err = seed.CreateServer(ctx, &sibling)
	require.NoError(t, err)

	_, err = svc.UpdateServerStatus(ctx, withdrawn.Name, withdrawn.Version, &service.StatusChangeRequest{NewStatus: model.StatusActive})
	require.ErrorIs(t, err, validators.ErrKnownMalware)
	_, err = svc.UpdateAllVersionsStatus(ctx, withdrawn.Name, &service.StatusChangeRequest{NewStatus: model.StatusDeprecated})
	require.ErrorIs(t, err, validators.ErrKnownMalware)
	hidden, err := svc.GetServerByNameAndVersion(ctx, withdrawn.Name, withdrawn.Version, true)
	require.NoError(t, err)
	require.Equal(t, model.StatusDeleted, hidden.Meta.Official.Status)
	latest, err := svc.GetServerByName(ctx, sibling.Name, false)
	require.NoError(t, err)
	require.Equal(t, sibling.Version, latest.Server.Version)
	require.Equal(t, model.StatusActive, latest.Meta.Official.Status)

	_, err = db.SetAutomationRule(ctx, 2, "pause", true, "admin", "test pause")
	require.NoError(t, err)
	_, err = svc.CreateServer(ctx, &entry)
	require.NotErrorIs(t, err, validators.ErrKnownMalware)
}
