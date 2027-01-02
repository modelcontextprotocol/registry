package database

import (
	"testing"
	"time"

	"github.com/modelcontextprotocol/registry/internal/malware"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/require"
)

func onlyVersion(versions []VersionMetadata) string { return versions[0].Version }

// Exercise a second, complete observation with one sole install, one hosted
// alternative, and one vanished listing. Supply the verified external
// responses directly so the test cannot contact a public registry.
func readyForCleanup(t *testing.T, db *PostgreSQL) (*SweepVerification, []previewRow) {
	t.Helper()
	ctx := t.Context()
	s, rows := previewFixture(3)
	s.ObservedAt = time.Now().UTC().Add(-12 * time.Hour).Truncate(time.Microsecond)
	rows[1].Listing.Remotes = []model.Transport{{Type: model.TransportTypeStreamableHTTP, URL: "https://example.com/mcp"}}
	for _, row := range rows[:2] {
		row.Listing.Name = row.Evidence.Server
		row.Listing.Version = row.Evidence.Version
		_, err := db.CreateServer(ctx, nil, row.Listing, &apiv0.RegistryExtensions{Status: model.StatusActive, PublishedAt: s.ObservedAt, StatusChangedAt: s.ObservedAt, UpdatedAt: s.ObservedAt, IsLatest: true})
		require.NoError(t, err)
	}
	require.NoError(t, db.RecordSweep(ctx, s))
	listing := rows[1].Listing
	s.Hosted = malware.HostedEvidence{malware.HostedKey(listing.Name, listing.Version, s.ObservedAt, 0, listing.Remotes[0]): {Status: 200, Protocol: "2025-11-25"}}
	s.ObservedAt = time.Now().UTC()
	require.NoError(t, db.RecordSweep(ctx, s))
	plan, err := db.LatestSweepPreview(ctx)
	require.NoError(t, err)
	require.Equal(t, map[string]int{wouldHold: 1, wouldRemove: 1, wouldDismiss: 1}, plan.Counts)
	v := &SweepVerification{PreviewOnly: true, ObservedAt: plan.ObservedAt, Policy: SweepPolicy{MaxHolds: 20, MaxEdits: 100}}
	for _, row := range plan.Decisions {
		v.Decisions = append(v.Decisions, VerifiedDecision{ID: row.ID, Revision: row.Revision, Server: row.Evidence.Server, Version: row.Evidence.Version, ListingUpdatedAt: plan.PreviousAt, Recommendation: row.Recommendation, Reason: row.Reason, HostedStatus: []int{200}, HostedProtocols: []string{"2025-11-25"}, RemovalRevision: "verified"})
	}
	return v, rows
}

func enableCleanup(t *testing.T, db *PostgreSQL) {
	t.Helper()
	for i, rule := range []string{RuleBroken, RuleRemove, RuleDismiss} {
		_, err := db.SetAutomationRule(t.Context(), int64(i+1), rule, true, "tester", "local exercise")
		require.NoError(t, err)
	}
}

func TestAutomaticCleanupAndRecovery(t *testing.T) {
	db := NewTestDB(t).(*PostgreSQL)
	ctx := t.Context()
	enableCleanup(t, db)
	v, rows := readyForCleanup(t, db)
	require.NoError(t, db.SaveSweepVerification(ctx, v, onlyVersion))
	require.Equal(t, 3, v.Applied, "%+v", v)
	open, err := db.ListFindings(ctx, 0, 10, false)
	require.NoError(t, err)
	require.Empty(t, open)
	_, err = db.GetServerByNameAndVersion(ctx, nil, rows[0].Evidence.Server, "1.0.0", false)
	require.ErrorIs(t, err, ErrNotFound)
	_, err = db.SetServerStatus(ctx, nil, rows[0].Evidence.Server, "1.0.0", model.StatusActive, nil, false)
	require.ErrorIs(t, err, ErrModerationHold)
	hosted, err := db.GetServerByNameAndVersion(ctx, nil, rows[1].Evidence.Server, "1.0.0", false)
	require.NoError(t, err)
	require.Empty(t, hosted.Server.Packages)
	require.Equal(t, rows[1].Listing.Remotes, hosted.Server.Remotes)
	for _, d := range v.Decisions {
		require.Positive(t, d.ActionID)
		require.NoError(t, db.UndoAutomation(ctx, d.ActionID, "tester", "restore after test", onlyVersion))
		require.ErrorIs(t, db.UndoAutomation(ctx, d.ActionID, "tester", "repeat", onlyVersion), ErrFindingChanged)
	}
	open, err = db.ListFindings(ctx, 0, 10, false)
	require.NoError(t, err)
	require.Len(t, open, 3)
	for _, row := range rows[:2] {
		entry, err := db.GetServerByNameAndVersion(ctx, nil, row.Evidence.Server, "1.0.0", false)
		require.NoError(t, err)
		require.Equal(t, *row.Listing, entry.Server)
	}
	history, err := db.ModerationHistory(ctx, 0, 0, 50)
	require.NoError(t, err)
	counts := map[string]int{}
	for _, event := range history {
		counts[event.Action]++
	}
	require.Equal(t, 3, counts["automation-undo"])
	require.Equal(t, 1, counts["takedown"])
	require.Equal(t, 1, counts["restore"])
	require.Equal(t, 3, counts["review"])
}

func TestCleanupConcurrentChanges(t *testing.T) {
	ctx := t.Context()
	db := NewTestDB(t).(*PostgreSQL)
	enableCleanup(t, db)
	v, rows := readyForCleanup(t, db)
	require.NoError(t, db.ReviewFinding(ctx, v.Decisions[0].ID, 1, "tester", "dismissed", "handled elsewhere"))
	// The previously absent listing has reappeared.
	restored := rows[2].Listing
	restored.Name = rows[2].Evidence.Server
	restored.Version = rows[2].Evidence.Version
	now := time.Now().UTC()
	_, err := db.CreateServer(ctx, nil, restored, &apiv0.RegistryExtensions{Status: model.StatusActive, PublishedAt: now, UpdatedAt: now, StatusChangedAt: now, IsLatest: true})
	require.NoError(t, err)
	require.NoError(t, db.SaveSweepVerification(ctx, v, onlyVersion))
	require.Equal(t, 1, v.Applied)
	require.True(t, v.NeedsAttention)
	require.NotEmpty(t, v.Decisions[0].Deferred)
	require.NotEmpty(t, v.Decisions[2].Deferred)
	edited := *rows[1].Listing
	edited.Packages = nil
	edited.Description = "New publisher edit"
	_, err = db.UpdateServer(ctx, nil, edited.Name, edited.Version, &edited)
	require.NoError(t, err)
	require.ErrorIs(t, db.UndoAutomation(ctx, v.Decisions[1].ActionID, "tester", "must not overwrite", onlyVersion), ErrFindingChanged)
	current, err := db.GetServerByNameAndVersion(ctx, nil, edited.Name, edited.Version, false)
	require.NoError(t, err)
	require.Equal(t, edited, current.Server)
	open, err := db.ListFindings(ctx, 0, 10, false)
	require.NoError(t, err)
	require.Len(t, open, 1)
}

func TestAutomationSafetyStops(t *testing.T) {
	for _, test := range []string{"paused", "reconfigured", "unverified", "limit", "changed", "auth challenge"} {
		t.Run(test, func(t *testing.T) {
			ctx := t.Context()
			db := NewTestDB(t).(*PostgreSQL)
			enableCleanup(t, db)
			v, rows := readyForCleanup(t, db)
			switch test {
			case "paused":
				v.Paused = []string{"incomplete coverage"}
			case "reconfigured":
				_, err := db.SetAutomationRule(ctx, 4, RulePublish, true, "tester", "policy change")
				require.NoError(t, err)
			case "unverified":
				v.AdditionalAffectedVersions = [][2]string{{"com.example/test", "3.0.0"}}
			case "limit":
				v.Policy.MaxHolds = 0
			case "changed":
				row := rows[0].Listing
				row.Description = "updated"
				_, err := db.UpdateServer(ctx, nil, row.Name, row.Version, row)
				require.NoError(t, err)
			case "auth challenge":
				v.Decisions[1].HostedStatus = []int{401}
			}
			require.NoError(t, db.SaveSweepVerification(ctx, v, onlyVersion))
			require.True(t, v.NeedsAttention)
			if test == "changed" || test == "auth challenge" {
				require.Equal(t, 2, v.Applied)
			} else {
				require.Zero(t, v.Applied)
				require.NotEmpty(t, v.Paused)
			}
		})
	}
}

func TestNeverDismissStaleMalwareAutomatically(t *testing.T) {
	row := SweepDecision{Recommendation: wouldDismiss, Evidence: malware.Finding{Reason: malware.ReasonMalware}}
	require.Empty(t, ruleFor(row, VerifiedDecision{Recommendation: wouldDismiss}))
}

func TestAutomationRollsBackOnWriteFailure(t *testing.T) {
	ctx := t.Context()
	db := NewTestDB(t).(*PostgreSQL)
	enableCleanup(t, db)
	v, rows := readyForCleanup(t, db)
	// Reject the second action after the first hold and review have been written.
	_, err := db.pool.Exec(ctx, "ALTER TABLE moderation_actions ADD CONSTRAINT test_failure CHECK (rule <> 'remove')")
	require.NoError(t, err)
	require.Error(t, db.SaveSweepVerification(ctx, v, onlyVersion))
	plan, err := db.LatestSweepPreview(ctx)
	require.NoError(t, err)
	require.Nil(t, plan.Verification)
	queue, err := db.ListFindings(ctx, 0, 10, false)
	require.NoError(t, err)
	require.Len(t, queue, 3)
	for _, row := range rows[:2] {
		entry, err := db.GetServerByNameAndVersion(ctx, nil, row.Evidence.Server, "1.0.0", false)
		require.NoError(t, err)
		require.Equal(t, *row.Listing, entry.Server)
	}
	_, err = db.pool.Exec(ctx, "ALTER TABLE moderation_actions DROP CONSTRAINT test_failure")
	require.NoError(t, err)
	require.NoError(t, db.SaveSweepVerification(ctx, v, onlyVersion))
	require.Equal(t, 3, v.Applied)
}

func TestRollingLimitsIncludeReversals(t *testing.T) {
	ctx := t.Context()
	db := NewTestDB(t).(*PostgreSQL)
	enableCleanup(t, db)
	v, _ := readyForCleanup(t, db)
	require.NoError(t, db.SaveSweepVerification(ctx, v, onlyVersion))
	require.NoError(t, db.UndoAutomation(ctx, v.Decisions[0].ActionID, "tester", "false positive", onlyVersion))
	v.Policy.MaxHolds = 1
	tx, err := db.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { require.NoError(t, tx.Rollback(ctx)) }()
	ok, err := withinLimits(ctx, tx, v.Policy, []string{RuleBroken})
	require.NoError(t, err)
	require.False(t, ok)
	_, err = tx.Exec(ctx, "UPDATE moderation_actions SET acted_at=now()-interval '25 hours'")
	require.NoError(t, err)
	ok, err = withinLimits(ctx, tx, v.Policy, []string{RuleBroken})
	require.NoError(t, err)
	require.True(t, ok)
}

func TestRemovalRequiresMatchingHandshake(t *testing.T) {
	for _, verified := range []bool{false, true} {
		db := NewTestDB(t).(*PostgreSQL)
		enableCleanup(t, db)
		v, rows := readyForCleanup(t, db)
		for i, d := range v.Decisions {
			if d.Recommendation == wouldRemove && !verified {
				v.Decisions[i].HostedProtocols = []string{"2025-06-18"}
			}
		}
		require.NoError(t, db.SaveSweepVerification(t.Context(), v, onlyVersion))
		hosted, err := db.GetServerByNameAndVersion(t.Context(), nil, rows[1].Evidence.Server, "1.0.0", false)
		require.NoError(t, err)
		require.Equal(t, verified, len(hosted.Server.Packages) == 0)
		require.Equal(t, rows[1].Listing.Remotes, hosted.Server.Remotes)
	}
}

func TestHostedEvidenceAloneDoesNotEnableCleanup(t *testing.T) {
	db := NewTestDB(t).(*PostgreSQL)
	ctx := t.Context()
	v, rows := readyForCleanup(t, db)
	require.NoError(t, db.SaveSweepVerification(ctx, v, onlyVersion))
	require.Zero(t, v.Applied)
	require.True(t, v.PreviewOnly)
	entry, err := db.GetServerByNameAndVersion(ctx, nil, rows[1].Evidence.Server, "1.0.0", false)
	require.NoError(t, err)
	require.Len(t, entry.Server.Packages, 1)
	require.Equal(t, rows[1].Listing.Remotes, entry.Server.Remotes)
}
