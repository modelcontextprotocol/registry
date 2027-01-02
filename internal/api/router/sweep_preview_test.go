package router_test

import (
	"context"
	"encoding/json"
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

func TestSignedSweepReport(t *testing.T) {
	key := strings.Repeat("a", 32)
	mux, admin := parityWithSigningKey(t, false, key, "")
	server := httptest.NewServer(mux)
	defer server.Close()
	const preview = "/v0.1/admin/sweep-preview"
	const findings = "/v0.1/admin/sweep-findings"
	get := func(path string) string {
		t.Helper()
		r := sendJSON(t, mux, http.MethodGet, path, admin, nil)
		require.Equal(t, 200, r.Code, r.Body.String())
		return r.Body.String()
	}
	require.Equal(t, 404, sendJSON(t, mux, http.MethodGet, preview, admin, nil).Code)
	require.Equal(t, 401, sendJSON(t, mux, http.MethodGet, preview, key, nil).Code)
	listing := apiv0.ServerJSON{Schema: model.CurrentSchemaURL, Name: "com.example/test", Version: "1.0.0", Description: "Example listing", Packages: []model.Package{{RegistryType: "npm", Identifier: "demo", Version: "2.0.0", Transport: model.Transport{Type: model.TransportTypeStdio}}}}
	require.Equal(t, 200, sendJSON(t, mux, http.MethodPost, "/v0/publish", admin, listing).Code)
	f := malware.Finding{Reason: malware.ReasonMissingPackage, Server: listing.Name, Version: listing.Version, Status: "active", RegistryType: "npm", Package: "demo", PackageVersion: "2.0.0"}
	s := malware.Submission{ObservedAt: time.Now().UTC().Add(-time.Minute), CheckedPackages: true, Report: malware.Report{
		Registry: server.URL, Event: malware.ReportMarker, Complete: true, Versions: 1, Packages: 1, Missing: 1, ToReview: 1, Entries: []malware.Finding{f}}}
	ctx := context.Background()
	require.ErrorContains(t, s.Send(ctx, "wrong"), "401")
	s.Missing = 2
	require.ErrorContains(t, s.Send(ctx, key), "422")
	s.Missing = 1
	s.Truncated = true
	require.ErrorContains(t, s.Send(ctx, key), "422")
	s.Truncated = false
	s.ObservedAt = s.ObservedAt.Add(-time.Hour)
	require.ErrorContains(t, s.Send(ctx, key), "422")
	s.ObservedAt = s.ObservedAt.Add(time.Hour)
	require.NotContains(t, get(findings), listing.Name)
	require.NoError(t, s.Send(ctx, key))
	var plan database.SweepPreview
	require.NoError(t, json.Unmarshal([]byte(get(preview)), &plan))
	require.True(t, plan.CoverageComplete)
	require.NotNil(t, plan.Verification)
	require.True(t, plan.Verification.PreviewOnly)
	require.True(t, plan.ObservedAt.Equal(plan.Verification.ObservedAt))
	require.Equal(t, map[string]int{"wait": 1}, plan.Verification.Counts)
	require.False(t, plan.Verification.NeedsAttention)
	require.Len(t, plan.Decisions, 1)
	require.True(t, plan.Decisions[0].Observed)
	require.Equal(t, "wait", plan.Decisions[0].Recommendation)
	require.Contains(t, get(findings), listing.Name)
	require.NotContains(t, get(findings), "importedThrough")
	require.NoError(t, s.Send(ctx, key))
	require.NotContains(t, get(preview), "previousAt")
	require.Equal(t, 204, sendJSON(t, mux, http.MethodPost, findings+"/1/review", admin, map[string]any{"revision": 1, "outcome": "dismissed", "reason": "verified"}).Code)
	s.ObservedAt = s.ObservedAt.Add(time.Second)
	require.NoError(t, s.Send(ctx, key))
	require.NotContains(t, get(preview), listing.Name)
	require.NotContains(t, get(findings), listing.Name)
	require.Contains(t, get("/v0.1/servers/com.example%2Ftest/versions/1.0.0"), "demo")
	s.ObservedAt = s.ObservedAt.Add(time.Second)
	s.Entries[0].Package = "absent"
	require.NoError(t, s.Send(ctx, key))
	require.Contains(t, get(preview), "would-dismiss")
	var stale database.SweepPreview
	require.NoError(t, json.Unmarshal([]byte(get(preview)), &stale))
	require.Equal(t, 1, stale.Verification.Counts["would-dismiss"])
	require.Contains(t, get(findings), "absent")
	s.ObservedAt = s.ObservedAt.Add(time.Second)
	s.Entries = nil
	s.Missing = 0
	s.ToReview = 0
	s.Complete = false
	require.NoError(t, s.Send(ctx, key))
	require.Contains(t, get(preview), "incomplete coverage")
	var incomplete database.SweepPreview
	require.NoError(t, json.Unmarshal([]byte(get(preview)), &incomplete))
	require.True(t, incomplete.Verification.NeedsAttention)
	require.Contains(t, incomplete.Verification.Paused, "incomplete coverage")
	require.Contains(t, get(findings), "absent")
}

func TestSweepSubmissionDisabledByDefault(t *testing.T) {
	mux, _ := newParityHarness(t, false)
	server := httptest.NewServer(mux)
	defer server.Close()
	s := malware.Submission{Report: malware.Report{Registry: server.URL}}
	require.ErrorContains(t, s.Send(context.Background(), "unused"), "404")
}

func TestSignedCoverageStaysPrivateAndReadOnly(t *testing.T) {
	key := strings.Repeat("c", 32)
	mux, admin := parityWithSigningKey(t, false, key, "")
	srv := httptest.NewServer(mux)
	defer srv.Close()
	counts := map[string]*malware.Counts{}
	for _, kind := range []string{"npm", "nuget", "cargo", "pypi", "oci", "mcpb"} {
		counts[kind] = &malware.Counts{}
	}
	counts["oci"] = &malware.Counts{Total: 1, Verified: 1}
	counts["npm"] = &malware.Counts{Total: 1, Awaiting: 1, OSVChecked: 1}
	proof := strings.Repeat("b", 64)
	cache := &malware.ArtifactCache{Verified: map[string]int64{proof: time.Now().Unix()}, Priority: map[string]bool{}}
	s := malware.Submission{Cache: cache, ObservedAt: time.Now().UTC().Add(-time.Minute), CheckedPackages: true,
		Report:       malware.Report{Registry: srv.URL, Event: malware.ReportMarker, Complete: true, Versions: 2, Packages: 1},
		ImageDigests: map[string]string{"ghcr.io/test/image:stable": "sha256:" + strings.Repeat("a", 64)},
		Coverage:     &malware.Coverage{Ecosystems: counts, Issues: []malware.Observation{{Server: "io.example/demo", Version: "1.0", RegistryType: "npm", Identifier: "demo", Pin: "1.0.0", Reason: "missing-release", Recommendation: "wait"}}}}
	const base = "/v0.1/admin/"
	require.NoError(t, s.Send(t.Context(), key))
	require.NoError(t, s.Send(t.Context(), key))
	require.Equal(t, http.StatusUnauthorized, sendJSON(t, mux, http.MethodGet, base+"sweep-preview", key, nil).Code)
	for _, path := range []string{"sweep-preview", "automation-runs?limit=1"} {
		res := sendJSON(t, mux, http.MethodGet, base+path, admin, nil)
		require.Equal(t, http.StatusOK, res.Code)
		body := res.Body.String()
		require.Contains(t, body, "missing-release")
		require.Contains(t, body, `"previewOnly":true`)
		require.Contains(t, body, `"applied":0`)
		require.NotContains(t, body, proof)
		require.NotContains(t, body, "imageDigests")
		require.NotContains(t, body, "ghcr.io/test/image")
	}
	require.NotContains(t, sendJSON(t, mux, http.MethodGet, base+"sweep-findings", admin, nil).Body.String(), "io.example/demo")
	for _, tc := range []struct {
		age    time.Duration
		secret string
		status int
	}{
		{time.Hour, key, http.StatusUnauthorized}, {0, "wrong-key", http.StatusUnauthorized}, {0, key, http.StatusOK},
	} {
		stamp := time.Now().UTC().Add(-tc.age).Format(time.RFC3339Nano)
		req := httptest.NewRequest(http.MethodGet, base+"sweep-cache", nil)
		req.Header.Set("X-Sweep-At", stamp)
		req.Header.Set(malware.SweepSignatureHeader, malware.CacheSignature(tc.secret, stamp, nil))
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		require.Equal(t, tc.status, res.Code)
		if res.Code == http.StatusOK {
			require.Contains(t, res.Body.String(), proof)
			require.NotContains(t, res.Body.String(), "io.example/demo")
			require.Equal(t, malware.CacheSignature(key, stamp, cache), res.Header().Get(malware.SweepSignatureHeader))
		}
	}
}

func TestSignedBudgetOnlyAuthorizesOneJob(t *testing.T) {
	key := strings.Repeat("x", 32)
	mux, _ := parityWithSigningKey(t, false, key, "")
	post := func(b malware.BudgetRequest, secret string, want int) {
		t.Helper()
		data, err := json.Marshal(b)
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/v0.1/admin/sweep-budget", strings.NewReader(string(data)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(malware.SweepSignatureHeader, malware.BudgetSignature(secret, data, nil))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		require.Equal(t, want, rec.Code, rec.Body.String())
		if want == 200 {
			var grant malware.BudgetGrant
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &grant))
			require.Equal(t, malware.BudgetSignature(key, data, &grant), rec.Header().Get(malware.SweepSignatureHeader))
			require.Equal(t, "private, no-store", rec.Header().Get("Cache-Control"))
		}
	}
	b := malware.BudgetRequest{ID: strings.Repeat("a", 64), At: time.Now().UTC().Add(-time.Hour)}
	post(b, key, 422)
	b.At = time.Now().UTC()
	post(b, "other", 401)
	post(b, key, 200)
	post(b, key, 409)
	b.Finish = true
	b.Cooldowns = map[string]int64{"unrecognized": time.Now().Unix()}
	post(b, key, 422)
	b.Cooldowns = map[string]int64{"pypi": time.Now().Add(time.Hour).Unix()}
	post(b, key, 200)
	post(b, key, 409)
}
