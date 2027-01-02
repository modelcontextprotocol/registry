package v0

import (
	"context"
	"fmt"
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

// Replay an oversized incident alongside one unrelated, eligible hold with
// enforcement enabled in an isolated database. No external registry requests.
func TestOversizedGroupDoesNotBlockIndependentHold(t *testing.T) {
	ctx := t.Context()
	db := database.NewTestDB(t).(*database.PostgreSQL)
	_, err := db.SetAutomationRule(ctx, 1, database.RuleBroken, true, "operator", "isolated test")
	require.NoError(t, err)
	now := time.Now().UTC().Truncate(time.Microsecond)
	first := now.Add(-8 * time.Hour)
	s := malware.Submission{ObservedAt: first, CheckedPackages: true, Report: malware.Report{Complete: true, Versions: 527, Packages: 527, ToReview: 527}}
	var fixture verificationFixture
	for i := range 527 {
		name, pkg := "com.example/large", "large"
		if i == 526 {
			name, pkg = "com.example/small", "small"
		}
		version := fmt.Sprintf("1.0.%d", i)
		s.Entries = append(s.Entries, malware.Finding{Reason: malware.ReasonNoFiles, Server: name, Version: version, Status: "active", RegistryType: "pypi", Package: pkg, PackageVersion: version})
		listing := &apiv0.ServerJSON{Name: name, Version: version, Packages: []model.Package{{RegistryType: "pypi", Identifier: pkg, Version: version}}}
		meta := &apiv0.RegistryExtensions{PublishedAt: first, UpdatedAt: first, StatusChangedAt: first, Status: model.StatusActive, IsLatest: i == 0 || i == 526}
		_, err = db.CreateServer(ctx, nil, listing, meta)
		require.NoError(t, err)
		if i == 526 {
			fixture = verificationFixture{&apiv0.ServerResponse{Server: *listing, Meta: apiv0.ResponseMeta{Official: meta}}}
		}
	}
	require.NoError(t, db.RecordSweep(ctx, s))
	s.ObservedAt = now
	require.NoError(t, db.RecordSweep(ctx, s))
	plan, err := db.LatestSweepPreview(ctx)
	require.NoError(t, err)
	require.Empty(t, plan.Paused)
	require.Equal(t, 527, plan.Counts[previewHold])
	v := sweepVerifier{listings: fixture, check: fixture}
	results, timedOut := v.verifyAll(ctx, plan, func(_ context.Context, rows []malware.Finding) map[int]bool {
		require.Len(t, rows, 526)
		return map[int]bool{0: true}
	})
	require.False(t, timedOut)
	open, err := db.ListFindings(ctx, 0, 600, false)
	require.NoError(t, err)
	current := map[int64]database.SweepFinding{}
	for _, d := range open {
		current[d.ID] = d
	}
	summary := summarizeSweep(plan, results, current, &config.Config{SweepMaxHolds: 20, SweepMaxEdits: 100})
	require.Equal(t, map[string]int{previewReview: 526, previewHold: 1}, summary.Counts)
	require.NoError(t, db.SaveSweepVerification(ctx, summary, service.LatestVersion))
	require.True(t, summary.NeedsAttention)
	require.Empty(t, summary.Paused)
	require.Equal(t, 1, summary.Applied)
	for _, d := range summary.Decisions {
		if d.Server == "com.example/small" {
			require.NotZero(t, d.ActionID)
		} else {
			require.Zero(t, d.ActionID)
			require.NotEmpty(t, d.Deferred)
		}
	}
	remaining, err := db.ListFindings(ctx, 0, 600, false)
	require.NoError(t, err)
	require.Len(t, remaining, 526)
}

func TestManualChecksCannotChangeTimeoutForEligibleActions(t *testing.T) {
	plan := &database.SweepPreview{Decisions: []database.SweepDecision{
		{ID: 1, RequiresApproval: true, Recommendation: previewHold},
		{ID: 2, Recommendation: previewWait},
	}}
	v := sweepVerifier{}
	for _, expired := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		if expired {
			cancel()
		}
		results, timedOut := v.verifyAll(ctx, plan, func(ctx context.Context, _ []malware.Finding) map[int]bool {
			cancel()
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			return nil
		})
		require.Equal(t, expired, timedOut)
		require.Equal(t, previewReview, results[0].Recommendation)
		require.NotEmpty(t, results[0].Deferred)
		if !expired {
			require.Equal(t, previewWait, results[1].Recommendation)
		}
	}
}
