package database

import (
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/registry/internal/malware"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/require"
)

func TestOAuthRepeatNeverEnforces(t *testing.T) {
	s, rows := previewFixture(1)
	r := &rows[0]
	now := *r.UpdatedAt
	remote := model.Transport{Type: model.TransportTypeStreamableHTTP, URL: "https://mcp.example.com/"}
	r.Listing.Remotes = []model.Transport{remote}
	key := malware.HostedKey(r.Evidence.Server, r.Evidence.Version, now, 0, remote)
	s.Hosted = malware.HostedEvidence{key: {Status: 401}}
	proof := malware.OAuthEvidence{Publisher: true, Continuity: true, Authenticated: true, Discovery: strings.Repeat("a", 64)}
	s.OAuth = map[string]malware.OAuthEvidence{key: proof}
	first := buildPreview(s, nil, rows)
	require.NotNil(t, first.Decisions[0].OAuth)
	require.False(t, first.Decisions[0].OAuth.Repeated)
	s.ObservedAt = now.Add(8 * time.Hour)
	second := buildPreview(s, &first, rows)
	require.True(t, second.Decisions[0].OAuth.Repeated)
	first.Verification = &SweepVerification{Paused: []string{"verification timed out"}}
	require.False(t, buildPreview(s, &first, rows).Decisions[0].OAuth.Repeated)
	first.Verification = nil
	entry := &apiv0.ServerResponse{Server: *r.Listing}
	entry.Server.Name = r.Evidence.Server
	entry.Server.Version = r.Evidence.Version
	entry.Meta.Official = &apiv0.RegistryExtensions{Status: model.StatusActive, UpdatedAt: now}
	status, protocols := HostedResults(entry, s.Hosted)
	require.Equal(t, []int{401}, status)
	require.Empty(t, protocols)
	require.Empty(t, ruleFor(second.Decisions[0], VerifiedDecision{Recommendation: review}))
	s.ObservedAt = now.Add(37 * time.Hour)
	require.False(t, buildPreview(s, &first, rows).Decisions[0].OAuth.Repeated)
	s.ObservedAt = now.Add(8 * time.Hour)
	proof.Discovery = strings.Repeat("b", 64)
	s.OAuth[key] = proof
	require.False(t, buildPreview(s, &first, rows).Decisions[0].OAuth.Repeated)
	s.OAuth[key] = first.Decisions[0].OAuth.Evidence
	r.Revision++
	require.False(t, buildPreview(s, &first, rows).Decisions[0].OAuth.Repeated)
	r.Revision--
	r.Listing.Remotes[0].URL += "changed"
	require.Nil(t, buildPreview(s, &first, rows).Decisions[0].OAuth)
}

func TestOAuthPreviewPersistsWithoutApplying(t *testing.T) {
	ctx := t.Context()
	db := NewTestDB(t).(*PostgreSQL)
	enableCleanup(t, db)
	s, rows := previewFixture(1)
	now := time.Now().UTC().Truncate(time.Microsecond)
	first := now.Add(-8 * time.Hour)
	listing := rows[0].Listing
	listing.Name, listing.Version = rows[0].Evidence.Server, rows[0].Evidence.Version
	listing.Remotes = []model.Transport{{Type: model.TransportTypeStreamableHTTP, URL: "https://mcp.example.com/"}}
	_, err := db.CreateServer(ctx, nil, listing, &apiv0.RegistryExtensions{Status: model.StatusActive, PublishedAt: first, UpdatedAt: first, StatusChangedAt: first, IsLatest: true})
	require.NoError(t, err)
	key := malware.HostedKey(listing.Name, listing.Version, first, 0, listing.Remotes[0])
	s.Hosted = malware.HostedEvidence{key: {Status: 401}}
	s.OAuth = map[string]malware.OAuthEvidence{key: {Publisher: true, Continuity: true, Authenticated: true, Discovery: strings.Repeat("a", 64)}}
	for _, at := range []time.Time{first, now} {
		s.ObservedAt = at
		require.NoError(t, db.RecordSweep(ctx, s))
	}
	plan, err := db.LatestSweepPreview(ctx)
	require.NoError(t, err)
	require.Len(t, plan.Decisions, 1)
	d := plan.Decisions[0]
	require.Equal(t, wouldRemove, d.Recommendation)
	require.NotNil(t, d.OAuth)
	require.True(t, d.OAuth.Repeated)
	// Even a mistaken removal recommendation cannot use OAuth as a public handshake.
	verification := &SweepVerification{ObservedAt: now, Policy: SweepPolicy{MaxEdits: 100}, Decisions: []VerifiedDecision{{
		ID: d.ID, Revision: d.Revision, Server: listing.Name, Version: listing.Version, ListingUpdatedAt: &first, Recommendation: wouldRemove, RemovalRevision: "verified", HostedStatus: []int{401},
	}}}
	require.NoError(t, db.SaveSweepVerification(ctx, verification, onlyVersion))
	require.Positive(t, verification.RunID)
	require.Zero(t, verification.Applied)
	require.Zero(t, verification.Decisions[0].ActionID)
	live, err := db.GetServerByNameAndVersion(ctx, nil, listing.Name, listing.Version, false)
	require.NoError(t, err)
	require.Equal(t, listing.Packages, live.Server.Packages)
	require.Equal(t, listing.Remotes, live.Server.Remotes)
}
