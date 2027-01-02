package commands_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/modelcontextprotocol/registry/cmd/publisher/commands"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/stretchr/testify/require"
)

func mockPublishTransport(t *testing.T, handler roundTripFunc) {
	t.Helper()
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	http.DefaultTransport = handler
}

func reply(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}

func TestPublicationRetryPolicy(t *testing.T) {
	const missing = `{"code":"package_version_not_found","retryable":true,"retryAfterSeconds":10}`
	for _, tc := range []struct {
		name, body       string
		status, attempts int
		args             []string
	}{
		{"recovered", missing, 400, 2, nil},
		{"exhausted", missing, 400, 6, nil},
		{"longer window", missing, 400, 7, []string{"--retry-timeout=10m"}},
		{"deadline", missing, 400, 1, []string{"--retry-timeout=5s"}},
		{"disabled", missing, 400, 1, []string{"--retry-timeout=0"}},
		{"expired during wait", missing, 400, 1, nil},
		{"cancel", missing, 400, 1, nil},
		{"connection loss", "", 0, 1, nil},
		{"wrong status", missing, 503, 1, nil},
		{"not retryable", `{"code":"package_version_not_found"}`, 400, 1, nil},
		{"ownership", `{"code":"package_ownership_failed","retryable":true}`, 400, 1, nil},
		{"bad hint", `{"code":"package_version_not_found","retryable":true,"retryAfterSeconds":999999999}`, 400, 1, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			SetupTestToken(t, commands.DefaultRegistryURL, "test")
			CreateTestServerJSON(t, apiv0.ServerJSON{Name: "com.example/test", Version: "1.0.0"})
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				if tc.name == "expired during wait" {
					token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(start.Add(5 * time.Second))}).SignedString([]byte("test"))
					require.NoError(t, err)
					SetupTestToken(t, commands.DefaultRegistryURL, token)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				calls := 0
				mockPublishTransport(t, func(r *http.Request) (*http.Response, error) {
					calls++
					require.Equal(t, http.MethodPost, r.Method)
					require.Equal(t, "mcp-publisher/dev", r.UserAgent())
					if tc.name == "cancel" {
						cancel()
					}
					if tc.status == 0 {
						return nil, errors.New("connection lost")
					}
					if (tc.name == "recovered" && calls == 2) || (tc.name == "longer window" && calls == 7) {
						return reply(http.StatusOK, `{"server":{}}`), nil
					}
					return reply(tc.status, tc.body), nil
				})
				err := commands.PublishCommandContext(ctx, tc.args)
				switch tc.name {
				case "longer window":
					require.NoError(t, err)
					require.Greater(t, time.Since(start), 4*time.Minute)
					require.Less(t, time.Since(start), 10*time.Minute)
				case "recovered":
					require.NoError(t, err)
					require.GreaterOrEqual(t, time.Since(start), 10*time.Second)
				default:
					require.Error(t, err)
				}
				if tc.name == "expired during wait" {
					require.ErrorContains(t, err, "token expired")
				}
				if tc.name == "cancel" {
					require.ErrorIs(t, err, context.Canceled)
				}
				require.Equal(t, tc.attempts, calls)
			})
		})
	}
}

func TestSkipExisting(t *testing.T) {
	for _, tc := range []struct {
		name, status     string
		enabled, success bool
	}{
		{"strict", "active", false, false}, {"identical", "active", true, true}, {"changed", "active", true, false}, {"deleted", "deleted", true, false}, {"deprecated", "deprecated", true, false}, {"unknown field", "active", true, false}, {"lookup failed", "active", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			SetupTestToken(t, commands.DefaultRegistryURL, "test")
			target := apiv0.ServerJSON{Name: "com.example/test", Version: "1.0.0", Description: "original"}
			CreateTestServerJSON(t, target)
			var methods []string
			mockPublishTransport(t, func(r *http.Request) (*http.Response, error) {
				methods = append(methods, r.Method)
				if r.Method == http.MethodPost {
					return reply(http.StatusBadRequest, `{"code":"version_already_exists"}`), nil
				}
				require.Empty(t, r.Header.Get("Authorization"))
				require.Equal(t, "/v0/servers/com.example%2Ftest/versions/1.0.0", r.URL.EscapedPath())
				if tc.name == "lookup failed" {
					return reply(http.StatusNotFound, ""), nil
				}
				if tc.name == "changed" {
					target.Description = "different"
				}
				data, err := json.Marshal(target)
				require.NoError(t, err)
				stored := string(data)
				if tc.name == "unknown field" {
					stored = strings.TrimSuffix(stored, "}") + `,"new":true}`
				}
				return reply(http.StatusOK, `{"server":`+stored+`,"_meta":{"io.modelcontextprotocol.registry/official":{"status":"`+tc.status+`"}}}`), nil
			})
			var args []string
			if tc.enabled {
				args = []string{"--skip-existing"}
			}
			err := commands.PublishCommand(args)
			if tc.success {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			if !tc.enabled {
				require.ErrorContains(t, err, "--skip-existing")
			}
			want := []string{http.MethodPost}
			if tc.enabled {
				want = append(want, http.MethodGet)
			}
			require.Equal(t, want, methods)
		})
	}
}

func TestPublisherUserAgent(t *testing.T) {
	old := commands.PublisherVersion
	t.Cleanup(func() { commands.PublisherVersion = old })
	SetupTestToken(t, commands.DefaultRegistryURL, "test")
	CreateTestServerJSON(t, apiv0.ServerJSON{Name: "com.example/test", Version: "1.0.0"})
	for version, want := range map[string]string{
		"1.8.27": "1.8.27", "v1.8.27": "1.8.27", "": "dev", "dev-abc123": "dev", "1.2.3+local": "dev", "1.2.3\r\nX-Test: value": "dev",
	} {
		t.Run(version, func(t *testing.T) {
			commands.PublisherVersion = version
			mockPublishTransport(t, func(r *http.Request) (*http.Response, error) {
				require.Equal(t, "mcp-publisher/"+want, r.UserAgent())
				return reply(http.StatusOK, `{"server":{}}`), nil
			})
			require.NoError(t, commands.PublishCommand(nil))
		})
	}
}
