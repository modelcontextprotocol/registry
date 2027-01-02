package router_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/malware"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/require"
)

func TestSignedAutomationLifecycle(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/vulns/MAL-2026-1" {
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
	const policy = "/v0.1/admin/automation-policy"
	const runs = "/v0.1/admin/automation-runs"
	const undo = "/v0.1/admin/automation-undo"
	const listing = "/v0.1/servers/com.example%2Ftest/versions/1.0.0"
	change := func(rev int, rule string, on bool) map[string]any {
		return map[string]any{"revision": rev, "rule": rule, "enabled": on, "reason": "controlled test"}
	}
	get := func(path string, dest any) {
		t.Helper()
		r := sendJSON(t, mux, http.MethodGet, path, admin, nil)
		require.Equal(t, 200, r.Code, r.Body.String())
		require.Equal(t, "private, no-store", r.Header().Get("Cache-Control"))
		require.NoError(t, json.Unmarshal(r.Body.Bytes(), dest))
	}
	post := func(path string, body any, code int) {
		t.Helper()
		r := sendJSON(t, mux, http.MethodPost, path, admin, body)
		require.Equal(t, code, r.Code, r.Body.String())
	}
	require.Equal(t, 401, sendJSON(t, mux, http.MethodPost, policy, key, change(1, "malware", true)).Code)
	require.Equal(t, 401, sendJSON(t, mux, http.MethodGet, runs, key, nil).Code)
	var p database.AutomationPolicy
	get(policy, &p)
	require.EqualValues(t, 1, p.Revision)
	require.Len(t, p.Rules, 8)
	require.Contains(t, p.Rules, database.RuleImageHold)
	require.Contains(t, p.Rules, database.RuleImageRemove)
	for _, enabled := range p.Rules {
		require.False(t, enabled)
	}
	post(policy, change(1, "invalid", true), 422)
	bad := change(1, "malware", true)
	bad["reason"] = " "
	post(policy, bad, 422)
	entry := apiv0.ServerJSON{Name: "com.example/test", Version: "1.0.0", Schema: model.CurrentSchemaURL, Description: "Example listing", Packages: []model.Package{{RegistryType: "npm", Identifier: "demo", Version: "2.0.0", Transport: model.Transport{Type: model.TransportTypeStdio}}}}
	post("/v0/publish", entry, 200)
	f := malware.Finding{Reason: malware.ReasonMalware, Server: entry.Name, Version: entry.Version, Status: "active", RegistryType: "npm", Package: "demo", PackageVersion: "2.0.0", OSV: []string{"MAL-2026-1"}}
	s := malware.Submission{CheckedPackages: true, Report: malware.Report{Registry: server.URL, Event: malware.ReportMarker, Complete: true, Versions: 1, Packages: 1, Malware: 1, ToReview: 1, Entries: []malware.Finding{f}}}
	deliver := func() *database.SweepVerification {
		t.Helper()
		s.ObservedAt = time.Now().UTC()
		require.NoError(t, s.Send(t.Context(), key))
		var plan database.SweepPreview
		get("/v0.1/admin/sweep-preview", &plan)
		require.NotNil(t, plan.Verification)
		return plan.Verification
	}
	initial := deliver()
	require.True(t, initial.PreviewOnly)
	require.Equal(t, 1, initial.Counts["would-hold"])
	require.Equal(t, 200, sendJSON(t, mux, http.MethodGet, listing, admin, nil).Code)
	post(policy, change(1, "malware", true), 200)
	post(policy, change(1, "dismiss", true), 409)
	require.NoError(t, s.Send(t.Context(), key))
	require.Equal(t, 200, sendJSON(t, mux, http.MethodGet, listing, admin, nil).Code)
	post(policy, change(2, "pause", true), 200)
	require.Contains(t, deliver().Paused, "admin pause")
	post(policy, change(3, "pause", false), 200)
	applied := deliver()
	require.Equal(t, 1, applied.Applied, "%+v", applied)
	require.False(t, applied.PreviewOnly)
	require.Equal(t, 404, sendJSON(t, mux, http.MethodGet, listing, admin, nil).Code)
	require.NoError(t, s.Send(t.Context(), key))
	var history []database.SweepPreview
	get(runs, &history)
	require.Len(t, history, 3)
	require.Equal(t, applied.RunID, history[0].Verification.RunID)
	action := map[string]any{"actionId": applied.Decisions[0].ActionID, "reason": "false positive"}
	require.Equal(t, 401, sendJSON(t, mux, http.MethodPost, undo, key, action).Code)
	post(undo, action, 204)
	post(undo, action, 409)
	require.Equal(t, 200, sendJSON(t, mux, http.MethodGet, listing, admin, nil).Code)
	next := deliver()
	require.Zero(t, next.Applied)
	require.NotEmpty(t, next.Decisions[0].Deferred)
	require.True(t, next.NeedsAttention)
	get(policy, &p)
	post(policy, change(int(p.Revision), "image-hold", true), 200)
	post(policy, change(int(p.Revision), "image-remove", true), 409)
	get(policy, &p)
	require.True(t, p.Enabled(database.RuleImageHold))
	require.False(t, p.Enabled(database.RuleImageRemove))
	post(policy, change(int(p.Revision), "image-remove", true), 200)
	get(policy, &p)
	require.True(t, p.Enabled(database.RuleImageRemove))
}
