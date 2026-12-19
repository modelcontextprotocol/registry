package router_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/malware"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/require"
)

func TestApproveVerifiedActions(t *testing.T) {
	var withdrawn atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/vulns/MAL-2026-1" || withdrawn.Load() {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"id":"MAL-2026-1","affected":[{"package":{"ecosystem":"npm","name":"demo"},"versions":["2.0.0"]}]}`)
	}))
	defer upstream.Close()
	key := strings.Repeat("x", 32)
	mux, admin := parityWithSigningKey(t, false, key, upstream.URL)
	server := httptest.NewServer(mux)
	defer server.Close()
	const path = "/v0.1/admin/automation-approval"
	const base = "/v0.1/admin/"
	get := func(path string, dest any) {
		t.Helper()
		res := sendJSON(t, mux, http.MethodGet, path, admin, nil)
		require.Equal(t, 200, res.Code, res.Body.String())
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), dest))
	}
	type receipt struct {
		PreviewOnly bool                   `json:"previewOnly"`
		Revision    string                 `json:"revision"`
		Selection   database.SweepApproval `json:"selection"`
	}
	post := func(body any, code int) receipt {
		t.Helper()
		r := sendJSON(t, mux, http.MethodPost, path, admin, body)
		require.Equal(t, code, r.Code, r.Body.String())
		var result receipt
		if code == 200 {
			require.Equal(t, "private, no-store", r.Header().Get("Cache-Control"))
			require.NoError(t, json.Unmarshal(r.Body.Bytes(), &result))
		}
		return result
	}
	listing := func(version string) int {
		return sendJSON(t, mux, http.MethodGet, "/v0.1/servers/com.example%2Ftest/versions/"+version, admin, nil).Code
	}
	s := malware.Submission{CheckedPackages: true, Report: malware.Report{Registry: server.URL, Event: malware.ReportMarker, Complete: true, Versions: 2, Packages: 2, Malware: 2, ToReview: 2}}
	for _, version := range []string{"1.0.0", "2.0.0"} {
		entry := apiv0.ServerJSON{Name: "com.example/test", Version: version, Schema: model.CurrentSchemaURL, Description: "Example listing", Packages: []model.Package{{RegistryType: "npm", Identifier: "demo", Version: "2.0.0", Transport: model.Transport{Type: model.TransportTypeStdio}}}}
		require.Equal(t, 200, sendJSON(t, mux, http.MethodPost, "/v0/publish", admin, entry).Code)
		s.Entries = append(s.Entries, malware.Finding{Reason: malware.ReasonMalware, Server: entry.Name, Version: version, Status: "active", RegistryType: "npm", Package: "demo", PackageVersion: "2.0.0", OSV: []string{"MAL-2026-1"}})
	}
	s.ObservedAt = time.Now().UTC()
	require.NoError(t, s.Send(t.Context(), key))
	var plan database.SweepPreview
	get(base+"sweep-preview", &plan)
	v := plan.Verification
	require.True(t, v.PreviewOnly)
	require.Len(t, v.Decisions, 2)
	first, second := v.Decisions[0], v.Decisions[1]
	body := map[string]any{"runId": v.RunID, "findingIds": []int64{first.ID}}
	require.Equal(t, 401, sendJSON(t, mux, http.MethodPost, path, key, body).Code)
	post(map[string]any{"runId": v.RunID, "findingIds": []int64{first.ID, first.ID}}, 422)
	post(map[string]any{"runId": v.RunID, "findingIds": []int64{first.ID, 999999}}, 409)
	preview := post(body, 200)
	require.True(t, preview.PreviewOnly)
	require.NotEmpty(t, preview.Revision)
	require.Len(t, preview.Selection.Actions, 1)
	require.Equal(t, first, preview.Selection.Actions[0].Decision)
	require.Equal(t, 200, listing(first.Version))
	body["revision"] = preview.Revision
	post(body, 422)
	body["reason"] = "approved privately"
	body["findingIds"] = []int64{second.ID}
	post(body, 409)
	body["findingIds"] = []int64{first.ID}
	withdrawn.Store(true)
	post(body, 409)
	require.Equal(t, 200, listing(first.Version))
	withdrawn.Store(false)
	applied := post(body, 200)
	require.False(t, applied.PreviewOnly)
	id := applied.Selection.Actions[0].Decision.ActionID
	require.Positive(t, id)
	require.Equal(t, 404, listing(first.Version))
	require.Equal(t, 200, listing(second.Version))
	post(body, 409)
	var policy database.AutomationPolicy
	get(base+"automation-policy", &policy)
	require.EqualValues(t, 1, policy.Revision)
	for _, enabled := range policy.Rules {
		require.False(t, enabled)
	}
	var after database.SweepPreview
	get(base+"sweep-preview", &after)
	require.Equal(t, plan, after)
	undo := map[string]any{"actionId": id, "reason": "local test reversal"}
	require.Equal(t, 204, sendJSON(t, mux, http.MethodPost, base+"automation-undo", admin, undo).Code)
	require.Equal(t, 200, listing(first.Version))
	post(body, 409)
}
