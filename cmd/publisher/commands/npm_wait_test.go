package commands_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/registry/cmd/publisher/commands"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/require"
)

func TestWaitForNPM(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	scoped := model.Package{RegistryType: "npm", Identifier: "@scope/tool", Version: "1.2.3-beta.1"}
	CreateTestServerJSON(t, apiv0.ServerJSON{Version: "9.0.0", Packages: []model.Package{
		scoped, scoped, {RegistryType: "pypi"}, {RegistryType: "npm", Identifier: "another", Version: "2.0.0"},
	}})
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		mockPublishTransport(t, func(r *http.Request) (*http.Response, error) {
			calls++
			require.Equal(t, http.MethodGet, r.Method)
			require.Empty(t, r.Header.Get("Authorization"))
			require.Empty(t, r.Header.Get("Cookie"))
			if calls <= 2 {
				require.Equal(t, "https://registry.npmjs.org/@scope%2Ftool/1.2.3-beta.1", r.URL.String())
				if calls == 1 {
					return reply(404, ""), nil
				}
				return reply(200, `{"name":"@scope/tool","version":"1.2.3-beta.1"}`), nil
			}
			require.Equal(t, "https://registry.npmjs.org/another/2.0.0", r.URL.String())
			return reply(200, `{"name":"another","version":"2.0.0"}`), nil
		})
		require.NoError(t, commands.WaitForNPM(t.Context(), nil))
		require.Equal(t, 3, calls)
	})
}

func TestWaitForNPMFailures(t *testing.T) {
	CreateTestServerJSON(t, apiv0.ServerJSON{Packages: []model.Package{{RegistryType: "npm", Identifier: "demo", Version: "1.2.3"}}})
	for _, tc := range []struct {
		status     int
		body, want string
	}{
		{404, "", "unavailable after 3s"}, {302, "", "HTTP 302"}, {429, "", "HTTP 429"}, {500, "", "HTTP 500"},
		{200, `{"name":"demo","version":"2.0.0"}`, "different package or version"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				mockPublishTransport(t, func(*http.Request) (*http.Response, error) {
					calls++
					resp := reply(tc.status, tc.body)
					resp.Header.Set("Location", "https://example.org")
					return resp, nil
				})
				err := commands.WaitForNPM(t.Context(), []string{"--timeout=3s", "server.json"})
				require.ErrorContains(t, err, tc.want)
				require.Equal(t, 1, calls)
				if tc.status == 404 {
					require.ErrorIs(t, err, context.DeadlineExceeded)
				}
			})
		})
	}
}

func TestWaitForNPMInput(t *testing.T) {
	mockPublishTransport(t, func(*http.Request) (*http.Response, error) {
		t.Fatal("unexpected network request")
		return nil, context.Canceled
	})
	for _, p := range []model.Package{
		{Identifier: "demo", Version: "latest"}, {Identifier: "demo", Version: "1.0"},
		{Identifier: "../other", Version: "1.2.3"}, {Identifier: "bad'$(cmd)", Version: "1.2.3"},
		{Identifier: "demo", Version: "1.2.3", RegistryBaseURL: "https://example.org"},
	} {
		p.RegistryType = "npm"
		CreateTestServerJSON(t, apiv0.ServerJSON{Packages: []model.Package{p}})
		require.Error(t, commands.WaitForNPM(t.Context(), nil))
	}
	CreateTestServerJSON(t, apiv0.ServerJSON{Packages: []model.Package{{RegistryType: "oci"}}})
	require.NoError(t, commands.WaitForNPM(t.Context(), nil))
	require.Error(t, commands.WaitForNPM(t.Context(), []string{"--timeout=0"}))
}

func TestPublishMissingNPMHint(t *testing.T) {
	SetupTestToken(t, commands.DefaultRegistryURL, "test")
	CreateTestServerJSON(t, apiv0.ServerJSON{Version: "9.0.0", Packages: []model.Package{{RegistryType: "npm", Identifier: "@scope/tool", Version: "1.0.1"}}})
	synctest.Test(t, func(t *testing.T) {
		mockPublishTransport(t, func(*http.Request) (*http.Response, error) {
			time.Sleep(time.Second)
			return reply(400, `{"code":"package_version_not_found","registryType":"npm","retryable":true,"detail":"missing release"}`), nil
		})
		err := commands.PublishCommand([]string{"--retry-timeout=0"})
		require.ErrorContains(t, err, "after 1s")
		require.ErrorContains(t, err, "missing release")
		require.ErrorContains(t, err, "mcp-publisher wait-for-npm")
		require.ErrorContains(t, err, "before logging in")
		require.ErrorContains(t, err, "npm view --registry=https://registry.npmjs.org --prefer-online -- '@scope/tool@1.0.1' version")
	})
}

func TestPublishNPMWaitHint(t *testing.T) {
	for _, tc := range []struct {
		name, registry, code, version string
		wantHint                      bool
	}{
		{"missing package", "npm", "package_invalid", "1.0.0", true},
		{"invalid version", "npm", "package_invalid", "latest", false},
		{"ownership", "npm", "package_ownership_failed", "1.0.0", false},
		{"other registry", "mcpb", "package_invalid", "1.0.0", false},
		{"other version", "pypi", "package_version_not_found", "1.0.0", false},
		{"legacy response", "", "", "1.0.0", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			SetupTestToken(t, commands.DefaultRegistryURL, "test")
			CreateTestServerJSON(t, apiv0.ServerJSON{Packages: []model.Package{
				{RegistryType: "npm", Identifier: "demo", Version: tc.version},
			}})
			calls := 0
			mockPublishTransport(t, func(r *http.Request) (*http.Response, error) {
				calls++
				require.Equal(t, http.MethodPost, r.Method)
				return reply(400, `{"code":"`+tc.code+`","registryType":"`+tc.registry+`","detail":"original error"}`), nil
			})
			err := commands.PublishCommand(nil)
			require.ErrorContains(t, err, "original error")
			require.Equal(t, 1, calls)
			require.Equal(t, tc.wantHint, strings.Contains(err.Error(), "mcp-publisher wait-for-npm"))
		})
	}
}
