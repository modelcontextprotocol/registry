package v0

import (
	"context"
	"testing"
	"time"

	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/malware"
	"github.com/modelcontextprotocol/registry/internal/validators"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/require"
)

type verificationFixture []*apiv0.ServerResponse

func (f verificationFixture) GetServerByNameAndVersion(context.Context, string, string, bool) (*apiv0.ServerResponse, error) {
	return f[0], nil
}
func (f verificationFixture) GetAllVersionsByServerName(context.Context, string, bool) ([]*apiv0.ServerResponse, error) {
	return f, nil
}
func (verificationFixture) Missing(context.Context, malware.Finding) bool { return true }
func (verificationFixture) ExplicitVersions(context.Context, malware.Finding) map[string]bool {
	return map[string]bool{"1.0.0": true, "2.0.0": true}
}

func TestVerifyListingOptions(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	f := malware.Finding{Reason: malware.ReasonMissingPackage, RegistryType: "npm", Package: "demo", PackageVersion: "1.0.0", Server: "com.example/test", Version: "1.0.0"}
	row := database.SweepDecision{ID: 1, Revision: 2, Evidence: f, Observed: true, Recommendation: previewHold}
	entry := &apiv0.ServerResponse{Server: apiv0.ServerJSON{Name: f.Server, Version: f.Version, Schema: model.CurrentSchemaURL, Description: "Example listing", Packages: []model.Package{{RegistryType: "npm", Identifier: "demo", Version: f.PackageVersion, Transport: model.Transport{Type: model.TransportTypeStdio}}}}, Meta: apiv0.ResponseMeta{Official: &apiv0.RegistryExtensions{Status: model.StatusActive, UpdatedAt: now}}}
	fixture := verificationFixture{entry}
	v := sweepVerifier{cfg: &config.Config{SweepTrustedHosts: []string{"example.com"}}, listings: fixture, check: fixture}
	require.Equal(t, previewReview, v.verify(ctx, row, now.Add(-time.Hour)).Recommendation)
	require.Equal(t, previewHold, v.verify(ctx, row, now).Recommendation)
	entry.Server.Remotes = []model.Transport{{Type: model.TransportTypeStreamableHTTP, URL: "https://example.com/mcp"}}
	require.Equal(t, previewReview, v.verify(ctx, row, now).Recommendation)
	row.Recommendation = previewEdit
	for _, status := range []int{401, 302, 0, 204} {
		v.statuses = map[[2]string]validators.HostedResult{{model.TransportTypeStreamableHTTP, entry.Server.Remotes[0].URL}: {Status: status}}
		d := v.verify(ctx, row, now)
		require.NotEmpty(t, d.RemovalRevision)
		require.Equal(t, status == 204, d.Recommendation == previewEdit)
		require.Len(t, entry.Server.Packages, 1)
		require.Len(t, entry.Server.Remotes, 1)
	}
	row.Recommendation = previewVerify
	row.Evidence.Reason = malware.ReasonMalware
	other := *entry
	other.Server.Version = "2.0.0"
	other.Server.Packages = []model.Package{{RegistryType: "npm", Identifier: "demo", Version: "2.0.0"}}
	v.listings = verificationFixture{entry, &other}
	d := v.verify(ctx, row, now)
	require.Equal(t, previewHold, d.Recommendation)
	require.Len(t, d.AffectedListings, 2)
	plan := &database.SweepPreview{Decisions: []database.SweepDecision{row}}
	queue := func() map[int64]database.SweepFinding {
		return map[int64]database.SweepFinding{1: {Revision: 2, Evidence: row.Evidence}, 3: {}}
	}
	check := summarizeSweep(plan, []database.VerifiedDecision{d}, queue(), &config.Config{SweepMaxHolds: 1})
	require.True(t, check.NeedsAttention)
	require.Equal(t, [][2]string{{f.Server, "2.0.0"}}, check.AdditionalAffectedVersions)
	require.Equal(t, []int64{3}, check.NewOpenIDs)
	require.Contains(t, check.Paused, "policy limit exceeded")
	check = summarizeSweep(plan, []database.VerifiedDecision{d}, queue(), &config.Config{SweepManual: []string{"malware"}, SweepPaused: true})
	require.Contains(t, check.Paused, "operator pause")
	require.Equal(t, 1, check.Counts[previewReview])
	check = summarizeSweep(plan, []database.VerifiedDecision{d}, nil, &config.Config{})
	require.Equal(t, 1, check.Counts["handled"])
	row.Revision++
	plan.Decisions[0] = row
	check = summarizeSweep(plan, []database.VerifiedDecision{d}, queue(), &config.Config{})
	require.Equal(t, 1, check.Counts[previewReview])
}

func TestRemovalUsesHandshakeEvidencePerTransport(t *testing.T) {
	endpoint := "https://example.com/mcp"
	entry := &apiv0.ServerResponse{Server: apiv0.ServerJSON{Name: "com.example/test", Version: "1.0.0", Schema: model.CurrentSchemaURL, Description: "Example listing", Packages: []model.Package{{RegistryType: "npm", Identifier: "demo", Version: "1.0.0", Transport: model.Transport{Type: model.TransportTypeStdio}}}, Remotes: []model.Transport{{Type: model.TransportTypeStreamableHTTP, URL: endpoint}}}}
	calls := 0
	v := sweepVerifier{cfg: &config.Config{SweepHandshakeURLs: []string{endpoint}}, statuses: map[[2]string]validators.HostedResult{}, hosted: func(_ context.Context, raw, kind string, _, urls []string) validators.HostedResult {
		calls++
		require.Equal(t, endpoint, raw)
		require.Equal(t, []string{endpoint}, urls)
		if kind == model.TransportTypeStreamableHTTP {
			return validators.HostedResult{Status: 200, Protocol: "2025-11-25"}
		}
		return validators.HostedResult{}
	}}
	for range 2 {
		d := database.VerifiedDecision{Recommendation: previewReview}
		v.removal(t.Context(), entry, &d)
		require.Equal(t, previewEdit, d.Recommendation)
		require.Equal(t, []string{"2025-11-25"}, d.HostedProtocols)
		require.Equal(t, []int{200}, d.HostedStatus)
	}
	require.Equal(t, 1, calls)
	entry.Server.Remotes[0].Type = model.TransportTypeSSE
	d := database.VerifiedDecision{Recommendation: previewReview}
	v.removal(t.Context(), entry, &d)
	require.Equal(t, previewReview, d.Recommendation)
	require.Equal(t, 2, calls)
}

func TestCoverageAlternativeRequiresUnchangedListingAndHandshake(t *testing.T) {
	endpoint := "https://example.com/mcp"
	now := time.Now().UTC()
	o := malware.Observation{Server: "com.example/test", Version: "1.0.0", RegistryType: "npm", Identifier: "demo", Pin: "2.0.0", UpdatedAt: now, Reason: "missing-release", Recommendation: "review-alternatives"}
	entry := &apiv0.ServerResponse{Server: apiv0.ServerJSON{Name: o.Server, Version: o.Version, Schema: model.CurrentSchemaURL, Description: "Example listing", Packages: []model.Package{{RegistryType: o.RegistryType, Identifier: o.Identifier, Version: o.Pin, Transport: model.Transport{Type: model.TransportTypeStdio}}}, Remotes: []model.Transport{{Type: model.TransportTypeStreamableHTTP, URL: endpoint}}}, Meta: apiv0.ResponseMeta{Official: &apiv0.RegistryExtensions{Status: model.StatusActive, UpdatedAt: now}}}
	key := [2]string{model.TransportTypeStreamableHTTP, endpoint}
	v := sweepVerifier{cfg: &config.Config{SweepHandshakeURLs: []string{endpoint}}, listings: verificationFixture{entry}, statuses: map[[2]string]validators.HostedResult{key: {Status: 200}}}
	plan := &database.SweepPreview{Coverage: &malware.Coverage{Issues: []malware.Observation{o}}}
	require.Equal(t, previewReview, v.checkCoverage(t.Context(), plan, nil)[0].Recommendation)
	v.statuses[key] = validators.HostedResult{Status: 200, Protocol: "2025-11-25"}
	checks := v.checkCoverage(t.Context(), plan, nil)
	require.Equal(t, previewEdit, checks[0].Recommendation)
	require.Empty(t, plan.Decisions)
	require.Len(t, entry.Server.Packages, 1)
	entry.Meta.Official.UpdatedAt = now.Add(time.Hour)
	require.Empty(t, v.checkCoverage(t.Context(), plan, nil))
}

func TestCoverageAdvisoriesKeepDistinctPins(t *testing.T) {
	now := time.Now().UTC()
	entry := &apiv0.ServerResponse{Server: apiv0.ServerJSON{Name: "com.example/test", Version: "1.0.0"}, Meta: apiv0.ResponseMeta{Official: &apiv0.RegistryExtensions{Status: model.StatusActive, UpdatedAt: now}}}
	plan := &database.SweepPreview{Coverage: &malware.Coverage{}}
	for _, pin := range []string{"1.0.0", "2.0.0"} {
		entry.Server.Packages = append(entry.Server.Packages, model.Package{RegistryType: "cargo", Identifier: "demo", Version: pin})
		f := malware.Finding{Reason: malware.ReasonMalware, RegistryType: "cargo", Package: "demo", PackageVersion: pin, Server: entry.Server.Name, Version: entry.Server.Version}
		plan.Decisions = append(plan.Decisions, database.SweepDecision{Observed: true, Evidence: f})
		plan.Coverage.Issues = append(plan.Coverage.Issues, malware.Observation{Server: f.Server, Version: f.Version, UpdatedAt: now, Reason: f.Reason, RegistryType: f.RegistryType, Identifier: f.Package, Pin: pin})
	}
	v := sweepVerifier{listings: verificationFixture{entry}}
	checks := v.checkCoverage(t.Context(), plan, func(_ context.Context, f malware.Finding) bool { return f.PackageVersion == "1.0.0" })
	require.Len(t, checks, 1)
	require.Zero(t, checks[0].Issue)
}

func TestBundlePreviewGroupsSiblingsAndPreservesOptions(t *testing.T) {
	now := time.Now()
	entry := &apiv0.ServerResponse{Server: apiv0.ServerJSON{Name: "com.example/test", Version: "1.0.0", Schema: model.CurrentSchemaURL, Description: "Example listing"}, Meta: apiv0.ResponseMeta{Official: &apiv0.RegistryExtensions{Status: model.StatusActive, UpdatedAt: now}}}
	plan := &database.SweepPreview{Coverage: &malware.Coverage{}, ObservedAt: now}
	for _, file := range []string{"mac", "linux"} {
		id := "https://github.com/acme/demo/releases/download/v1/" + file + ".mcpb"
		entry.Server.Packages = append(entry.Server.Packages, model.Package{RegistryType: "mcpb", Identifier: id})
		plan.Coverage.Issues = append(plan.Coverage.Issues, malware.Observation{Server: entry.Server.Name, Version: entry.Server.Version, UpdatedAt: now, Identifier: id, RegistryType: "mcpb", Reason: "missing-release", Recommendation: "review-alternatives"})
	}
	v := sweepVerifier{cfg: &config.Config{}, listings: verificationFixture{entry}, statuses: map[[2]string]validators.HostedResult{}}
	checks := v.checkCoverage(t.Context(), plan, nil)
	require.Len(t, checks, 1)
	require.Equal(t, []int{0, 1}, checks[0].BundleIssues)
	require.Equal(t, previewHold, checks[0].Recommendation)
	plan.Coverage.Issues[1].Recommendation = previewWait
	require.Equal(t, previewReview, v.checkCoverage(t.Context(), plan, nil)[0].Recommendation)
	plan.Coverage.Issues[1].Recommendation = "review-alternatives"
	const endpoint = "https://example.com/mcp"
	entry.Server.Remotes = []model.Transport{{Type: model.TransportTypeStreamableHTTP, URL: endpoint}}
	v.cfg.SweepHandshakeURLs = []string{endpoint}
	key := [2]string{model.TransportTypeStreamableHTTP, endpoint}
	v.statuses[key] = validators.HostedResult{Status: 401}
	require.Equal(t, previewReview, v.checkCoverage(t.Context(), plan, nil)[0].Recommendation)
	v.statuses[key] = validators.HostedResult{Status: 200, Protocol: "2025-11-25"}
	require.Equal(t, previewEdit, v.checkCoverage(t.Context(), plan, nil)[0].Recommendation)
	require.Len(t, entry.Server.Packages, 2)
	require.Len(t, entry.Server.Remotes, 1)
	require.Empty(t, plan.Decisions)
	entry.Meta.Official.UpdatedAt = now.Add(time.Hour)
	require.Empty(t, v.checkCoverage(t.Context(), plan, nil))
}
