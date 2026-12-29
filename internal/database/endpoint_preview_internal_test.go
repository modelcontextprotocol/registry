package database

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/modelcontextprotocol/registry/internal/malware"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

func TestEndpointWatchLifecycle(t *testing.T) {
	ctx := t.Context()
	db := NewTestDB(t).(*PostgreSQL)
	before, err := db.AutomationPolicy(ctx)
	require.NoError(t, err)
	const url = "https://one.example.org/mcp"
	listing := apiv0.ServerJSON{Name: "org.example/one", Version: "1.0.0", Remotes: []model.Transport{{URL: url}}}
	now := time.Now().UTC().Truncate(time.Microsecond).Add(987 * time.Nanosecond)
	meta := &apiv0.RegistryExtensions{Status: model.StatusActive, PublishedAt: now, UpdatedAt: now, StatusChangedAt: now}
	_, err = db.CreateServer(ctx, nil, &listing, meta)
	require.NoError(t, err)
	in := EndpointRequest{Server: listing.Name, Version: listing.Version, Incident: 2048, Days: 1, Reason: "confirmed"}
	p, err := db.PreviewEndpoint(ctx, in, "moderator")
	require.NoError(t, err)
	in.Revision = p.Revision
	_, err = db.SetServerStatus(ctx, nil, listing.Name, listing.Version, model.StatusDeleted, nil, true)
	require.NoError(t, err)
	_, err = db.PreviewEndpoint(ctx, in, "moderator")
	require.ErrorIs(t, err, ErrAlreadyExists)
	in.Revision = ""
	p, err = db.PreviewEndpoint(ctx, in, "moderator")
	require.NoError(t, err)
	require.Equal(t, "historical", p.Matches[0].Recommendation)
	in.Revision = p.Revision
	p, err = db.PreviewEndpoint(ctx, in, "moderator")
	require.NoError(t, err)
	matches := func() []EndpointMatch {
		t.Helper()
		d, err := db.EndpointIncidents(ctx)
		require.NoError(t, err)
		return d.Incidents["2048"][0].Matches
	}
	require.Empty(t, matches())
	_, err = db.SetAllVersionsStatus(ctx, nil, listing.Name, model.StatusActive, nil, true)
	require.NoError(t, err)
	require.Len(t, matches(), 1)
	require.Equal(t, "status", matches()[0].Source)
	stale := matches()[0].UpdatedAt
	listing.Remotes[0].URL = "https://other.example.org/mcp"
	_, err = db.UpdateServer(ctx, nil, listing.Name, listing.Version, &listing)
	require.NoError(t, err)
	require.Empty(t, matches())
	listing.Remotes[0].URL = "https://ONE.example.org:443/mcp"
	_, err = db.UpdateServer(ctx, nil, listing.Name, listing.Version, &listing)
	require.NoError(t, err)
	require.Len(t, matches(), 1)
	require.Equal(t, "edit", matches()[0].Source)
	require.True(t, matches()[0].Exact)
	report := malware.Submission{ObservedAt: time.Now(), Report: malware.Report{Complete: true, Versions: 1}, Endpoints: &malware.EndpointReport{Scanned: 1, Candidates: []malware.EndpointCandidate{{Server: listing.Name, Version: listing.Version, UpdatedAt: stale}}}}
	require.NoError(t, db.RecordSweep(ctx, report))
	plan, err := db.LatestSweepPreview(ctx)
	require.NoError(t, err)
	require.Zero(t, plan.Endpoints.Rechecked)
	require.Empty(t, plan.Decisions)

	listing.Name = "org.example/another"
	rollback := errors.New("rollback")
	err = db.InTransaction(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := db.CreateServer(ctx, tx, &listing, meta)
		require.NoError(t, err)
		return rollback
	})
	require.ErrorIs(t, err, rollback)
	require.Len(t, matches(), 1)
	_, err = db.CreateServer(ctx, nil, &listing, meta)
	require.NoError(t, err)
	require.Len(t, matches(), 2)
	_, err = db.pool.Exec(ctx, "UPDATE endpoint_watches SET expires_at=now() WHERE id=$1", p.WatchID)
	require.NoError(t, err)
	d, err := db.EndpointIncidents(ctx)
	require.NoError(t, err)
	require.Empty(t, d.Incidents)
	cache, err := db.SweepCache(ctx)
	require.NoError(t, err)
	require.Empty(t, cache.EndpointHints)
	after, err := db.AutomationPolicy(ctx)
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestEndpointRecommendations(t *testing.T) {
	now := time.Now()
	m := EndpointMatch{Status: model.StatusActive, Exact: true, Remotes: 1, Packages: 1}
	m.recommend(1)
	require.Equal(t, review, m.Recommendation)
	m.VerifiedAt = &now
	m.recommend(1)
	require.Equal(t, wouldRemove, m.Recommendation)
	now = now.Add(-24 * time.Hour)
	m.recommend(1)
	require.Equal(t, review, m.Recommendation)
	m.Packages = 0
	m.recommend(101)
	require.Equal(t, review, m.Recommendation)
	m.Remotes = 2
	m.recommend(1)
	require.Equal(t, review, m.Recommendation)
	m.Remotes = 1
	m.Website = true
	m.recommend(1)
	require.Equal(t, review, m.Recommendation)
	m.Website = false
	m.LastAction = "restore"
	m.recommend(1)
	require.Equal(t, review, m.Recommendation)
}

func TestEndpointRegistrationRaceAndPreviewFailure(t *testing.T) {
	ctx := t.Context()
	db := NewTestDB(t).(*PostgreSQL)
	now := time.Now().UTC().Truncate(time.Microsecond)
	listing := apiv0.ServerJSON{Name: "org.example/one", Version: "1.0.0", Remotes: []model.Transport{{URL: "https://one.example.org/mcp"}}}
	meta := &apiv0.RegistryExtensions{Status: model.StatusActive, PublishedAt: now, UpdatedAt: now, StatusChangedAt: now}
	_, err := db.CreateServer(ctx, nil, &listing, meta)
	require.NoError(t, err)
	in := EndpointRequest{Server: listing.Name, Version: listing.Version, Incident: 2048, Days: 1, Reason: "confirmed"}
	p, err := db.PreviewEndpoint(ctx, in, "moderator")
	require.NoError(t, err)
	in.Revision = p.Revision
	// The second publication starts before registration and commits after it.
	listing.Name = "org.example/two"
	err = db.InTransaction(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := db.CreateServer(ctx, tx, &listing, meta); err != nil {
			return err
		}
		_, err := db.PreviewEndpoint(ctx, in, "moderator")
		return err
	})
	require.NoError(t, err)
	d, err := db.EndpointIncidents(ctx)
	require.NoError(t, err)
	require.Len(t, d.Incidents["2048"][0].Matches, 1)
	report := malware.Submission{ObservedAt: time.Now(), Report: malware.Report{Complete: true, Versions: 2}, Endpoints: &malware.EndpointReport{Scanned: 2, Candidates: []malware.EndpointCandidate{{Server: listing.Name, Version: listing.Version, UpdatedAt: now}}}}
	require.NoError(t, db.RecordSweep(ctx, report))
	d, err = db.EndpointIncidents(ctx)
	require.NoError(t, err)
	require.Len(t, d.Incidents["2048"][0].Matches, 2)
	plan, err := db.LatestSweepPreview(ctx)
	require.NoError(t, err)
	require.NotNil(t, plan.Endpoints)
	require.Equal(t, 1, plan.Endpoints.NewExact["2048"])
	// Simulate unavailable preview storage inside this isolated test database.
	_, err = db.pool.Exec(ctx, "ALTER TABLE endpoint_matches RENAME TO unavailable_matches")
	require.NoError(t, err)
	listing.Name = "org.example/three"
	err = db.InTransaction(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := db.CreateServer(ctx, tx, &listing, meta)
		return err
	})
	require.NoError(t, err)
	saved, err := db.GetServerByNameAndVersion(ctx, nil, listing.Name, listing.Version, false)
	require.NoError(t, err)
	require.Equal(t, model.StatusActive, saved.Meta.Official.Status)
	report.ObservedAt = report.ObservedAt.Add(time.Minute)
	require.NoError(t, db.RecordSweep(ctx, report))
	plan, err = db.LatestSweepPreview(ctx)
	require.NoError(t, err)
	require.Nil(t, plan.Endpoints)
	require.True(t, plan.ObservedAt.Equal(report.ObservedAt))
}
