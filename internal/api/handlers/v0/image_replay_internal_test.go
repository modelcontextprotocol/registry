package v0

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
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
	switch r.URL.Path {
	case "/is-number/7.0.0":
		resp.Body = io.NopCloser(strings.NewReader(`{"name":"is-number","version":"7.0.0","dist":{"tarball":"https://registry.npmjs.org/is-number/-/is-number-7.0.0.tgz"}}`))
		return resp, nil
	case "/-/package/is-number/dist-tags":
		resp.Body = io.NopCloser(strings.NewReader(`{"latest":"7.0.0"}`))
		return resp, nil
	case "/pypi/six/1.16.0/json":
		resp.Body = io.NopCloser(strings.NewReader(`{"info":{"name":"six","version":"1.16.0"},"urls":[{"url":"https://files.pythonhosted.org/example"}]}`))
		return resp, nil
	case "/simple/six/":
		resp.Body = io.NopCloser(strings.NewReader(`{"name":"six","files":[{"filename":"six-1.16.0.tar.gz"}]}`))
		return resp, nil
	}
	if r.URL.Host == "gitlab.com" {
		if strings.Contains(r.URL.Path, "/missing/") {
			resp.StatusCode = http.StatusNotFound
		} else {
			resp.ContentLength = 2
			resp.Body = io.NopCloser(strings.NewReader("ok"))
		}
		return resp, nil
	}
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
	if path, list := strings.CutSuffix(path, "/tags/list"); list {
		var tags []string
		for image, live := range images {
			if tag, match := strings.CutPrefix(image, host+"/"+path+":"); match && live {
				tags = append(tags, tag)
			}
		}
		body, _ := json.Marshal(map[string]any{"name": path, "tags": tags})
		resp.Body = io.NopCloser(strings.NewReader(string(body)))
		return resp, nil
	}
	if strings.HasPrefix(ref, "sha256:") {
		resp.StatusCode = 404
		return resp, nil
	}
	if strings.HasPrefix(repo, "fixture/") || repo == "library/busybox" || repo == "modelcontextprotocol/registry" {
		resp.Header.Set("Docker-Content-Digest", "sha256:"+strings.Repeat("a", 64))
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
	db := database.NewTestDB(t).(*database.PostgreSQL)
	now := time.Now().UTC().Truncate(time.Microsecond)
	images, listings, files, expected := replayInventory(t, db, now)
	plan, registry := runImageReplay(t, db, images, listings, files, replayConfig{count: len(expected), limits: `{"requestsPerSecond":{"docker":100,"ghcr":100}}`})
	checkImageReplay(t, plan, expected)
	replayManualCleanup(t, db, registry, plan)
}

func TestImageRemovalWithVerifiedBundles(t *testing.T) {
	db := database.NewTestDB(t).(*database.PostgreSQL)
	updated := time.Now().UTC().Truncate(time.Microsecond).Add(-48 * time.Hour)
	const repo = "docker.io/acme/app:"
	images := replayImages{repo + "1.0": false, repo + "2.0": true}
	stdio := model.Transport{Type: model.TransportTypeStdio}
	bundle := model.Package{RegistryType: "mcpb", Identifier: "https://gitlab.com/fixture/app/-/releases/v1/downloads/app.mcpb",
		FileSHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("ok"))), Transport: stdio}
	var listings []*apiv0.ServerResponse
	for _, name := range []string{"org.example/bundle", "org.example/mixed"} {
		s := apiv0.ServerJSON{Name: name, Version: "0.10.0", Description: "Offline image verification", Schema: model.CurrentSchemaURL,
			Packages: []model.Package{{RegistryType: "oci", Identifier: repo + "1.0", Transport: stdio}, bundle}}
		if name == "org.example/mixed" {
			s.Packages = append(s.Packages, model.Package{RegistryType: "pypi", Identifier: replayPython, Version: s.Version, Transport: stdio})
		}
		entry, err := db.CreateServer(t.Context(), nil, &s, &apiv0.RegistryExtensions{Status: model.StatusActive, IsLatest: true, PublishedAt: updated, UpdatedAt: updated, StatusChangedAt: updated})
		require.NoError(t, err)
		listings = append(listings, entry)
	}
	files := []map[string]string{{"filename": "mcp_snowflake_server_nsp-0.10.0-py3-none-any.whl"}}
	plan, _ := runImageReplay(t, db, images, listings, files, replayConfig{count: 2, rules: []string{database.RuleImageRemove}})
	require.Len(t, plan.Verification.CoverageChecks, 2)
	for _, check := range plan.Verification.CoverageChecks {
		o := plan.Coverage.Issues[check.Issue]
		live, err := db.GetServerByNameAndVersion(t.Context(), nil, o.Server, o.Version, false)
		require.NoError(t, err)
		if o.Server == "org.example/bundle" {
			require.Equal(t, []int{1}, check.VerifiedPackages)
			require.Equal(t, previewReview, check.Recommendation)
			require.Contains(t, check.Reason, "MCPB")
			require.Zero(t, check.ActionID)
			require.Equal(t, listings[0].Server, live.Server)
		} else {
			require.Equal(t, []int{1, 2}, check.VerifiedPackages)
			require.Equal(t, previewEdit, check.Recommendation)
			require.Positive(t, check.ActionID)
			require.Equal(t, listings[1].Server.Packages[1:], live.Server.Packages)
		}
	}
	require.Equal(t, 1, plan.Verification.Applied)
}

func imageReplayServer(t *testing.T, db *database.PostgreSQL, page http.HandlerFunc, files []map[string]string, key string, submitted chan<- malware.Submission) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v0/servers":
			page(w, r)
		case "/v1/querybatch":
			var batch struct{ Queries []json.RawMessage }
			_ = json.NewDecoder(r.Body).Decode(&batch)
			_ = json.NewEncoder(w).Encode(map[string]any{"results": make([]struct{}, len(batch.Queries))})
		case "/v0.1/admin/sweep-budget":
			body, _ := io.ReadAll(r.Body)
			var b malware.BudgetRequest
			if json.Unmarshal(body, &b) != nil || !b.Valid(time.Now()) || r.Header.Get(malware.SweepSignatureHeader) != malware.BudgetSignature(key, body, nil) || len(b.Cooldowns) != 0 {
				t.Error("bad request or unexpected provider cooldown")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			grant := &malware.BudgetGrant{}
			w.Header().Set(malware.SweepSignatureHeader, malware.BudgetSignature(key, body, grant))
			_ = json.NewEncoder(w).Encode(grant)
		case "/v0.1/admin/sweep-cache":
			cache, err := db.SweepCache(r.Context())
			stamp := r.Header.Get("X-Sweep-At")
			if err != nil || r.Header.Get(malware.SweepSignatureHeader) != malware.CacheSignature(key, stamp, nil) {
				t.Error("invalid cache request", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set(malware.SweepSignatureHeader, malware.CacheSignature(key, stamp, cache))
			_ = json.NewEncoder(w).Encode(cache)
		case "/@neverinfamous/postgres-mcp", "/@oleksandrkucherenko/mcp-obsidian":
			version := "1.0.2"
			if strings.Contains(r.URL.Path, "obsidian") {
				version = "1.3.3"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name": r.URL.Path[1:], "dist-tags": map[string]string{"latest": version},
				"versions": map[string]any{version: map[string]any{"version": version, "dist": map[string]string{"tarball": "https://example.org/a"}}},
			})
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
}

type replayConfig struct {
	rules  []string
	count  int
	scale  bool
	limits string
}

func runImageReplay(t *testing.T, db *database.PostgreSQL, images replayImages, listings []*apiv0.ServerResponse, files []map[string]string, replay replayConfig) (*database.SweepPreview, service.RegistryService) {
	t.Helper()
	ctx := t.Context()
	cfg := &config.Config{SweepMaxHolds: 20, SweepMaxEdits: 100}
	registry := service.NewRegistryService(db, cfg)
	baseRules := []string{database.RuleBroken, database.RuleRemove, database.RuleDismiss, database.RuleMalware}
	for i, rule := range append(baseRules, replay.rules...) {
		_, err := db.SetAutomationRule(ctx, int64(i+1), rule, true, "local", "isolation test")
		require.NoError(t, err)
	}
	const key = "local-replay-fixture-signing-key-only"
	submitted := make(chan malware.Submission, 1)
	page := func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"servers": listings, "metadata": map[string]string{}})
	}
	if replay.scale {
		page = productionReplayPages(listings)
		// Only the in-memory provider transport uses accelerated pacing.
		replay.limits = `{"requestsPerSecond":{"docker":100,"ghcr":100,"gitlab":100}}`
	}
	srv := imageReplayServer(t, db, page, files, key, submitted)
	defer srv.Close()
	sweep := malware.SweepConfig{RegistryURL: srv.URL, OSV: malware.NewClient(srv.URL, 2*time.Second, 0), SigningKey: key, CheckPackagesExist: true, CoveragePreview: true, ArtifactTransport: images, PackageRegistryURLs: map[string]string{"pypi": srv.URL, "npm": srv.URL},
		Limits: replay.limits,
		ProbeWebsite: func(_ context.Context, raw string) malware.WebsiteResult {
			switch raw {
			case "https://raw.githubusercontent.com/shukoilab/web-research-mcp/HEAD/README.md":
				return malware.WebsiteResult{Check: malware.WebsiteNotFound, Status: 404}
			case "https://rstream.io", "https://schemacrawler.github.io", "https://raw.githubusercontent.com/OleksandrKucherenko/mcp-obsidian-via-rest/HEAD/README.md":
				return malware.WebsiteResult{Check: malware.WebsiteNoHints, Status: 200}
			default:
				t.Errorf("unexpected website %s", raw)
				return malware.WebsiteResult{}
			}
		}}
	now := time.Now().UTC().Truncate(time.Microsecond)
	var plan *database.SweepPreview
	for pass := range 2 {
		_, err := malware.ScheduledSweep(ctx, sweep, io.Discard)
		require.NoError(t, err)
		var s malware.Submission
		select {
		case s = <-submitted:
		default:
			t.Fatal("no signed report delivered")
		}
		require.NotNil(t, s.Safety)
		require.Empty(t, s.Safety.Blocked)
		s.ObservedAt = now.Add(time.Duration(pass-1) * 8 * time.Hour)
		if replay.scale {
			checkReplayScale(t, s)
		} else {
			require.Len(t, s.Coverage.Issues, replay.count)
		}
		require.Empty(t, s.Entries)
		require.NoError(t, db.RecordSweep(ctx, s))
		require.NoError(t, verifySweep(ctx, db, registry, cfg, s))
		plan, err = db.LatestSweepPreview(ctx)
		require.NoError(t, err)
		require.Empty(t, plan.Decisions)
		require.Empty(t, plan.Verification.Decisions)
		if pass == 0 || len(replay.rules) == 0 {
			require.Zero(t, plan.Verification.Applied)
		}
		if pass == 0 {
			require.Empty(t, plan.Verification.CoverageChecks)
		}
	}
	if len(replay.rules) > 0 {
		return plan, registry
	}
	history, err := db.ModerationHistory(ctx, 0, 0, 100)
	require.NoError(t, err)
	for _, h := range history {
		require.NotContains(t, []string{"takedown", "edit", "remove-package"}, h.Action)
	}
	return plan, registry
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

// Recreate the six missing tags from sweep 39 with no sampled siblings.
// Only the registry's public tags page and a live HEAD can supply controls.
func TestImageUpstreamReplay(t *testing.T) {
	replaySixImages(t, false)
}

func TestImageProductionScaleReplay(t *testing.T) {
	if os.Getenv("REGISTRY_SCALE_REPLAY") != "1" {
		t.Skip("set REGISTRY_SCALE_REPLAY=1 to run the full offline inventory")
	}
	replaySixImages(t, true)
}

func replaySixImages(t *testing.T, scale bool) {
	t.Helper()
	db := database.NewTestDB(t).(*database.PostgreSQL)
	now := time.Now().UTC().Truncate(time.Microsecond)
	updated := now.Add(-48 * time.Hour)
	if scale {
		updated = now.Add(-18 * time.Hour)
	}
	images := replayImages{}
	var listings []*apiv0.ServerResponse
	expected := map[string]string{}
	for _, g := range []struct {
		name, version, id, control, website, alternative string
		latest                                           bool
	}{
		{"nsphung/mcp-snowflake-server", "0.10.0", "docker.io/nsphung/mcp-snowflake-server-nsp:0.10.0", "0.18.0", "", replayPython, false},
		{"rstreamlabs/rstream", "1.27.3", "docker.io/rstream/rstream:1.27.3", "1.40.1", "https://rstream.io", "", false},
		{"schemacrawler/schemacrawler-ai", "v17.1.7-1", "docker.io/schemacrawler/schemacrawler-ai:v17.1.7-1", "18.1.0-1", "https://schemacrawler.github.io", "", false},
		{"neverinfamous/memory-journal-mcp", "1.1.3", "docker.io/writenotenow/memory-journal-mcp:v1.1.3", "v9.1.0", "", "", true},
		{"neverinfamous/postgres-mcp", "1.0.2", "docker.io/writenotenow/postgres-mcp:v1.0.2", "v3.1.0", "", "@neverinfamous/postgres-mcp", true},
		{"OleksandrKucherenko/mcp-obsidian-via-rest", "1.3.3", "ghcr.io/oleksandrkucherenko/obsidian-mcp:1.3.3", "1.3.4", "https://github.com/OleksandrKucherenko/mcp-obsidian-via-rest#readme", "@oleksandrkucherenko/mcp-obsidian", true},
	} {
		repo, _, _ := strings.Cut(g.id, ":")
		images[g.id], images[repo+":"+g.control] = false, true
		stdio := model.Transport{Type: model.TransportTypeStdio}
		s := apiv0.ServerJSON{Name: "io.github." + g.name, Version: g.version, Description: "Offline image verification", Schema: model.CurrentSchemaURL, WebsiteURL: g.website}
		expected[g.id] = previewReview
		if g.alternative != "" {
			kind := "npm"
			if g.alternative == replayPython {
				kind = "pypi"
			}
			s.Packages = append(s.Packages, model.Package{RegistryType: kind, Identifier: g.alternative, Version: g.version, Transport: stdio})
			expected[g.id] = previewEdit
		}
		if strings.HasPrefix(g.id, "ghcr.io/") {
			s.Packages = append(s.Packages, s.Packages[0])
		}
		s.Packages = append(s.Packages, model.Package{RegistryType: "oci", Identifier: g.id, Transport: stdio})
		if strings.HasPrefix(g.id, "ghcr.io/") {
			alt := strings.Replace(g.id, "ghcr.io/", "docker.io/", 1)
			images[alt] = true
			s.Packages = append(s.Packages, model.Package{RegistryType: "oci", Identifier: alt, Transport: stdio})
		}
		entry, err := db.CreateServer(t.Context(), nil, &s, &apiv0.RegistryExtensions{Status: model.StatusActive, IsLatest: g.latest, PublishedAt: updated, UpdatedAt: updated, StatusChangedAt: updated})
		require.NoError(t, err)
		listings = append(listings, entry)
	}
	files := []map[string]string{{"filename": "mcp_snowflake_server_nsp-0.10.0-py3-none-any.whl"}}
	plan, _ := runImageReplay(t, db, images, listings, files, replayConfig{count: len(expected), scale: scale, rules: []string{database.RuleImageRemove}})
	require.Empty(t, plan.Verification.Paused)
	if scale {
		require.Equal(t, 117, plan.Coverage.Ecosystems["npm"].Confirmed)
	}
	require.Equal(t, 6, plan.Coverage.Ecosystems["oci"].Confirmed)
	require.Equal(t, 3, plan.Verification.Applied)
	require.Len(t, plan.Verification.CoverageChecks, 6)
	for _, check := range plan.Verification.CoverageChecks {
		o := plan.Coverage.Issues[check.Issue]
		t.Log(o.Identifier, o.ImageControl, check.Recommendation, check.Reason)
		require.NotEmpty(t, o.ImageControlDigest)
		require.Equal(t, []int{check.Issue}, check.ImageIssues)
		require.Equal(t, expected[o.Identifier], check.Recommendation)
		if check.Recommendation == previewEdit {
			require.Positive(t, check.ActionID)
			require.Equal(t, database.RuleImageRemove, check.Rule)
			updated, err := db.GetServerByNameAndVersion(t.Context(), nil, o.Server, o.Version, false)
			require.NoError(t, err)
			require.Equal(t, model.StatusActive, updated.Meta.Official.Status)
			if strings.HasPrefix(o.Identifier, "ghcr.io/") {
				require.Len(t, updated.Server.Packages, 3)
				require.Equal(t, "docker.io/oleksandrkucherenko/obsidian-mcp:1.3.3", updated.Server.Packages[2].Identifier)
				require.True(t, updated.Meta.Official.IsLatest)
			}
			require.Contains(t, check.VerifiedPackages, 0)
		}
		delete(expected, o.Identifier)
	}
	require.Empty(t, expected)
}

// Exercise the same signed evidence as the preview replay with only the
// two new switches changed. Check undo against the exact saved listings.
func TestImageEnforcementReplay(t *testing.T) {
	ctx := t.Context()
	db := database.NewTestDB(t).(*database.PostgreSQL)
	images, listings, files, expected := replayInventory(t, db, time.Now().UTC().Truncate(time.Microsecond))
	plan, _ := runImageReplay(t, db, images, listings, files, replayConfig{count: len(expected), limits: `{"requestsPerSecond":{"docker":100,"ghcr":100}}`, rules: []string{database.RuleImageHold, database.RuleImageRemove}})
	checkImageReplay(t, plan, expected)
	v := plan.Verification
	require.Equal(t, 15, v.Applied)
	require.False(t, v.PreviewOnly)
	require.NoError(t, db.SaveSweepVerification(ctx, v, service.LatestVersion))
	history, err := db.ModerationHistory(ctx, 0, 0, 100)
	require.NoError(t, err)
	counts := map[string]int{}
	for _, h := range history {
		counts[h.Action]++
	}
	require.Equal(t, 7, counts["takedown"])
	require.Equal(t, 8, counts["remove-package"])
	for _, check := range v.CoverageChecks {
		o := plan.Coverage.Issues[check.Issue]
		live, err := db.GetServerByNameAndVersion(ctx, nil, o.Server, o.Version, false)
		switch check.Recommendation {
		case previewReview:
			require.NoError(t, err)
			require.Zero(t, check.ActionID)
			require.Equal(t, o.Identifier, live.Server.Packages[0].Identifier)
			continue
		case previewHold:
			require.ErrorIs(t, err, database.ErrNotFound)
			require.Equal(t, database.RuleImageHold, check.Rule)
		case previewEdit:
			require.NoError(t, err)
			require.Equal(t, database.RuleImageRemove, check.Rule)
			require.Len(t, live.Server.Packages, 1)
			require.Equal(t, replayPython, live.Server.Packages[0].Identifier)
		}
		require.Positive(t, check.ActionID)
		require.NoError(t, db.UndoAutomation(ctx, check.ActionID, "moderator", "local rollback", service.LatestVersion))
		restored, err := db.GetServerByNameAndVersion(ctx, nil, o.Server, o.Version, false)
		require.NoError(t, err)
		require.Equal(t, o.Identifier, restored.Server.Packages[0].Identifier)
		require.False(t, restored.Meta.Official.IsLatest)
		require.ErrorIs(t, db.UndoAutomation(ctx, check.ActionID, "moderator", "duplicate", service.LatestVersion), database.ErrFindingChanged)
	}
}
