package database

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/registry/internal/malware"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/require"
)

func TestCoverageWithoutMatchingListingCannotModerate(t *testing.T) {
	db := NewTestDB(t).(*PostgreSQL)
	// Exercise the hard boundary with existing rules switched on only in this test DB.
	enableCleanup(t, db)
	ctx := t.Context()
	now := time.Now().UTC()
	const ref = "ghcr.io/acme/app:stable"
	for i, hash := range []string{"a", "b"} {
		observed := now.Add(time.Duration(i-1) * 8 * time.Hour)
		s := malware.Submission{ObservedAt: observed, CheckedPackages: true,
			Report:       malware.Report{Complete: true, Versions: 2, Packages: 1},
			ImageDigests: map[string]string{ref: "sha256:" + strings.Repeat(hash, 64)},
			Coverage: &malware.Coverage{Ecosystems: map[string]*malware.Counts{"npm": {Total: 1, Awaiting: 1}},
				Issues: []malware.Observation{{Server: "io.test/demo", Version: "1.0", RegistryType: "npm", Identifier: "demo", Pin: "2.0.0", Reason: "missing-release", OnlyOption: true, UpdatedAt: now.Add(-24 * time.Hour), Recommendation: "wait"}}}}
		s.Coverage.GitHub = &malware.BundleHealth{Repositories: 3, Missing: 1, Controls: 2}
		s.Coverage.Ecosystems["mcpb"] = &malware.Counts{Total: 3, Verified: 2, Awaiting: 1}
		s.Coverage.Issues = append(s.Coverage.Issues, malware.Observation{Server: "io.test/bundle", Version: "1.0", RegistryType: "mcpb",
			Identifier: "https://github.com/acme/demo/releases/download/v1/test.mcpb", BundleEvidence: "release-unavailable",
			Reason: "missing-release", OnlyOption: true, UpdatedAt: now.Add(-24 * time.Hour), Recommendation: "wait"})
		require.NoError(t, db.RecordSweep(ctx, s))
		require.NoError(t, db.RecordSweep(ctx, s))
		v := &SweepVerification{ObservedAt: observed}
		if i == 1 {
			v.CoverageChecks = []CoverageCheck{{Issue: 1, BundleIssues: []int{1}, Recommendation: wouldHold}}
		}
		require.NoError(t, db.SaveSweepVerification(ctx, v, onlyVersion))
		plan, err := db.LatestSweepPreview(ctx)
		require.NoError(t, err)
		require.Len(t, plan.Coverage.TagChanges, i)
		require.Equal(t, i, plan.Coverage.Ecosystems["npm"].Confirmed)
		if i == 1 {
			require.Equal(t, "would-hold", plan.Coverage.Issues[0].Recommendation)
			require.Equal(t, "review-alternatives", plan.Coverage.Issues[1].Recommendation)
			require.Equal(t, v.CoverageChecks, plan.Verification.CoverageChecks)
		}
		require.Empty(t, plan.Decisions)
		require.Empty(t, plan.Verification.Decisions)
		require.Zero(t, v.Applied)
		rows, err := db.ListFindings(ctx, 0, 50, true)
		require.NoError(t, err)
		require.Empty(t, rows)
	}
	var actions int
	require.NoError(t, db.pool.QueryRow(ctx, "SELECT count(*) FROM moderation_actions").Scan(&actions))
	require.Zero(t, actions)
}

func TestMissingReleaseListingGuards(t *testing.T) {
	ctx := t.Context()
	db := NewTestDB(t).(*PostgreSQL)
	now := time.Now().UTC().Truncate(time.Microsecond)
	updated := now.Add(-time.Hour * 24)
	pkg := model.Package{RegistryType: "npm", Identifier: "demo", Version: "1.0.0"}
	var observations []malware.Observation
	for _, name := range []string{"website", "remote", "multi", "private", "changed", "stale", "deprecated", "duplicate", "security", "eligible"} {
		listing := apiv0.ServerJSON{Name: "org.example/" + name, Version: "1", Packages: []model.Package{pkg}}
		meta := &apiv0.RegistryExtensions{Status: model.StatusActive, UpdatedAt: updated, StatusChangedAt: updated, PublishedAt: updated, IsLatest: true}
		o := malware.Observation{Server: listing.Name, Version: listing.Version, UpdatedAt: updated, RegistryType: "npm", Identifier: pkg.Identifier, Pin: pkg.Version, Reason: malware.ReasonMissingRelease, OnlyOption: true, Recommendation: wait}
		switch name {
		case "website":
			listing.WebsiteURL = "https://example.com/setup"
		case "remote":
			listing.Remotes = []model.Transport{{Type: model.TransportTypeStreamableHTTP, URL: "https://example.com/mcp"}}
		case "multi":
			listing.Packages = append(listing.Packages, pkg)
		case "private":
			listing.Packages[0].RegistryBaseURL = "https://private.example.com"
		case "changed":
			listing.Packages[0].Version = "2.0.0"
		case "stale":
			meta.UpdatedAt = updated.Add(time.Second)
		case "deprecated":
			meta.Status = model.StatusDeprecated
		case "duplicate":
			observations = append(observations, o)
		}
		_, err := db.CreateServer(ctx, nil, &listing, meta)
		require.NoError(t, err)
		observations = append(observations, o)
	}
	alert := malware.Finding{Reason: malware.ReasonMalware, Server: "org.example/security", Version: "1", RegistryType: "npm", Package: pkg.Identifier, PackageVersion: pkg.Version}
	for i, unknown := range []int{1, 0, 0} {
		s := malware.Submission{ObservedAt: now.Add(time.Duration(i-2) * 8 * time.Hour), CheckedPackages: true,
			Report:   malware.Report{Complete: true, Versions: 10, Packages: 1, ExistenceUnknown: unknown, ToReview: 1, Entries: []malware.Finding{alert}},
			Coverage: &malware.Coverage{Ecosystems: map[string]*malware.Counts{"npm": {Total: len(observations), Awaiting: len(observations)}}, Issues: observations}}
		require.NoError(t, db.RecordSweep(ctx, s))
		plan, err := db.LatestSweepPreview(ctx)
		require.NoError(t, err)
		require.Equal(t, 1, plan.Counts["verify-malware"])
		if i < 2 {
			require.Len(t, plan.Decisions, 1)
			continue
		}
		require.Len(t, plan.Decisions, 2)
		require.Equal(t, "org.example/eligible", plan.Decisions[1].Evidence.Server)
		require.Equal(t, wouldHold, plan.Decisions[1].Recommendation)
	}
}

func TestMissingReleaseBacklogDoesNotPauseOtherRules(t *testing.T) {
	var p SweepPreview
	for i := range 21 {
		name := fmt.Sprintf("demo-%d", i)
		p.Decisions = append(p.Decisions, SweepDecision{ID: int64(i + 1), Revision: 1, Recommendation: wouldHold,
			Evidence: malware.Finding{Server: "org.example/" + name, RegistryType: "npm", Package: name, Reason: malware.ReasonMissingRelease}})
	}
	p.Decisions = append(p.Decisions, SweepDecision{ID: 22, Revision: 1, Recommendation: wouldHold,
		Evidence: malware.Finding{Server: "org.example/other", RegistryType: "npm", Package: "other", Reason: malware.ReasonMissingPackage}})
	p.routeLargeGroups(nil)
	require.Empty(t, p.Paused)
	for _, d := range p.Decisions[:21] {
		require.True(t, d.RequiresApproval)
	}
	require.False(t, p.Decisions[21].RequiresApproval)
	next := SweepPreview{Decisions: []SweepDecision{p.Decisions[0]}}
	next.routeLargeGroups(&p)
	require.True(t, next.Decisions[0].RequiresApproval)
}

func TestBundleOutageNeverEnforces(t *testing.T) {
	db := NewTestDB(t).(*PostgreSQL)
	ctx := t.Context()
	enableCleanup(t, db)
	now := time.Now().UTC().Truncate(time.Microsecond)
	updated := now.Add(-24 * time.Hour)
	const id = "https://github.com/acme/demo/releases/download/v1/test.mcpb"
	l := apiv0.ServerJSON{Name: "org.example/demo", Version: "1", Packages: []model.Package{{RegistryType: "mcpb", Identifier: id}}}
	_, err := db.CreateServer(ctx, nil, &l, &apiv0.RegistryExtensions{Status: model.StatusActive, UpdatedAt: updated, PublishedAt: updated, StatusChangedAt: updated, IsLatest: true})
	require.NoError(t, err)
	for i := range 2 {
		observed := now.Add(time.Duration(i-1) * 8 * time.Hour)
		s := malware.Submission{ObservedAt: observed, CheckedPackages: true, Report: malware.Report{Complete: true, Versions: 673, Packages: 673}, Coverage: &malware.Coverage{
			GitHub:     &malware.BundleHealth{Repositories: 673, Missing: 101, Unknown: 14, Controls: 558},
			Ecosystems: map[string]*malware.Counts{"mcpb": {Total: 673, Verified: 558, Awaiting: 101, Inconclusive: 14}},
			Issues:     []malware.Observation{{Server: l.Name, Version: l.Version, RegistryType: "mcpb", Identifier: id, OnlyOption: true, UpdatedAt: updated, Reason: "missing-release", BundleEvidence: "repository-unavailable", Recommendation: wait}},
		}}
		require.NoError(t, db.RecordSweep(ctx, s))
		v := &SweepVerification{ObservedAt: observed}
		if i == 1 {
			v.CoverageChecks = []CoverageCheck{{Issue: 0, BundleIssues: []int{0}, Recommendation: wouldHold}}
		}
		require.NoError(t, db.SaveSweepVerification(ctx, v, onlyVersion))
		p, err := db.LatestSweepPreview(ctx)
		require.NoError(t, err)
		require.Empty(t, p.Decisions)
		require.Empty(t, p.FollowUp.Notices)
		require.Zero(t, p.Verification.Applied)
		if i == 1 {
			require.Equal(t, malware.BundleOutageReview, p.Coverage.Issues[0].Recommendation)
			require.Empty(t, p.imageRule(p.Verification.CoverageChecks[0]))
			require.Zero(t, p.Verification.CoverageChecks[0].ActionID)
		}
	}
	rows, err := db.ListFindings(ctx, 0, 50, true)
	require.NoError(t, err)
	require.Empty(t, rows)
	var status string
	require.NoError(t, db.pool.QueryRow(ctx, "SELECT status FROM servers WHERE server_name=$1 AND version=$2", l.Name, l.Version).Scan(&status))
	require.Equal(t, "active", status)
}
