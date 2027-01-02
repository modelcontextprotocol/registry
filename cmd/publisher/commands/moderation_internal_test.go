package commands

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/stretchr/testify/require"
)

func TestPublisherModerationCommands(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer saved" {
			http.Error(w, "missing token", http.StatusUnauthorized)
			return
		}
		switch r.Method + " " + r.RequestURI {
		case "GET /v0/publisher/servers/org.example%2Fdemo/moderation?before=45":
			fmt.Fprint(w, `{"events":[{"version":"1.0","action":"edit","reason":"Reference moved\u001b","added":["npm new"],"removed":["npm old"],"nextStep":"Validate again"}],"nextBefore":5}`)
		case "POST /v0/publisher/servers/org.example%2Fdemo/versions/1.0/revalidate":
			fmt.Fprint(w, `{"version":"1.0","action":"revalidation-request","reason":"Review queued","revalidation":{"preview":true,"state":"pending"}}`)
		default:
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"detail":"No access"}`)
		}
	}))
	defer server.Close()
	saved := map[string]string{"registry": server.URL, "token": "saved"}
	var out bytes.Buffer
	const name = "org.example/demo"
	require.NoError(t, moderationRequest(t.Context(), &out, saved, name, "", 45, false))
	for _, want := range []string{"Removed npm old", "Added npm new", "Validate again", "--before 5"} {
		require.Contains(t, out.String(), want)
	}
	require.NotContains(t, out.String(), "\x1b")
	out.Reset()
	require.NoError(t, moderationRequest(t.Context(), &out, saved, name, "1.0", 0, false))
	require.Contains(t, out.String(), "preview, pending")
	out.Reset()
	require.NoError(t, moderationRequest(t.Context(), &out, saved, name, "1.0", 0, true))
	require.Contains(t, out.String(), `"preview":true`)
	require.EqualError(t, moderationRequest(t.Context(), &out, saved, name, "wrong", 0, false), "No access")
}

func TestPublisherHeldNeverSkipsOrRetries(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"code":"version_held","detail":"Run mcp-publisher history"}`)
	}))
	defer server.Close()
	err := publish(t.Context(), server.URL, map[string]string{"token": "saved"}, nil, apiv0.ServerJSON{Name: "org.example/held", Version: "1.0"}, true, 0)
	var p *publishError
	require.True(t, errors.As(err, &p))
	require.Equal(t, apiv0.VersionHeld, p.Code)
	require.ErrorContains(t, err, "mcp-publisher history")
	require.NotContains(t, err.Error(), "permissions")
	require.Equal(t, 1, calls)
}
