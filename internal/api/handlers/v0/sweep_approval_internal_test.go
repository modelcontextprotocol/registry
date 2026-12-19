package v0

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/malware"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/require"
)

func TestApprovalRevisionBindsModeratorRunAndSelection(t *testing.T) {
	const key = "local-test-key"
	in := &approvalInput{}
	selection := &database.SweepApproval{RunID: 11, PolicyRevision: 1, ValidUntil: time.Now().UTC().Add(time.Hour), Actions: []database.ApprovalAction{{Decision: database.VerifiedDecision{ID: 42, Revision: 7, Rule: database.RuleBroken}}}}
	_, preview, err := prepareApproval(in, selection, "one", key)
	require.NoError(t, err)
	require.True(t, preview.PreviewOnly)
	require.WithinDuration(t, time.Now().UTC().Add(10*time.Minute), *preview.ExpiresAt, 2*time.Second)
	in.Body.Revision = preview.Revision
	in.Body.Reason = "approved"
	check := func(actor string) error {
		_, _, err := prepareApproval(in, selection, actor, key)
		return err
	}
	require.NoError(t, check("one"))
	require.Error(t, check("two"))
	selection.RunID++
	require.Error(t, check("one"))
	selection.RunID--
	selection.PolicyRevision++
	require.Error(t, check("one"))
	selection.PolicyRevision--
	selection.Actions[0].Decision.Revision++
	require.Error(t, check("one"))
	selection.Actions[0].Decision.Revision--
	in.Body.Revision, err = approvalRevision(key, "one", selection, time.Now().Add(-time.Minute).Unix())
	require.NoError(t, err)
	require.Error(t, check("one"))
}

func TestApprovalRechecksSavedCleanupEvidence(t *testing.T) {
	now := time.Now().In(time.FixedZone("listing", 3600))
	f := malware.Finding{Reason: malware.ReasonMissingPackage, RegistryType: "npm", Package: "demo", PackageVersion: "1.0.0", Server: "com.example/test", Version: "1.0.0"}
	row := database.SweepDecision{ID: 1, Revision: 2, Evidence: f, Observed: true}
	entry := &apiv0.ServerResponse{
		Server: apiv0.ServerJSON{Name: f.Server, Version: f.Version, Schema: model.CurrentSchemaURL, Description: "Example listing",
			Packages: []model.Package{{RegistryType: "npm", Identifier: "demo", Version: f.PackageVersion, Transport: model.Transport{Type: model.TransportTypeStdio}}}},
		Meta: apiv0.ResponseMeta{Official: &apiv0.RegistryExtensions{Status: model.StatusActive, UpdatedAt: now}},
	}
	fixture := verificationFixture{entry}
	v := sweepVerifier{cfg: &config.Config{}, listings: fixture, check: fixture}
	preview := func(recommendation, rule string) *database.SweepApproval {
		t.Helper()
		row.Recommendation = recommendation
		d := v.verify(t.Context(), row, now)
		require.Equal(t, recommendation, d.Recommendation)
		d.Rule = rule
		raw, err := json.Marshal(database.SweepApproval{ObservedAt: now, Actions: []database.ApprovalAction{{Finding: row, Decision: d}}})
		require.NoError(t, err)
		var saved database.SweepApproval
		require.NoError(t, json.Unmarshal(raw, &saved))
		require.True(t, v.recheckApproval(t.Context(), &saved))
		return &saved
	}
	hold := preview(previewHold, database.RuleBroken)
	entry.Meta.Official.UpdatedAt = now.Add(-time.Second)
	require.False(t, v.recheckApproval(t.Context(), hold))
	entry.Meta.Official.UpdatedAt = now
	remote := model.Transport{Type: model.TransportTypeStreamableHTTP, URL: "https://example.com/mcp"}
	entry.Server.Remotes = []model.Transport{remote}
	require.False(t, v.recheckApproval(t.Context(), hold))
	v.hosted = malware.HostedEvidence{malware.HostedKey(f.Server, f.Version, now, 0, remote): {Status: 200, Protocol: "2025-11-25"}}
	edit := preview(previewEdit, database.RuleRemove)
	v.hosted = nil
	require.False(t, v.recheckApproval(t.Context(), edit))
	check := &database.DismissalPreview{Reason: "No longer listed", Evidence: f}
	v.dismiss = func(context.Context, int64, int64) (*database.DismissalPreview, error) { return check, nil }
	dismiss := preview(previewDismiss, database.RuleDismiss)
	check.Reason = ""
	require.False(t, v.recheckApproval(t.Context(), dismiss))
}
