package database

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/modelcontextprotocol/registry/internal/malware"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/require"
)

func TestPublisherRecoveryPreview(t *testing.T) {
	db := NewTestDB(t).(*PostgreSQL)
	ctx := t.Context()
	enableCleanup(t, db)
	v, rows := readyForCleanup(t, db)
	require.NoError(t, db.SaveSweepVerification(ctx, v, onlyVersion))
	held, edited := rows[0].Evidence, rows[1].Evidence
	page, err := db.PublisherHistory(ctx, edited.Server, 0, 20)
	require.NoError(t, err)
	require.Len(t, page.Events, 1)
	require.Equal(t, "reference_unavailable", page.Events[0].Code)
	require.Equal(t, []string{"packages[0] pypi demo@2.0.0"}, page.Events[0].Removed)
	_, err = db.RequestRevalidation(ctx, edited.Server, edited.Version, "owner")
	require.ErrorIs(t, err, ErrNotFound)
	// A valid request can reuse an older action outside normal recovery rotation.
	_, err = db.pool.Exec(ctx, "UPDATE moderation_actions SET acted_at=now()-interval '10 days'")
	require.NoError(t, err)
	targets, err := recoveryTargets(ctx, db.pool)
	require.NoError(t, err)
	require.Empty(t, targets)
	for range 2 {
		reply, err := db.RequestRevalidation(ctx, held.Server, held.Version, "owner")
		require.NoError(t, err)
		require.True(t, reply.Revalidation.Preview)
		require.Equal(t, "pending", reply.Code)
		// Losing latest must not supersede the request or create a second one.
		require.NoError(t, db.UnmarkAsLatest(ctx, nil, held.Server))
	}
	targets, err = recoveryTargets(ctx, db.pool)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(t, "demo", targets[0].Name)
	page, err = db.PublisherHistory(ctx, held.Server, 0, 1)
	require.NoError(t, err)
	require.NotZero(t, page.NextBefore)
	page, err = db.PublisherHistory(ctx, held.Server, page.NextBefore, 1)
	require.NoError(t, err)
	require.Zero(t, page.NextBefore)
	require.Equal(t, "installation_unavailable", page.Events[0].Code)
	require.Equal(t, []string{"packages[0] pypi demo@2.0.0"}, page.Events[0].Affected)
	id := targets[0].ActionID
	require.NoError(t, db.RecordSweep(ctx, malware.Submission{ObservedAt: v.ObservedAt.Add(8 * time.Hour), CheckedPackages: true, Report: malware.Report{Versions: 2, Packages: 1, Complete: true}, Safety: &malware.SweepSafety{Checked: []int64{id}, Recovered: []int64{id}}}))
	page, err = db.PublisherHistory(ctx, held.Server, 0, 10)
	require.NoError(t, err)
	require.Equal(t, "reinstatement_candidate", page.Events[0].Code)
	require.NotNil(t, page.Events[0].Revalidation.CheckedAt)
	_, err = db.GetServerByNameAndVersion(ctx, nil, held.Server, held.Version, false)
	require.ErrorIs(t, err, ErrNotFound)
	_, err = db.SetServerStatus(ctx, nil, held.Server, held.Version, model.StatusActive, nil, false)
	require.ErrorIs(t, err, ErrModerationHold)
	// Even a previously positive signal cannot support a stale preview.
	_, err = db.pool.Exec(ctx, "UPDATE moderation_actions SET recovery_alerted_at=now()-interval '37 hours' WHERE id=$1", id)
	require.NoError(t, err)
	page, err = db.PublisherHistory(ctx, held.Server, 0, 10)
	require.NoError(t, err)
	require.Equal(t, "moderator_review", page.Events[0].Code)
	require.NoError(t, db.UndoAutomation(ctx, id, "operator", "private reason", onlyVersion))
	page, err = db.PublisherHistory(ctx, held.Server, 0, 10)
	require.NoError(t, err)
	require.Equal(t, "restored", page.Events[0].Code)
	require.Equal(t, "superseded", page.Events[1].Code)
}

func TestPublisherHistoryRedactionAndOwnership(t *testing.T) {
	db := NewTestDB(t).(*PostgreSQL)
	ctx := t.Context()
	name := "io.github.owner/demo"
	now := time.Now()
	entry := apiv0.ServerJSON{Name: name, Version: "1.0", Remotes: []model.Transport{{URL: "https://old.example.org/secret?token=secret"}}}
	_, err := db.CreateServer(ctx, nil, &entry, &apiv0.RegistryExtensions{Status: model.StatusActive, PublishedAt: now, UpdatedAt: now, StatusChangedAt: now, IsLatest: true})
	require.NoError(t, err)
	_, err = db.pool.Exec(ctx, "INSERT INTO github_namespace_owners(namespace,owner_id) VALUES('io.github.owner',101)")
	require.NoError(t, err)
	entry.Remotes[0].URL = "https://new.example.org/mcp?token=secret"
	edit := WithModeration(ctx, ModerationAction{Actor: "secret", Reason: "secret", Action: "edit", PublisherMessage: "Endpoint moved", Detail: json.RawMessage(`{"private":"secret"}`)})
	_, err = db.UpdateServer(edit, nil, name, entry.Version, &entry)
	require.NoError(t, err)
	hold := WithModeration(ctx, ModerationAction{Actor: "secret", Reason: "secret", Action: "status", Rule: RuleMalware})
	_, err = db.SetServerStatus(hold, nil, name, entry.Version, model.StatusDeleted, nil, true)
	require.NoError(t, err)
	for _, id := range []int64{0, 102} {
		wrong := WithGitHubOwner(ctx, "io.github.owner", id)
		_, err = db.PublisherHistory(wrong, name, 0, 20)
		require.ErrorIs(t, err, ErrGitHubOwner)
		_, err = db.RequestRevalidation(wrong, name, entry.Version, "wrong")
		require.ErrorIs(t, err, ErrGitHubOwner)
	}
	owner := WithGitHubExistingServer(ctx, name, 101)
	page, err := db.PublisherHistory(owner, name, 0, 20)
	require.NoError(t, err)
	require.Len(t, page.Events, 2)
	require.Equal(t, "malware", page.Events[0].Code)
	require.Equal(t, "Endpoint moved", page.Events[1].Message)
	require.Equal(t, []string{"remotes[0] old.example.org"}, page.Events[1].Removed)
	require.Equal(t, []string{"remotes[0] new.example.org"}, page.Events[1].Added)
	// Entries from before migration 037 have no trustworthy change details.
	_, err = db.pool.Exec(ctx, `INSERT INTO moderation_history(actor,action,target,version,reason,detail)
 VALUES ('secret','edit',$1,'0.9','secret','{"status":"secret","note":"secret"}'),
 ('secret','review',$1,'0.9','secret',NULL)`, name)
	require.NoError(t, err)
	page, err = db.PublisherHistory(owner, name, 0, 20)
	require.NoError(t, err)
	require.Len(t, page.Events, 3)
	require.Empty(t, page.Events[0].Message)
	require.Empty(t, page.Events[0].Removed)
	data, err := json.Marshal(page)
	require.NoError(t, err)
	require.NotContains(t, string(data), "secret")
	result, err := db.RequestRevalidation(owner, name, entry.Version, "owner")
	require.NoError(t, err)
	require.Equal(t, "moderator_review", result.Code)
	targets, err := recoveryTargets(ctx, db.pool)
	require.NoError(t, err)
	require.Empty(t, targets)
}
