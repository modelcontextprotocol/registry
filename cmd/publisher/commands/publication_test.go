package commands_test

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/registry/cmd/publisher/commands"
	"github.com/modelcontextprotocol/registry/internal/validators"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPublisherOnlineAndOffline(t *testing.T) {
	server := apiv0.ServerJSON{Schema: model.CurrentSchemaURL, Name: "com.example/test", Version: "1.0.0", Description: "Example server", WebsiteURL: "https://example.com/setup"}
	report := validators.ValidationResult{Valid: true, Online: true, Issues: []validators.ValidationIssue{
		validators.NewValidationIssue(validators.ValidationIssueTypeOnline, "websiteUrl", "Review the setup page.\nUntrusted text", validators.ValidationIssueSeverityWarning, "website-setup"),
		validators.NewValidationIssue(validators.ValidationIssueTypeOnline, "repository.url", "Retry later.", validators.ValidationIssueSeverityInconclusive, "repository-unverified"),
	}}
	var preflights, publishes atomic.Int32
	registry := SetupMockRegistryServer(t, func(w http.ResponseWriter, r *http.Request) {
		publishes.Add(1)
		assert.Equal(t, "Bearer demo", r.Header.Get("Authorization"))
		_ = json.NewEncoder(w).Encode(map[string]any{"server": server, "validation": report})
	}, func(w http.ResponseWriter, r *http.Request) {
		preflights.Add(1)
		if r.URL.Query().Get("online") == "true" {
			assert.Equal(t, "Bearer demo", r.Header.Get("Authorization"))
			_ = json.NewEncoder(w).Encode(report)
			return
		}
		assert.Empty(t, r.Header.Get("Authorization"))
		_ = json.NewEncoder(w).Encode(validators.ValidationResult{Valid: true})
	})
	SetupTestToken(t, registry.URL, "demo")
	_, file := CreateTestServerJSON(t, server)
	output, err := os.CreateTemp(t.TempDir(), "stdout")
	require.NoError(t, err)
	previous := os.Stdout
	os.Stdout = output
	t.Cleanup(func() { os.Stdout = previous; _ = output.Close() })
	require.NoError(t, commands.ValidateCommand([]string{"--offline", file}))
	require.Zero(t, preflights.Load())
	require.NoError(t, commands.ValidateCommand([]string{file}))
	require.NoError(t, commands.ValidateCommand([]string{file, "--online"}))
	require.Zero(t, publishes.Load())
	require.NoError(t, commands.PublishCommand(nil))
	require.EqualValues(t, 1, publishes.Load())
	require.EqualValues(t, 2, preflights.Load())
	_, err = output.Seek(0, io.SeekStart)
	require.NoError(t, err)
	data, err := io.ReadAll(output)
	require.NoError(t, err)
	require.Equal(t, 2, strings.Count(string(data), "[warning] websiteUrl"))
	require.Equal(t, 2, strings.Count(string(data), "[inconclusive] repository.url"))
	require.NotContains(t, string(data), "\nUntrusted")
	require.NotContains(t, string(data), "Validation failed")
}

func TestOnlineValidationRequiresSupport(t *testing.T) {
	registry := SetupMockRegistryServer(t, nil, nil)
	CreateTestServerJSON(t, apiv0.ServerJSON{Schema: model.CurrentSchemaURL, Name: "com.example/test", Version: "1.0.0", WebsiteURL: "https://example.com/setup"})
	SetupTestToken(t, registry.URL, "")
	require.Error(t, commands.ValidateCommand([]string{"--online"}))
	SetupTestToken(t, registry.URL, "demo")
	require.ErrorContains(t, commands.ValidateCommand([]string{"--online"}), "did not perform online validation")
	require.Error(t, commands.ValidateCommand([]string{"--offline", "--online"}))
}
