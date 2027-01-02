package commands

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFetchAllVersionsStatus(t *testing.T) {
	const cursor = "com.example/server:1+build&more"
	const first = `{"servers":[{"server":{"version":"1+build&more"}}],"metadata":{"nextCursor":"com.example/server:1+build&more"}}`
	for _, tc := range []struct {
		name, last string
		wantError  bool
	}{
		{"complete", `{"servers":[{"server":{"version":"0"},"_meta":{"io.modelcontextprotocol.registry/official":{"status":"deleted"}}}]}`, false},
		{"loop", `{"servers":[{"server":{"version":"0"}}],"metadata":{"nextCursor":"com.example/server:1+build&more"}}`, true},
		{"older replica ignores cursor", `{"servers":[{"server":{"version":"1+build&more"}},{"server":{"version":"0"}}]}`, true},
		{"missing servers", `{}`, true},
		{"failure", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "/v0/servers/com.example%2Fserver/versions", r.URL.EscapedPath())
				assert.Equal(t, "Bearer example", r.Header.Get("Authorization"))
				assert.Equal(t, "true", r.URL.Query().Get("include_deleted"))
				assert.Equal(t, "100", r.URL.Query().Get("limit"))
				if r.URL.Query().Get("cursor") == "" {
					_, _ = fmt.Fprint(w, first)
					return
				}
				assert.Equal(t, cursor, r.URL.Query().Get("cursor"))
				if tc.last == "" {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				_, _ = fmt.Fprint(w, tc.last)
			}))
			defer server.Close()
			result, err := fetchAllVersionsStatus(server.URL, "com.example/server", "example")
			if tc.wantError {
				require.Error(t, err)
				require.Nil(t, result)
				return
			}
			require.NoError(t, err)
			require.Equal(t, []VersionInfo{{Version: "1+build&more", Status: "unknown"}, {Version: "0", Status: "deleted"}}, result)
		})
	}
}

func TestBulkStatusPreviewWithLegacyRegistry(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.URL.Query().Get("cursor"))
		_, _ = fmt.Fprint(w, `{"servers":[{"server":{"version":"2"}},{"server":{"version":"1"}}],"metadata":{"count":2}}`)
	}))
	defer server.Close()
	got, err := fetchAllVersionsStatus(server.URL, "com.example/server", "example")
	require.NoError(t, err)
	require.Equal(t, []VersionInfo{{Version: "2", Status: "unknown"}, {Version: "1", Status: "unknown"}}, got)
}
