package database

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/registry/internal/malware"
	"github.com/stretchr/testify/require"
)

func TestSweepBudgetExclusiveAcrossWorkers(t *testing.T) {
	db := NewTestDB(t).(*PostgreSQL)
	ctx := t.Context()
	var wg sync.WaitGroup
	var jobs [8]malware.BudgetRequest
	var results [8]error
	for i := range jobs {
		jobs[i] = malware.BudgetRequest{ID: strings.Repeat(string(rune('0'+i)), 64), At: time.Now().UTC()}
		wg.Go(func() { _, results[i] = db.SweepBudget(ctx, jobs[i]) })
	}
	wg.Wait()
	var winners []malware.BudgetRequest
	for i, err := range results {
		if err == nil {
			winners = append(winners, jobs[i])
			continue
		}
		require.ErrorIs(t, err, ErrSweepBusy)
	}
	require.Len(t, winners, 1)
	winner := winners[0]
	bad := winner
	bad.Finish = true
	bad.ID = strings.Repeat("a", 64)
	_, err := db.SweepBudget(ctx, bad)
	require.ErrorIs(t, err, ErrSweepBusy)
	done := winner
	done.Finish = true
	done.Cooldowns = map[string]int64{"npm": time.Now().Add(time.Hour).Unix()}
	_, err = db.SweepBudget(ctx, done)
	require.NoError(t, err)
	_, err = db.pool.Exec(ctx, "UPDATE sweep_budget SET reserved_until=now()")
	require.NoError(t, err)
	_, err = db.SweepBudget(ctx, winner)
	require.ErrorIs(t, err, ErrSweepBusy)
	next := malware.BudgetRequest{ID: bad.ID, At: time.Now().UTC()}
	grant, err := db.SweepBudget(ctx, next)
	require.NoError(t, err)
	require.Equal(t, done.Cooldowns, grant.Cooldowns)
	_, err = db.SweepBudget(ctx, done)
	require.ErrorIs(t, err, ErrSweepBusy)
	// A crashed job cannot strand the next scheduled run.
	_, err = db.pool.Exec(ctx, "UPDATE sweep_budget SET reserved_until=now()")
	require.NoError(t, err)
	next.At = time.Now().UTC()
	next.ID = strings.Repeat("e", 64)
	_, err = db.SweepBudget(ctx, next)
	require.NoError(t, err)
}

func TestRecoveredActionsOnlyNotifyOnce(t *testing.T) {
	db := NewTestDB(t).(*PostgreSQL)
	ctx := t.Context()
	enableCleanup(t, db)
	v, rows := readyForCleanup(t, db)
	require.NoError(t, db.SaveSweepVerification(ctx, v, onlyVersion))
	targets, err := recoveryTargets(ctx, db.pool)
	require.NoError(t, err)
	require.Len(t, targets, 2)
	id, other := targets[0].ActionID, targets[1].ActionID
	require.Equal(t, "pypi", targets[0].Kind)
	require.Equal(t, "demo", targets[0].Name)
	require.Equal(t, "2.0.0", targets[0].Pin)
	require.NoError(t, db.UndoAutomation(ctx, other, "moderator", "test", onlyVersion))
	for i := 0; i < 2; i++ {
		s := malware.Submission{ObservedAt: v.ObservedAt.Add(time.Duration(i+1) * 8 * time.Hour), CheckedPackages: true, Report: malware.Report{Versions: 2, Packages: 1, Complete: true},
			Safety: &malware.SweepSafety{Checked: []int64{id, other}, Recovered: []int64{id, other}}}
		require.NoError(t, db.RecordSweep(ctx, s))
		p, e := db.LatestSweepPreview(ctx)
		require.NoError(t, e)
		if i == 0 {
			require.Equal(t, []int64{id}, p.Safety.Recovered)
		} else {
			require.Empty(t, p.Safety.Recovered)
		}
	}
	targets, err = recoveryTargets(ctx, db.pool)
	require.NoError(t, err)
	require.Empty(t, targets)
	_, err = db.GetServerByNameAndVersion(ctx, nil, rows[0].Evidence.Server, "1.0.0", false)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestHealthBlockStopsAutomaticAndApprovedWrites(t *testing.T) {
	db := NewTestDB(t).(*PostgreSQL)
	ctx := t.Context()
	enableCleanup(t, db)
	v, _ := readyForCleanup(t, db)
	v.Cooldowns = map[string]int64{"pypi": time.Now().Add(time.Hour).Unix()}
	v.Safety = &malware.SweepSafety{Blocked: map[string]string{"pypi": "control failed"}}
	require.NoError(t, db.SaveSweepVerification(ctx, v, onlyVersion))
	require.Equal(t, 1, v.Applied, "only independent stale dismissal survives")
	require.True(t, v.NeedsAttention)
	p, err := db.LatestSweepPreview(ctx)
	require.NoError(t, err)
	for _, d := range v.Decisions[:2] {
		require.Zero(t, d.ActionID)
		require.NotEmpty(t, d.Deferred)
		_, err = p.SelectApproval(v.RunID, []int64{d.ID})
		require.ErrorIs(t, err, ErrApprovalIneligible)
	}
	require.Empty(t, priorCandidates(p, p.ObservedAt.Add(8*time.Hour)))
	claim := malware.BudgetRequest{ID: strings.Repeat("c", 64), At: time.Now().UTC()}
	grant, err := db.SweepBudget(ctx, claim)
	require.NoError(t, err)
	require.Equal(t, v.Cooldowns, grant.Cooldowns)
	claim.Finish = true
	claim.Cooldowns = map[string]int64{"pypi": time.Now().Add(time.Minute).Unix()}
	_, err = db.SweepBudget(ctx, claim)
	require.NoError(t, err)
	var deadlines map[string]int64
	require.NoError(t, db.pool.QueryRow(ctx, "SELECT cooldowns FROM sweep_budget").Scan(&deadlines))
	require.Equal(t, v.Cooldowns, deadlines)
}

func TestProviderBlockBreaksConfirmation(t *testing.T) {
	now := time.Now().UTC()
	for _, provider := range []string{"ghcr", "docker"} {
		safety := &malware.SweepSafety{Blocked: map[string]string{provider: "control failed"}}
		prior, current := imageChecks(now.Add(-24*time.Hour)), imageChecks(now.Add(-24*time.Hour))
		current.Compare(prior, now.Add(-8*time.Hour), now, safety, nil)
		require.Equal(t, provider != "ghcr", current.Ecosystems["oci"].Confirmed == 1)
	}
}
