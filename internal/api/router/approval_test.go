package router_test

import (
	"context"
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

// Exercise the complete signed path with a website-only version and a second
// version whose npm package disappeared. The website is never fetched by the API.
func TestSweepWebsiteReviewCannotBeApproved(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/querybatch" {
			_, _ = io.WriteString(w, `{"results":[{}]}`)
			return
		}
		if r.URL.Path != "/demo" {
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()
	key := strings.Repeat("x", 32)
	mux, admin := parityWithSigningKey(t, false, key, upstream.URL)
	server := httptest.NewServer(mux)
	defer server.Close()
	entry := apiv0.ServerJSON{Name: "com.example/test", Version: "0.1.0", Schema: model.CurrentSchemaURL, Description: "Setup guide", WebsiteURL: "https://example.com/setup"}
	require.Equal(t, 200, sendJSON(t, mux, http.MethodPost, "/v0/publish", admin, entry).Code)
	entry.Version = "0.4.0"
	entry.Packages = []model.Package{{RegistryType: "npm", Identifier: "demo", Version: entry.Version, Transport: model.Transport{Type: model.TransportTypeStdio}}}
	require.Equal(t, 200, sendJSON(t, mux, http.MethodPost, "/v0/publish", admin, entry).Code)
	cfg := malware.SweepConfig{RegistryURL: server.URL, SigningKey: key, OSV: malware.NewClient(upstream.URL, 2*time.Second, 0),
		CheckPackagesExist: true, CoveragePreview: true, PackageRegistryURLs: map[string]string{"npm": upstream.URL},
		ProbeWebsite: func(_ context.Context, raw string) malware.WebsiteResult {
			require.Equal(t, entry.WebsiteURL, raw)
			return malware.WebsiteResult{Check: malware.WebsiteSetup, Status: 200}
		}}
	result, err := malware.Sweep(t.Context(), cfg, io.Discard)
	require.NoError(t, err)
	require.Equal(t, 2, result.Versions)
	require.Equal(t, 1, result.Missing)
	res := sendJSON(t, mux, http.MethodGet, "/v0.1/admin/sweep-preview", admin, nil)
	require.Equal(t, 200, res.Code)
	var plan database.SweepPreview
	require.NoError(t, json.Unmarshal(res.Body.Bytes(), &plan))
	require.Len(t, plan.Decisions, 1)
	v := plan.Verification
	require.NotNil(t, v)
	require.Empty(t, v.Paused)
	require.Zero(t, v.Applied)
	require.True(t, v.PreviewOnly)
	require.True(t, v.NeedsAttention)
	require.Len(t, v.Decisions, 1)
	d := v.Decisions[0]
	require.Equal(t, "0.4.0", d.Version)
	require.Equal(t, "review", d.Recommendation)
	require.Equal(t, malware.WebsiteSetup.ReviewReason(), d.Reason)
	require.Empty(t, d.Rule)
	body := map[string]any{"runId": v.RunID, "findingIds": []int64{d.ID}}
	require.Equal(t, 409, sendJSON(t, mux, http.MethodPost, "/v0.1/admin/automation-approval", admin, body).Code)
	for _, version := range []string{"0.1.0", "0.4.0"} {
		require.Equal(t, 200, sendJSON(t, mux, http.MethodGet, "/v0.1/servers/com.example%2Ftest/versions/"+version, admin, nil).Code)
	}
}

func TestSweepWebsiteMalwareIsReviewOnly(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/querybatch":
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "demo-setup") {
				_, _ = io.WriteString(w, `{"results":[{"vulns":[{"id":"MAL-2026-1234"}]}]}`)
			} else {
				_, _ = io.WriteString(w, `{"results":[{}]}`)
			}
		case "/v1/vulns/MAL-2026-1234":
			_, _ = io.WriteString(w, `{"id":"MAL-2026-1234","affected":[{"package":{"ecosystem":"PyPI","name":"demo-setup"},"versions":["4.0.0"]}]}`)
		case "/demo":
			_, _ = io.WriteString(w, `{"name":"demo","versions":{"1.0.0":{}}}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	key := strings.Repeat("x", 32)
	mux, admin := parityWithSigningKey(t, false, key, upstream.URL)
	server := httptest.NewServer(mux)
	defer server.Close()
	entry := apiv0.ServerJSON{Name: "com.example/test", Version: "1.0.0", Schema: model.CurrentSchemaURL, Description: "Setup guide", WebsiteURL: "https://github.com/owner/example"}
	require.Equal(t, 200, sendJSON(t, mux, http.MethodPost, "/v0/publish", admin, entry).Code)
	other := entry
	other.Name = "com.example/other"
	other.WebsiteURL = ""
	other.Packages = []model.Package{{RegistryType: "npm", Identifier: "demo", Version: entry.Version, Transport: model.Transport{Type: model.TransportTypeStdio}}}
	require.Equal(t, 200, sendJSON(t, mux, http.MethodPost, "/v0/publish", admin, other).Code)
	cfg := malware.SweepConfig{RegistryURL: server.URL, SigningKey: key, OSV: malware.NewClient(upstream.URL, 2*time.Second, 0),
		CheckPackagesExist: true, CoveragePreview: true, PackageRegistryURLs: map[string]string{"npm": upstream.URL},
		ProbeWebsite: func(_ context.Context, raw string) malware.WebsiteResult {
			require.Equal(t, "https://raw.githubusercontent.com/owner/example/HEAD/README.md", raw)
			return malware.WebsiteResult{Check: malware.WebsiteSetup, Status: 200, Packages: malware.WebsitePackages("uvx demo-setup")}
		}}
	var log strings.Builder
	result, err := malware.Sweep(t.Context(), cfg, &log)
	require.NoError(t, err)
	require.Equal(t, 1, result.WebsiteMatches)
	require.Zero(t, result.Hits)
	require.Contains(t, log.String(), "REGISTRY_MALWARE_SWEEP_WEBSITE ")
	require.NotContains(t, log.String(), "owner/example")
	require.Contains(t, log.String(), "demo-setup@unpinned")
	res := sendJSON(t, mux, http.MethodGet, "/v0.1/admin/sweep-preview", admin, nil)
	require.Equal(t, 200, res.Code)
	var plan database.SweepPreview
	require.NoError(t, json.Unmarshal(res.Body.Bytes(), &plan))
	require.Len(t, plan.Decisions, 1)
	f := plan.Decisions[0].Evidence
	require.Equal(t, malware.ReasonWebsiteMalware, f.Reason)
	require.Equal(t, "demo-setup", f.Package)
	require.Empty(t, f.PackageVersion)
	require.Equal(t, []string{"MAL-2026-1234"}, f.OSV)
	v := plan.Verification
	require.NotNil(t, v)
	require.Empty(t, v.Paused)
	require.Zero(t, v.Applied)
	require.True(t, v.PreviewOnly)
	require.True(t, v.NeedsAttention)
	require.Len(t, v.Decisions, 1)
	d := v.Decisions[0]
	require.Equal(t, "review", d.Recommendation)
	require.Contains(t, d.Reason, "No release was specified")
	require.Empty(t, d.Rule)
	body := map[string]any{"runId": v.RunID, "findingIds": []int64{d.ID}}
	require.Equal(t, 409, sendJSON(t, mux, http.MethodPost, "/v0.1/admin/automation-approval", admin, body).Code)
	require.Equal(t, 200, sendJSON(t, mux, http.MethodGet, "/v0.1/servers/com.example%2Ftest/versions/1.0.0", admin, nil).Code)
}
