package v0

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/malware"
	"github.com/modelcontextprotocol/registry/internal/service"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/require"
)

// Offline fixtures based on the 22 admin actions after sweep 37. The old
// report did not collect sibling proofs. Reconstruct two complete passes
// with the reviewed manifest outcomes rather than upgrading old evidence.
type replayImages map[string]bool

func (images replayImages) RoundTrip(r *http.Request) (*http.Response, error) {
	resp := &http.Response{Request: r, StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody}
	if r.URL.Host == "auth.docker.io" || r.URL.Path == "/token" {
		resp.Body = io.NopCloser(strings.NewReader(`{"token":"fixture"}`))
		return resp, nil
	}
	if r.Header.Get("Authorization") != "Bearer fixture" {
		return nil, fmt.Errorf("anonymous grant missing")
	}
	path := strings.TrimPrefix(r.URL.Path, "/v2/")
	repo, ref, _ := strings.Cut(path, "/manifests/")
	host := strings.ReplaceAll(r.URL.Host, "registry-1.docker.io", "docker.io")
	if strings.HasPrefix(ref, "sha256:") {
		resp.StatusCode = 404
		return resp, nil
	}
	available, ok := images[host+"/"+repo+":"+ref]
	if !ok {
		return nil, fmt.Errorf("unexpected image %q", path)
	}
	if available {
		resp.Header.Set("Docker-Content-Digest", "sha256:"+strings.Repeat("a", 64))
	} else {
		resp.StatusCode = 404
		resp.Body = io.NopCloser(strings.NewReader(`{"errors":[{"code":"MANIFEST_UNKNOWN"}]}`))
	}
	return resp, nil
}

func TestImagePreviewReplay(t *testing.T) {
	ctx := t.Context()
	db := database.NewTestDB(t).(*database.PostgreSQL)
	cfg := &config.Config{SweepMaxHolds: 20, SweepMaxEdits: 100}
	registry := service.NewRegistryService(db, cfg)
	for i, rule := range []string{database.RuleBroken, database.RuleRemove, database.RuleDismiss, database.RuleMalware} {
		_, err := db.SetAutomationRule(ctx, int64(i+1), rule, true, "local", "isolation test")
		require.NoError(t, err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	images, listings, files, expected := replayInventory(t, db, now)
	const key = "local-replay"
	submitted := make(chan malware.Submission, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v0/servers":
			_ = json.NewEncoder(w).Encode(map[string]any{"servers": listings, "metadata": map[string]string{}})
		case "/v1/querybatch":
			fmt.Fprint(w, `{"results":[{},{},{},{},{},{},{},{}]}`)
		case "/simple/" + replayPython + "/":
			_ = json.NewEncoder(w).Encode(map[string]any{"name": replayPython, "files": files})
		case "/v0.1/admin/sweep-reports":
			b, _ := io.ReadAll(r.Body)
			var s malware.Submission
			if r.Header.Get(malware.SweepSignatureHeader) != malware.SignSubmission(key, b) || json.Unmarshal(b, &s) != nil || !s.Valid(time.Now()) {
				t.Error("invalid signed submission")
			}
			submitted <- s
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected local request %s", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	sweep := malware.SweepConfig{RegistryURL: srv.URL, OSV: malware.NewClient(srv.URL, 2*time.Second, 0), SigningKey: key, CheckPackagesExist: true, CoveragePreview: true, ArtifactTransport: images, PackageRegistryURLs: map[string]string{"pypi": srv.URL},
		Limits: `{"requestsPerSecond":{"docker":100,"ghcr":100}}`,
		ProbeWebsite: func(_ context.Context, raw string) malware.WebsiteResult {
			switch raw {
			case "https://raw.githubusercontent.com/shukoilab/web-research-mcp/HEAD/README.md":
				return malware.WebsiteResult{Check: malware.WebsiteNotFound, Status: 404}
			case "https://rstream.io":
				return malware.WebsiteResult{Check: malware.WebsiteNoHints, Status: 200}
			default:
				t.Errorf("unexpected website %s", raw)
				return malware.WebsiteResult{}
			}
		}}
	var plan *database.SweepPreview
	for pass := range 2 {
		_, err := malware.Sweep(ctx, sweep, io.Discard)
		require.NoError(t, err)
		var s malware.Submission
		select {
		case s = <-submitted:
		default:
			t.Fatal("no signed report delivered")
		}
		s.ObservedAt = now.Add(time.Duration(pass-1) * 8 * time.Hour)
		require.Len(t, s.Coverage.Issues, 22)
		require.NoError(t, db.RecordSweep(ctx, s))
		require.NoError(t, verifySweep(ctx, db, registry, cfg, s.ObservedAt))
		plan, err = db.LatestSweepPreview(ctx)
		require.NoError(t, err)
		require.Empty(t, plan.Decisions)
		require.Empty(t, plan.Verification.Decisions)
		require.Zero(t, plan.Verification.Applied)
		if pass == 0 {
			require.Empty(t, plan.Verification.CoverageChecks)
		}
	}
	checkImageReplay(t, plan, expected)
	history, err := db.ModerationHistory(ctx, 0, 0, 100)
	require.NoError(t, err)
	for _, h := range history {
		require.NotContains(t, []string{"takedown", "edit", "remove-package"}, h.Action)
	}
	replayManualCleanup(t, db, registry, plan)
}

// Reapply the reviewed outcomes only to the disposable test database.
// This includes seven cases that still require human judgment.
func replayManualCleanup(t *testing.T, db *database.PostgreSQL, registry service.RegistryService, plan *database.SweepPreview) {
	t.Helper()
	ctx := t.Context()
	for _, o := range plan.Coverage.Issues {
		entry, err := registry.GetServerByNameAndVersion(ctx, o.Server, o.Version, false)
		require.NoError(t, err)
		require.False(t, entry.Meta.Official.IsLatest)
		op := database.ModerationAction{Actor: "local", Reason: "reviewed fixture"}
		if len(entry.Server.Packages) > 1 || entry.Server.WebsiteURL == "https://rstream.io" {
			op.Action = "edit"
			edited := entry.Server
			edited.Packages = edited.Packages[1:]
			if len(edited.Packages) == 0 {
				edited.WebsiteURL = "https://github.com/rstreamlabs/rstream-go/blob/58f6a5be46e157b8409227774fbabac77b37bc14/docs/009-mcp.md#local-setup"
				edited.Description = "Run go install github.com/rstreamlabs/rstream-go/cmd/rstream@v1.27.1 then rstream mcp serve."
			}
			_, err = registry.UpdateServer(database.WithModeration(ctx, op), entry, &edited, nil)
		} else {
			op.Action = "status"
			_, err = registry.UpdateServerStatus(database.WithModeration(ctx, op), o.Server, o.Version, &service.StatusChangeRequest{Moderator: true, NewStatus: model.StatusDeleted})
		}
		require.NoError(t, err)
	}
	updates, err := db.CoverageUpdates(ctx, plan)
	require.NoError(t, err)
	counts := map[string]int{}
	for _, u := range updates {
		require.Positive(t, u.HistoryID)
		counts[u.State]++
	}
	require.Equal(t, map[string]int{"held": 13, "reference-removed": 9}, counts)
	t.Logf("Reconciled manual actions %v", counts)
	// A later restore supersedes the original hold even though its history remains.
	for _, u := range updates {
		if u.State != "held" {
			continue
		}
		o := plan.Coverage.Issues[u.Issue]
		op := database.ModerationAction{Actor: "local", Action: "status", Reason: "restore fixture"}
		_, err = registry.UpdateServerStatus(database.WithModeration(ctx, op), o.Server, o.Version, &service.StatusChangeRequest{Moderator: true, NewStatus: model.StatusActive})
		require.NoError(t, err)
		fresh, err := db.CoverageUpdates(ctx, plan)
		require.NoError(t, err)
		require.Equal(t, "changed", fresh[u.Issue].State)
		require.Equal(t, "restore", fresh[u.Issue].Action)
		break
	}
}

func checkImageReplay(t *testing.T, plan *database.SweepPreview, expected map[[2]string]string) {
	t.Helper()
	require.Empty(t, plan.Verification.Paused)
	require.Len(t, plan.Verification.CoverageChecks, 22)
	counts := map[string]int{}
	for _, check := range plan.Verification.CoverageChecks {
		o := plan.Coverage.Issues[check.Issue]
		k := [2]string{o.Server, o.Version}
		require.Equal(t, expected[k], check.Recommendation, "%v: %s", k, check.Reason)
		require.NotEmpty(t, o.ImageControl)
		require.Equal(t, []int{check.Issue}, check.ImageIssues)
		if check.Recommendation == previewEdit {
			require.Equal(t, []int{1}, check.VerifiedPackages)
		}
		if check.Recommendation == previewReview {
			require.Equal(t, o.WebsiteCheck.ReviewReason(), check.Reason)
			require.Contains(t, []malware.WebsiteCheck{malware.WebsiteNotFound, malware.WebsiteNoHints}, o.WebsiteCheck)
		}
		counts[check.Recommendation]++
		t.Log(o.Server, o.Version, check.Recommendation, check.Reason)
		delete(expected, k)
	}
	require.Empty(t, expected)
	require.Equal(t, map[string]int{previewHold: 7, previewEdit: 8, previewReview: 7}, counts)
}

const replayPython = "mcp-snowflake-server-nsp"

func replayInventory(t *testing.T, db *database.PostgreSQL, now time.Time) (replayImages, []*apiv0.ServerResponse, []map[string]string, map[[2]string]string) {
	t.Helper()
	ctx := t.Context()
	updated := now.Add(-48 * time.Hour)
	images := replayImages{}
	var listings []*apiv0.ServerResponse
	var files []map[string]string
	expected := map[[2]string]string{}
	for _, g := range []struct{ name, repo, control, versions, website, want string }{
		{"olk/architecture-pattern-mcp", "docker.io/olkowa/architecture-pattern-mcp", "1.2.0", "1.1.2 1.1.3 1.1.4 1.1.5", "", previewHold},
		{"olk/design-pattern-mcp", "docker.io/olkowa/design-pattern-mcp", "1.2.0", "1.0.0 1.0.1", "", previewHold},
		{"HrRodan/agent-workspace-mcp", "ghcr.io/hrrodan/agent-workspace-mcp", "1.4.144", "1.2.70", "", previewHold},
		{"shukoilab/web-research-mcp", "ghcr.io/shukoilab/web-research-mcp", "2.4.3", "2.0.1 2.0.2 2.1.0 2.1.1 2.2.0 2.3.0", "https://github.com/shukoilab/web-research-mcp#readme", previewReview},
		{"nsphung/mcp-snowflake-server", "docker.io/nsphung/mcp-snowflake-server-nsp", "0.18.0", "0.11.0 0.11.3 0.12.0 0.13.0 0.14.0 0.14.3 0.14.4 0.14.5", "", previewEdit},
		{"rstreamlabs/rstream", "docker.io/rstream/rstream", "1.40.1", "1.27.1", "https://rstream.io", previewReview},
	} {
		for _, version := range strings.Fields(g.versions + " " + g.control) {
			tag := version
			if tag == "1.1.4" || tag == "1.1.5" {
				tag = "1.1.3"
			}
			ref := g.repo + ":" + tag
			latest := version == g.control
			images[ref] = latest
			stdio := model.Transport{Type: model.TransportTypeStdio}
			s := apiv0.ServerJSON{Name: "io.github." + g.name, Version: version, Schema: model.CurrentSchemaURL, Description: "Offline installation replay", WebsiteURL: g.website,
				Packages: []model.Package{{RegistryType: "oci", Identifier: ref, Transport: stdio}}}
			if !latest {
				expected[[2]string{s.Name, version}] = g.want
				if g.want == previewEdit {
					s.Packages = append(s.Packages, model.Package{RegistryType: "pypi", Identifier: replayPython, Version: version, Transport: stdio})
					files = append(files, map[string]string{"filename": "mcp_snowflake_server_nsp-" + version + "-py3-none-any.whl"})
				}
			}
			entry, err := db.CreateServer(ctx, nil, &s, &apiv0.RegistryExtensions{Status: model.StatusActive, IsLatest: latest, PublishedAt: updated, UpdatedAt: updated, StatusChangedAt: updated})
			require.NoError(t, err)
			listings = append(listings, entry)
		}
	}
	return images, listings, files, expected
}

func TestImagePreviewProtectsLatestAndAmbiguousOptions(t *testing.T) {
	now := time.Now().UTC()
	const ref = "ghcr.io/acme/app:1"
	entry := &apiv0.ServerResponse{
		Server: apiv0.ServerJSON{Name: "org.example/app", Version: "1", Packages: []model.Package{{RegistryType: "oci", Identifier: ref}}},
		Meta:   apiv0.ResponseMeta{Official: &apiv0.RegistryExtensions{Status: model.StatusActive, UpdatedAt: now, IsLatest: true}},
	}
	o := malware.Observation{Server: entry.Server.Name, Version: "1", RegistryType: "oci", Identifier: ref, OnlyOption: true, UpdatedAt: now,
		ImageControl: "ghcr.io/acme/app:2", Reason: malware.ReasonMissingRelease, Recommendation: "review-alternatives"}
	plan := &database.SweepPreview{Coverage: &malware.Coverage{Issues: []malware.Observation{o}}, ObservedAt: now}
	v := sweepVerifier{cfg: &config.Config{}, listings: verificationFixture{entry}}
	check := func() string { return v.checkCoverage(t.Context(), plan, nil)[0].Recommendation }
	require.Equal(t, previewReview, check())
	entry.Meta.Official.IsLatest = false
	require.Equal(t, previewHold, check())
	entry.Server.WebsiteURL = "https://example.org/setup"
	for _, site := range []malware.WebsiteCheck{malware.WebsiteUnchecked, malware.WebsiteUnavailable, malware.WebsiteAuth, malware.WebsiteNotFound, malware.WebsiteSetup} {
		plan.Coverage.Issues[0].WebsiteCheck = site
		require.Equal(t, previewReview, check())
	}
	entry.Server.WebsiteURL = ""
	entry.Server.Packages = append(entry.Server.Packages, model.Package{RegistryType: "pypi", Identifier: "app", Version: "1.0"})
	require.Equal(t, previewReview, check())
	entry.Meta.Official.UpdatedAt = now.Add(time.Hour)
	require.Empty(t, v.checkCoverage(t.Context(), plan, nil))
}
