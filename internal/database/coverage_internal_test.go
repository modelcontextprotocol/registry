package database

import (
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/registry/internal/malware"
	"github.com/stretchr/testify/require"
)

func TestCoverageNeverEntersModeration(t *testing.T) {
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
