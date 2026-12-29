package validators

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/malware"
	"github.com/modelcontextprotocol/registry/internal/validators/registries"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/require"
)

func TestPublicationBundleIntegrity(t *testing.T) {
	pkg := model.Package{FileSHA256: strings.Repeat("a", 64)}
	for _, tc := range []struct {
		digest    string
		valid     bool
		reference string
	}{
		{pkg.FileSHA256, true, ""},
		{"", true, "bundle-unverified"},
		{strings.Repeat("b", 64), false, "bundle-digest-mismatch"},
	} {
		r := &ValidationResult{Valid: true}
		err := r.verifyBundle(t.Context(), 2, pkg, func(context.Context, model.Package) string { return tc.digest })
		require.Equal(t, tc.valid, err == nil)
		require.Equal(t, tc.valid, r.Valid)
		if tc.reference == "" {
			require.Empty(t, r.Issues)
			continue
		}
		require.Len(t, r.Issues, 1)
		require.Equal(t, "packages[2].fileSha256", r.Issues[0].Path)
		require.Equal(t, tc.reference, r.Issues[0].Reference)
	}
}

func TestPublicationMaskedThrottle(t *testing.T) {
	probe := probeMCP(t.Context(), probeTransport(func(*http.Request) *http.Response {
		resp := probeReply(http.StatusNotFound, "", "")
		resp.Header.Set("Retry-After", "30")
		return resp
	}), "https://example.com/mcp")
	require.Zero(t, probe.Status)
}

func TestPublicationAvailability(t *testing.T) {
	r := &ValidationResult{Valid: true}
	r.checkHandshake("remotes[0].url", HostedResult{Status: http.StatusOK, Protocol: malware.ProbeProtocol})
	require.Empty(t, r.Issues)
	for _, status := range []int{0, 401, 403, 429, 503} {
		r.checkHandshake("remotes[0].url", HostedResult{Status: status})
		require.Equal(t, ValidationIssueSeverityInconclusive, r.Issues[len(r.Issues)-1].Severity)
	}
	r.checkHandshake("remotes[0].url", HostedResult{Status: 404})
	require.Equal(t, ValidationIssueSeverityWarning, r.Issues[len(r.Issues)-1].Severity)
	r.checkSource(malware.RepositoryCheck{State: "provider-limited"}, "a/b")
	require.Equal(t, ValidationIssueSeverityInconclusive, r.Issues[len(r.Issues)-1].Severity)
	r.checkSource(malware.RepositoryCheck{State: "publicly-unavailable"}, "a/b")
	require.Equal(t, "repository-unavailable", r.Issues[len(r.Issues)-1].Reference)
	r.checkSource(malware.RepositoryCheck{State: "visible", Canonical: "a/moved"}, "a/b")
	require.Equal(t, "repository-moved", r.Issues[len(r.Issues)-1].Reference)
	require.True(t, r.Valid)
	r.packageFailure(1, &registries.ValidationError{RegistryType: model.RegistryTypeOCI, Code: apiv0.PackageRegistryUnavailable, Err: errors.New("429")})
	require.False(t, r.Valid)
	require.Error(t, r.FirstError())
	require.True(t, r.Issues[len(r.Issues)-1].Required)
	require.Equal(t, ValidationIssueSeverityInconclusive, r.Issues[len(r.Issues)-1].Severity)
}

func TestPublicationMalwarePolicy(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/v1/querybatch":
			_, _ = io.WriteString(w, `{"results":[{"vulns":[{"id":"MAL-2026-1"}]}]}`)
		case "/v1/vulns/MAL-2026-1":
			_, _ = io.WriteString(w, `{"id":"MAL-2026-1","affected":[{"package":{"ecosystem":"npm","name":"example"},"versions":["1.0.0"]}]}`)
		default:
			http.NotFound(w, req)
		}
	}))
	defer server.Close()
	cfg := &config.Config{OSVAPIURL: server.URL, MalwareCheckMode: config.MalwareCheckEnforce}
	r := &ValidationResult{Valid: true}
	page := malware.WebsiteResult{Check: malware.WebsiteSetup, Packages: malware.WebsitePackages("npx example@1.0.0")}
	r.checkWebsiteSetup(t.Context(), page, cfg, true)
	require.True(t, r.Valid)
	require.Len(t, r.Issues, 1)
	require.Equal(t, "website-malware", r.Issues[0].Reference)
	require.Contains(t, r.Issues[0].Message, "MAL-2026-1")
	req := apiv0.ServerJSON{Packages: []model.Package{{RegistryType: model.RegistryTypeNPM, Identifier: "example", Version: "1.0.0"}}}
	for _, preview := range []bool{true, false} {
		result := &ValidationResult{Valid: true}
		require.ErrorIs(t, checkKnownMalware(t.Context(), req, cfg, result, preview), ErrKnownMalware)
		require.False(t, result.Valid)
		require.Equal(t, "known_malware", result.Issues[0].Reference)
	}
	cfg.MalwareCheckMode = config.MalwareCheckReport
	result := &ValidationResult{Valid: true}
	require.NoError(t, checkKnownMalware(t.Context(), req, cfg, result, true))
	require.True(t, result.Valid)
	require.Equal(t, ValidationIssueSeverityWarning, result.Issues[0].Severity)
	server.Close()
	result = &ValidationResult{Valid: true}
	require.NoError(t, checkKnownMalware(t.Context(), req, cfg, result, true))
	require.True(t, result.Valid)
	require.Equal(t, ValidationIssueSeverityInconclusive, result.Issues[0].Severity)
}
