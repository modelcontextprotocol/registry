package router_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/malware"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

// Replay the 8+2 and 1+1 distribution in #2048 / #2084 without embedding
// or contacting a reported URL. Older versions and remote-only servers count.
func TestEndpointIncidentPreview(t *testing.T) {
	key := strings.Repeat("a", 32)
	mux, admin := parityWithSigningKey(t, false, key, "")
	srv := httptest.NewServer(mux)
	defer srv.Close()
	const preview = "/v0.1/admin/endpoint-preview"
	const incidents = "/v0/admin/endpoint-incidents"
	const remote = "https://shared.example.org/mcp?token=private-value"
	publish := func(name, version, raw string) {
		t.Helper()
		listing := apiv0.ServerJSON{Schema: model.CurrentSchemaURL, Name: name, Version: version, Description: "Example listing", Remotes: []model.Transport{{Type: "streamable-http", URL: raw}}}
		resp := sendJSON(t, mux, http.MethodPost, "/v0/publish", admin, listing)
		require.Equal(t, 200, resp.Code, resp.Body.String())
	}
	get := func() map[string][]database.EndpointWatch {
		t.Helper()
		r := sendJSON(t, mux, http.MethodGet, incidents, admin, nil)
		require.Equal(t, 200, r.Code, r.Body.String())
		require.Equal(t, "private, no-store", r.Header().Get("Cache-Control"))
		require.NotContains(t, r.Body.String(), "private-value")
		var d database.EndpointDashboard
		require.NoError(t, json.Unmarshal(r.Body.Bytes(), &d))
		require.True(t, d.PreviewOnly)
		return d.Incidents
	}
	for i := range 8 {
		publish("org.example.one/tools", fmt.Sprintf("1.%d.0", i), remote)
	}
	publish("org.example.one/utils", "1.0.0", remote)
	publish("org.example.one/utils", "1.1.0", remote)
	// This existing tenant must be found on the sweep but never held.
	publish("org.example.other/tools", "1.0.0", "https://shared.example.org/other")
	in := database.EndpointRequest{Server: "org.example.one/tools", Version: "1.0.0", Days: 90, Incident: 2048, Reason: "confirmed incident"}
	require.Equal(t, 401, sendJSON(t, mux, http.MethodPost, preview, key, in).Code)
	lookup := func() database.EndpointPreview {
		t.Helper()
		r := sendJSON(t, mux, http.MethodPost, preview, admin, in)
		require.Equal(t, 200, r.Code, r.Body.String())
		require.NotContains(t, r.Body.String(), "private-value")
		var p database.EndpointPreview
		require.NoError(t, json.Unmarshal(r.Body.Bytes(), &p))
		require.True(t, p.PreviewOnly)
		return p
	}
	p := lookup()
	require.Len(t, p.Matches, 10)
	require.Zero(t, p.WatchID)
	require.Empty(t, get())
	in.Revision = p.Revision
	in.Incident++
	require.Equal(t, 409, sendJSON(t, mux, http.MethodPost, preview, admin, in).Code)
	in.Incident--
	watch := lookup()
	require.Positive(t, watch.WatchID)
	require.Equal(t, 409, sendJSON(t, mux, http.MethodPost, preview, admin, in).Code)
	publish("org.example.two/tools", "1.8.0", remote)
	publish("org.example.two/utils", "1.1.0", remote)
	matches := get()["2048"][0].Matches
	require.Len(t, matches, 12)
	for _, m := range matches {
		require.True(t, m.Exact)
		require.Equal(t, "would-hold", m.Recommendation)
		if strings.HasPrefix(m.Server, "org.example.two/") {
			require.Equal(t, "publish", m.Source)
		}
	}
	for i := range 2 {
		result, err := malware.Sweep(t.Context(), malware.SweepConfig{RegistryURL: srv.URL, SigningKey: key, OSV: &malware.Client{}, CoveragePreview: true, CheckPackagesExist: true}, io.Discard)
		require.NoError(t, err)
		require.Equal(t, 13, result.Versions)
		resp := sendJSON(t, mux, http.MethodGet, "/v0/admin/sweep-preview", admin, nil)
		var plan database.SweepPreview
		require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &plan))
		require.NotNil(t, plan.Endpoints)
		require.Equal(t, 13, plan.Endpoints.Rechecked)
		require.Empty(t, plan.Decisions)
		if i == 0 {
			require.Equal(t, 2, plan.Endpoints.NewExact["2048"])
		} else {
			require.Empty(t, plan.Endpoints.NewExact)
		}
		matches = get()["2048"][0].Matches
		require.Len(t, matches, 13)
		other := matches[12]
		require.False(t, other.Exact)
		require.Equal(t, "review", other.Recommendation)
		require.Equal(t, "sweep", other.Source)
	}
	const mode = "/v0/admin/endpoint-mode"
	request := database.EndpointModeRequest{WatchID: watch.WatchID, Enforce: true, Reason: "confirmed exact endpoint"}
	require.Equal(t, 401, sendJSON(t, mux, http.MethodPost, mode, key, request).Code)
	switchMode := func() database.EndpointModePreview {
		t.Helper()
		r := sendJSON(t, mux, http.MethodPost, mode, admin, request)
		require.Equal(t, 200, r.Code, r.Body.String())
		require.NotContains(t, r.Body.String(), "private-value")
		var result database.EndpointModePreview
		require.NoError(t, json.Unmarshal(r.Body.Bytes(), &result))
		return result
	}
	reviewed := switchMode()
	require.False(t, reviewed.Applied)
	require.Len(t, reviewed.Watch.Matches, 13)
	request.Revision = reviewed.Revision
	require.True(t, switchMode().Applied)
	require.Equal(t, 409, sendJSON(t, mux, http.MethodPost, mode, admin, request).Code)
	listing := apiv0.ServerJSON{Schema: model.CurrentSchemaURL, Name: "org.example.three/tools", Version: "1.0.0", Description: "Example listing", Remotes: []model.Transport{{Type: "streamable-http", URL: remote}}}
	blocked := sendJSON(t, mux, http.MethodPost, "/v0/publish", admin, listing)
	require.Equal(t, 403, blocked.Code, blocked.Body.String())
	require.NotContains(t, blocked.Body.String(), "private-value")
	publish(listing.Name, listing.Version, "https://shared.example.org/other")
	request.Enforce = false
	request.Revision = ""
	request.Revision = switchMode().Revision
	require.True(t, switchMode().Applied)
	publish(listing.Name, "1.0.1", remote)
	rev := map[string]any{"watchId": watch.WatchID, "reason": "review complete"}
	require.Equal(t, 204, sendJSON(t, mux, http.MethodPost, "/v0/admin/endpoint-revoke", admin, rev).Code)
	require.Empty(t, get())
	require.Equal(t, 409, sendJSON(t, mux, http.MethodPost, preview, admin, in).Code)
}
