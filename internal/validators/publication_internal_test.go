package validators

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/malware"
	"github.com/modelcontextprotocol/registry/internal/validators/registries"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/require"
)

func TestPublicationBundleIntegrity(t *testing.T) {
	lower := strings.Repeat("a", 64)
	for _, tc := range []struct {
		expected  string
		digest    string
		valid     bool
		reference string
	}{
		{lower, lower, true, ""},
		{strings.ToUpper(lower), lower, true, ""},
		{lower, "", true, "bundle-unverified"},
		{lower, strings.Repeat("b", 64), false, "bundle-digest-mismatch"},
	} {
		pkg := model.Package{FileSHA256: tc.expected}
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

type staticResolver []net.IPAddr

func (r staticResolver) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	return r, nil
}

func TestPublicationFailureSkipsAdvisoryProbes(t *testing.T) {
	cfg := &config.Config{EnableRegistryValidation: true}
	SetHostResolverForTest(t, staticResolver{{IP: net.IPv4(127, 0, 0, 1)}})

	for _, tc := range []struct {
		name string
		req  apiv0.ServerJSON
		path string
	}{
		{
			name: "package failure",
			req: apiv0.ServerJSON{
				Name:       "com.example/demo",
				Version:    "1.0.0",
				WebsiteURL: "https://example.com/setup?demo=1",
				Packages: []model.Package{{
					RegistryType: model.RegistryTypeMCPB,
					Identifier:   "https://example.com/demo.mcpb",
					FileSHA256:   strings.Repeat("a", 64),
				}},
			},
			path: "packages[0]",
		},
		{
			name: "remote address failure",
			req: apiv0.ServerJSON{
				Name:       "com.example/demo",
				Version:    "1.0.0",
				WebsiteURL: "https://example.com/setup?demo=1",
				Remotes: []model.Transport{{
					Type: model.TransportTypeStreamableHTTP,
					URL:  "https://service.example/mcp?demo=1",
				}},
			},
			path: "remotes",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			publish, err := ValidatePublication(t.Context(), tc.req, cfg, false, nil)
			require.Error(t, err)
			require.False(t, publish.Valid)
			require.Len(t, publish.Issues, 1)
			require.Equal(t, tc.path, publish.Issues[0].Path)

			preview, err := ValidatePublication(t.Context(), tc.req, cfg, true, nil)
			require.Error(t, err)
			require.False(t, preview.Valid)
			require.Greater(t, len(preview.Issues), 1)
			require.Equal(t, tc.path, preview.Issues[0].Path)
		})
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

func TestPublishAdvisoryBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		slow := advisoryProbe{"website", "websiteUrl", func(ctx context.Context, r *ValidationResult) {
			<-ctx.Done()
			// A stalled transport must not hold up the response or replace
			// missing evidence with a misleading negative result.
			time.Sleep(time.Second)
			r.checkWebsiteSetup(ctx, malware.WebsiteResult{Check: malware.WebsiteNotFound}, &config.Config{}, false)
		}}
		fast := advisoryProbe{"hosted", "remotes", func(_ context.Context, r *ValidationResult) {
			r.checkHandshake("remotes[0].url", HostedResult{Status: http.StatusGone})
		}}
		start := time.Now()
		got := <-runAdvisoryProbes(ctx, false, []advisoryProbe{slow, fast})
		require.Equal(t, 300*time.Millisecond, time.Since(start))
		require.NoError(t, ctx.Err(), "the deadline cannot cancel required checks")
		require.True(t, got.Valid)
		require.Len(t, got.Issues, 2)
		require.Equal(t, "probe-timeout", got.Issues[0].Reference)
		require.Equal(t, ValidationIssueSeverityInconclusive, got.Issues[0].Severity)
		require.False(t, got.Issues[0].Required)
		require.Equal(t, "remote-path", got.Issues[1].Reference)
		require.Equal(t, 1, len(advisorySlots))
		time.Sleep(2 * time.Second)
		require.Empty(t, advisorySlots)
		require.Len(t, got.Issues, 2)
	})
}

func TestOnlinePreviewKeepsAdvisoryWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		probes := []advisoryProbe{
			{"hosted", "remotes", func(_ context.Context, r *ValidationResult) {
				time.Sleep(2 * time.Second)
				r.checkHandshake("remotes[0].url", HostedResult{Status: http.StatusNotFound})
			}},
			{"website", "websiteUrl", func(ctx context.Context, _ *ValidationResult) { <-ctx.Done() }},
		}
		start := time.Now()
		got := <-runAdvisoryProbes(t.Context(), true, probes)
		require.Equal(t, 5*time.Second, time.Since(start))
		require.Len(t, got.Issues, 2)
		require.Equal(t, "remote-path", got.Issues[0].Reference)
		require.Equal(t, "probe-timeout", got.Issues[1].Reference)
	})
}

type slowPrivateResolver struct{}

func (slowPrivateResolver) LookupIPAddr(ctx context.Context, _ string) ([]net.IPAddr, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(time.Second):
		return []net.IPAddr{{IP: net.IPv4(127, 0, 0, 1)}}, nil
	}
}

func TestPublishWaitsForRequiredAddressCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		SetHostResolverForTest(t, slowPrivateResolver{})
		req := apiv0.ServerJSON{Name: "com.example/demo", Version: "1.0.0",
			Remotes: []model.Transport{{Type: model.TransportTypeStreamableHTTP, URL: "https://service.example/mcp?demo=1"}}}
		start := time.Now()
		got, err := ValidatePublication(t.Context(), req, &config.Config{EnableRegistryValidation: true}, false, nil)
		require.Error(t, err)
		require.Equal(t, time.Second, time.Since(start))
		require.False(t, got.Valid)
		require.Len(t, got.Issues, 1)
		require.Equal(t, "remote-address", got.Issues[0].Reference)
	})
}
