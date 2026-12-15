package v0

import (
	"context"
	"testing"
	"time"

	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/malware"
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
	v := sweepVerifier{cfg: &config.Config{}, listings: fixture, check: fixture}
	require.Equal(t, previewReview, v.verify(ctx, row, now.Add(-time.Hour)).Recommendation)
	require.Equal(t, previewHold, v.verify(ctx, row, now).Recommendation)
	entry.Server.Remotes = []model.Transport{{Type: model.TransportTypeStreamableHTTP, URL: "https://example.com/mcp"}}
	require.Equal(t, previewReview, v.verify(ctx, row, now).Recommendation)
	row.Recommendation = previewEdit
	for _, status := range []int{401, 302, 0, 204} {
		v.statuses = map[string]int{entry.Server.Remotes[0].URL: status}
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
