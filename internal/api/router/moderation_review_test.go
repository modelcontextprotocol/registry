package router_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/malware"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/require"
)

func TestModerationReviewEvidence(t *testing.T) {
	mux, token := newParityHarness(t, false)
	const endpoint = "/v0.1/admin/sweep-findings"
	first := time.Now().UTC().Add(-time.Hour)
	evidence := malware.Finding{Reason: "malware", Server: "com.example/test", Version: "1", RegistryType: "npm", Package: "demo", PackageVersion: "2", OSV: []string{"MAL-2", "MAL-1"}}
	ingest := func(at time.Time) {
		r := sendJSON(t, mux, http.MethodPost, endpoint, token, map[string]any{"observedAt": at, "findings": []malware.Finding{evidence}})
		require.Equal(t, 204, r.Code, r.Body.String())
	}
	list := func() []database.SweepFinding {
		r := sendJSON(t, mux, http.MethodGet, endpoint, token, nil)
		require.Equal(t, 200, r.Code, r.Body.String())
		var p struct{ Findings []database.SweepFinding }
		require.NoError(t, json.Unmarshal(r.Body.Bytes(), &p))
		return p.Findings
	}
	require.Equal(t, 401, sendJSON(t, mux, http.MethodGet, endpoint, "invalid", nil).Code)
	ingest(first)
	require.Len(t, list(), 1)
	empty := sendJSON(t, mux, http.MethodPost, endpoint, token, map[string]any{"observedAt": first, "finalBatch": true, "findings": []malware.Finding{}})
	require.Equal(t, 204, empty.Code, empty.Body.String())
	require.Contains(t, sendJSON(t, mux, http.MethodGet, endpoint, token, nil).Body.String(), "importedThrough")
	decision := map[string]any{"revision": 1, "reason": "Verified the package advisory", "outcome": "actioned"}
	decide := func(want int) {
		r := sendJSON(t, mux, http.MethodPost, endpoint+"/1/review", token, decision)
		require.Equal(t, want, r.Code, r.Body.String())
	}
	decide(204)
	decide(409)
	evidence.OSV = []string{"MAL-1", "MAL-2"}
	ingest(first.Add(time.Minute))
	require.Empty(t, list())
	evidence.OSV = append(evidence.OSV, "MAL-3")
	ingest(first.Add(2 * time.Minute))
	require.EqualValues(t, 2, list()[0].Revision)
	decide(409)
	evidence.OSV = nil
	ingest(first)
	require.Len(t, list()[0].Evidence.OSV, 3)
	r := sendJSON(t, mux, http.MethodGet, "/v0/admin/moderation-history", token, nil)
	require.Equal(t, 200, r.Code, r.Body.String())
	require.Contains(t, r.Body.String(), "MAL-2")
	require.Contains(t, r.Body.String(), "Verified the package advisory")
	require.NotContains(t, r.Body.String(), "MAL-3")
}

func TestModerationPackageRemovalAndHistory(t *testing.T) {
	mux, token := newParityHarness(t, false)
	listing := apiv0.ServerJSON{Schema: model.CurrentSchemaURL, Name: "com.example/tools", Description: "Example listing", Version: "1.0.0",
		Packages: []model.Package{{RegistryType: "npm", Identifier: "example", Version: "2.0.0", Transport: model.Transport{Type: model.TransportTypeStdio}}},
		Remotes:  []model.Transport{{Type: model.TransportTypeStreamableHTTP, URL: "https://example.com/mcp"}}}
	call := func(method, path string, body any, want int) []byte {
		r := sendJSON(t, mux, method, path, token, body)
		require.Equal(t, want, r.Code, r.Body.String())
		return r.Body.Bytes()
	}
	call("POST", "/v0/publish", listing, 200)
	ref := map[string]string{"registryType": "npm", "identifier": "example", "version": "2.0.0"}
	body := map[string]any{"server": listing.Name, "version": listing.Version, "package": ref}
	const endpoint = "/v0.1/admin/package-removal"
	preview := func() string {
		var out struct {
			Revision  string
			Remaining apiv0.ServerJSON
		}
		require.NoError(t, json.Unmarshal(call("POST", endpoint, body, 200), &out))
		require.Len(t, out.Revision, 64)
		require.Empty(t, out.Remaining.Packages)
		require.Equal(t, listing.Remotes, out.Remaining.Remotes)
		return out.Revision
	}
	single := listing
	single.Version = "test-only-option"
	single.Remotes = nil
	call("POST", "/v0/publish", single, 200)
	body["version"] = single.Version
	call("POST", endpoint, body, 422)
	body["version"] = listing.Version
	old := preview()
	path := "/v0/servers/" + url.PathEscape(listing.Name)
	v := path + "/versions/" + listing.Version
	listing.Description = "A concurrent edit"
	call("PUT", v, listing, 200)
	body["revision"], body["reason"] = old, "Package was unpublished"
	call("POST", endpoint, body, 409)
	delete(body, "revision")
	body["revision"] = preview()
	call("POST", endpoint, body, 200)
	call("POST", endpoint, body, 409)
	require.NotContains(t, string(call("GET", v, nil, 200)), "\"packages\"")
	listing.Version = "1.1.0"
	call("POST", "/v0.1/publish", listing, 200)
	for range 2 {
		call("PATCH", path+"/status", map[string]string{"status": "deleted", "statusMessage": "Confirmed by moderator"}, 200)
	}
	call("PATCH", v+"/status", map[string]string{"status": "active"}, 200)
	for range 2 {
		call("PUT", "/v0/admin/namespace-blocks/com.example", nil, 204)
	}
	call("DELETE", "/v0/admin/namespace-blocks/com.example", nil, 204)
	var history struct {
		Entries           []database.ModerationEntry
		VersionsTakenDown int
	}
	require.NoError(t, json.Unmarshal(call("GET", "/v0/admin/moderation-history", nil, 200), &history))
	require.Equal(t, 3, history.VersionsTakenDown)
	actions := map[string]int{}
	for _, entry := range history.Entries {
		actions[entry.Action]++
		if entry.Action == "remove-package" {
			require.JSONEq(t, `{"registryType":"npm","identifier":"example","version":"2.0.0"}`, string(entry.Detail))
		}
	}
	require.Equal(t, map[string]int{"edit": 1, "remove-package": 1, "takedown": 3, "restore": 1, "block": 1, "unblock": 1}, actions)
}

func TestSweepDismissalRechecksSavedPreview(t *testing.T) {
	mux, token := newParityHarness(t, false)
	const endpoint = "/v0.1/admin/sweep-findings"
	const dismissal = endpoint + "/1/dismissal"
	f := malware.Finding{Reason: malware.ReasonNoFiles, Server: "com.example/stale", Version: "1.0", Package: "Example_Pkg", PackageVersion: "1.0", RegistryType: "pypi"}
	call := func(method, path string, body any, want int) []byte {
		t.Helper()
		r := sendJSON(t, mux, method, path, token, body)
		require.Equal(t, want, r.Code, r.Body.String())
		return r.Body.Bytes()
	}
	ingest := func(at time.Time) {
		call("POST", endpoint, map[string]any{"observedAt": at, "findings": []malware.Finding{f}}, 204)
	}
	now := time.Now().UTC().Add(-time.Hour)
	ingest(now)
	preview := func(rev int) database.DismissalPreview {
		var p database.DismissalPreview
		require.NoError(t, json.Unmarshal(call("POST", dismissal, map[string]any{"revision": rev}, 200), &p))
		require.Equal(t, f, p.Evidence)
		return p
	}
	apply := func(p database.DismissalPreview, want int) {
		call("POST", dismissal, map[string]any{"revision": p.Revision, "apply": p}, want)
	}
	gone := preview(1)
	require.NotEmpty(t, gone.Reason)
	s := apiv0.ServerJSON{Schema: model.CurrentSchemaURL, Name: f.Server, Version: f.Version, Description: "Example listing", Packages: []model.Package{{RegistryType: "pypi", Identifier: "example-pkg", Version: "1.0.0", Transport: model.Transport{Type: model.TransportTypeStdio}}}}
	call("POST", "/v0/publish", s, 200)
	apply(gone, 409)
	require.Empty(t, preview(1).Reason)
	path := "/v0/servers/" + url.PathEscape(f.Server) + "/versions/" + f.Version
	s.Packages[0].Version = "2.0.0"
	call("PUT", path, s, 200)
	replaced := preview(1)
	require.NotEmpty(t, replaced.Reason)
	apply(gone, 409)
	f.Note = "Changed evidence"
	ingest(now.Add(time.Minute))
	apply(replaced, 409)
	updated := preview(2)
	tampered := updated
	tampered.Evidence.Version = "other"
	apply(tampered, 409)
	before := call("GET", path, nil, 200)
	var prior struct{ Entries []database.ModerationEntry }
	require.NoError(t, json.Unmarshal(call("GET", "/v0.1/admin/moderation-history?findingId=1", nil, 200), &prior))
	require.Empty(t, prior.Entries)
	apply(updated, 200)
	apply(updated, 409)
	require.JSONEq(t, string(before), string(call("GET", path, nil, 200)))
	var history struct{ Entries []database.ModerationEntry }
	require.NoError(t, json.Unmarshal(call("GET", "/v0.1/admin/moderation-history?findingId=1", nil, 200), &history))
	require.Len(t, history.Entries, 1)
	require.Equal(t, updated.Reason, history.Entries[0].Reason)
	require.Contains(t, string(history.Entries[0].Detail), `"dismissed"`)
}
