package database

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/modelcontextprotocol/registry/internal/malware"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/require"
)

func approvalFixture(t *testing.T, db *PostgreSQL) (*SweepApproval, ApprovalRequest) {
	t.Helper()
	v, _ := readyForCleanup(t, db)
	require.NoError(t, db.SaveSweepVerification(t.Context(), v, onlyVersion))
	require.True(t, v.PreviewOnly)
	require.Zero(t, v.Applied)
	plan, err := db.LatestSweepPreview(t.Context())
	require.NoError(t, err)
	selected, err := plan.SelectApproval(v.RunID, []int64{v.Decisions[2].ID, v.Decisions[1].ID, v.Decisions[0].ID})
	require.NoError(t, err)
	return selected, ApprovalRequest{Actor: "admin:test", ExpiresAt: time.Now().Add(time.Minute)}
}

func TestApprovalSharesEnforcementAndUndo(t *testing.T) {
	ctx := t.Context()
	db := NewTestDB(t).(*PostgreSQL)
	selected, request := approvalFixture(t, db)
	require.NoError(t, db.ReviewSweepActions(ctx, selected, request, onlyVersion))
	history, err := db.ModerationHistory(ctx, 0, 0, 100)
	require.NoError(t, err)
	require.Empty(t, history)
	request.Apply = true
	request.Reason = "private moderator note"
	require.NoError(t, db.ReviewSweepActions(ctx, selected, request, onlyVersion))
	open, err := db.ListFindings(ctx, 0, 10, false)
	require.NoError(t, err)
	require.Empty(t, open)
	hold := selected.Actions[0].Decision
	require.Equal(t, RuleBroken, hold.Rule)
	_, err = db.GetServerByNameAndVersion(ctx, nil, hold.Server, hold.Version, false)
	require.ErrorIs(t, err, ErrNotFound)
	_, err = db.SetServerStatus(ctx, nil, hold.Server, hold.Version, model.StatusActive, nil, false)
	require.ErrorIs(t, err, ErrModerationHold)
	edit := selected.Actions[1].Decision
	entry, err := db.GetServerByNameAndVersion(ctx, nil, edit.Server, edit.Version, false)
	require.NoError(t, err)
	require.Empty(t, entry.Server.Packages)
	require.Len(t, entry.Server.Remotes, 1)
	history, err = db.ModerationHistory(ctx, 0, 0, 100)
	require.NoError(t, err)
	counts := map[string]int{}
	for _, event := range history {
		require.Equal(t, request.Actor, event.Actor)
		require.Equal(t, request.Reason, event.Reason)
		counts[event.Action]++
		if event.Action == "automation-approve" {
			var data struct{ ActionID, RunID int64 }
			require.NoError(t, json.Unmarshal(event.Detail, &data))
			require.Positive(t, data.ActionID)
			require.Equal(t, selected.RunID, data.RunID)
		}
	}
	require.Equal(t, map[string]int{"review": 3, "takedown": 1, "remove-package": 1, "automation-approve": 3}, counts)
	for _, a := range selected.Actions {
		require.Positive(t, a.Decision.ActionID)
		require.NoError(t, db.UndoAutomation(ctx, a.Decision.ActionID, request.Actor, "restore", onlyVersion))
	}
	open, err = db.ListFindings(ctx, 0, 10, false)
	require.NoError(t, err)
	require.Len(t, open, 3)
	for _, d := range []VerifiedDecision{hold, edit} {
		restored, err := db.GetServerByNameAndVersion(ctx, nil, d.Server, d.Version, false)
		require.NoError(t, err)
		require.Len(t, restored.Server.Packages, 1)
	}
	policy, err := db.AutomationPolicy(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, policy.Revision)
	for _, enabled := range policy.Rules {
		require.False(t, enabled)
	}
}

func TestApprovalRejectsChangedBatchAtomically(t *testing.T) {
	for _, test := range []string{"changed listing", "already reviewed", "new finding", "changed policy", "quota", "expired", "replacement run", "write failure"} {
		t.Run(test, func(t *testing.T) {
			db := NewTestDB(t).(*PostgreSQL)
			ctx := t.Context()
			selected, req := approvalFixture(t, db)
			require.NoError(t, db.ReviewSweepActions(ctx, selected, req, onlyVersion))
			req.Apply, req.Reason = true, "approved"
			d := selected.Actions[1].Decision
			want := ErrFindingChanged
			switch test {
			case "changed listing":
				entry, err := db.GetServerByNameAndVersion(ctx, nil, d.Server, d.Version, false)
				require.NoError(t, err)
				entry.Server.Description = "changed"
				_, err = db.UpdateServer(ctx, nil, d.Server, d.Version, &entry.Server)
				require.NoError(t, err)
			case "already reviewed":
				require.NoError(t, db.ReviewFinding(ctx, d.ID, d.Revision, "other", "actioned", "elsewhere"))
			case "new finding":
				f := selected.Actions[0].Finding.Evidence
				f.Server = "com.example/new"
				require.NoError(t, db.ObserveFindings(ctx, time.Now(), []malware.Finding{f}, false))
			case "changed policy":
				_, err := db.SetAutomationRule(ctx, 1, RulePause, true, "other", "emergency pause")
				require.NoError(t, err)
				want = ErrApprovalBlocked
			case "quota":
				_, err := db.pool.Exec(ctx, `UPDATE sweep_preview SET plan=jsonb_set(plan,'{verification,policy,maxHolds}','0')`)
				require.NoError(t, err)
				want = ErrApprovalLimit
			case "expired":
				req.ExpiresAt = time.Now().Add(-time.Minute)
				want = ErrApprovalBlocked
			case "replacement run":
				s, _ := previewFixture(3)
				require.NoError(t, db.RecordSweep(ctx, s))
				want = ErrApprovalBlocked
			case "write failure":
				_, err := db.pool.Exec(ctx, "ALTER TABLE moderation_actions ADD CONSTRAINT fail_edit CHECK (rule <> 'remove')")
				require.NoError(t, err)
				want = nil
			}
			err := db.ReviewSweepActions(ctx, selected, req, onlyVersion)
			require.Error(t, err)
			if want != nil {
				require.ErrorIs(t, err, want)
			}
			hold := selected.Actions[0].Decision
			require.Zero(t, hold.ActionID)
			_, err = db.GetServerByNameAndVersion(ctx, nil, hold.Server, hold.Version, false)
			require.NoError(t, err)
			var actions, reviews int
			require.NoError(t, db.pool.QueryRow(ctx, "SELECT count(*) FROM moderation_actions").Scan(&actions))
			require.Zero(t, actions)
			require.NoError(t, db.pool.QueryRow(ctx, "SELECT count(*) FROM moderation_history WHERE actor=$1", req.Actor).Scan(&reviews))
			require.Zero(t, reviews)
		})
	}
}

func TestApprovalEligibilityAndAge(t *testing.T) {
	db := NewTestDB(t).(*PostgreSQL)
	selection, _ := approvalFixture(t, db)
	plan, err := db.LatestSweepPreview(t.Context())
	require.NoError(t, err)
	id := selection.Actions[0].Decision.ID
	selectOne := func() error { _, err := plan.SelectApproval(selection.RunID, []int64{id}); return err }
	plan.Decisions[0].RequiresApproval = true
	require.ErrorIs(t, selectOne(), ErrApprovalIneligible)
	plan.Decisions[0].RequiresApproval = false
	v := plan.Verification
	saved := v.Decisions[0]
	for _, field := range []*string{&v.Decisions[0].Deferred, &v.Decisions[0].Recommendation, &v.Decisions[0].Rule} {
		*field = "review"
		require.ErrorIs(t, selectOne(), ErrApprovalIneligible)
		v.Decisions[0] = saved
	}
	v.Decisions[0].ActionID = 123
	require.ErrorIs(t, selectOne(), ErrApprovalIneligible)
	v.Decisions[0] = saved
	v.Paused = []string{"operator pause"}
	require.ErrorIs(t, selectOne(), ErrApprovalBlocked)
	v.Paused = nil
	plan.ExistenceUnknown = 1
	require.ErrorIs(t, selectOne(), ErrApprovalBlocked)
	plan.ExistenceUnknown = 0
	plan.ObservedAt = time.Now().Add(-5 * time.Hour)
	v.ObservedAt = plan.ObservedAt
	require.NoError(t, selectOne())
	require.Equal(t, "expired verification", pauseReason(plan, verificationWindow))
	_, err = plan.SelectApproval(selection.RunID, []int64{selection.Actions[1].Decision.ID})
	require.ErrorIs(t, err, ErrApprovalBlocked)
	plan.ObservedAt = time.Now().Add(-9 * time.Hour)
	v.ObservedAt = plan.ObservedAt
	require.ErrorIs(t, selectOne(), ErrApprovalBlocked)
}

func TestConcurrentApprovalsCommitOnce(t *testing.T) {
	ctx := t.Context()
	db := NewTestDB(t).(*PostgreSQL)
	selected, req := approvalFixture(t, db)
	req.Apply, req.Reason = true, "approved"
	done := make(chan error, 2)
	start := make(chan struct{})
	for range 2 {
		copyOfSelection := *selected
		go func() {
			<-start
			done <- db.ReviewSweepActions(ctx, &copyOfSelection, req, onlyVersion)
		}()
	}
	close(start)
	first, second := <-done, <-done
	if first != nil {
		first, second = second, first
	}
	require.NoError(t, first)
	require.ErrorIs(t, second, ErrFindingChanged)
	var count int
	require.NoError(t, db.pool.QueryRow(ctx, "SELECT count(*) FROM moderation_actions").Scan(&count))
	require.Equal(t, 3, count)
}
