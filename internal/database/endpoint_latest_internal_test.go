package database

import (
	"fmt"
	"testing"
	"time"

	"github.com/modelcontextprotocol/registry/internal/malware"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/require"
)

func TestLatestChangePreservesEndpointHoldLimit(t *testing.T) {
	ctx := t.Context()
	db := NewTestDB(t).(*PostgreSQL)
	in, target, at := watchFixture(t, db)
	// Only target has a single installation option. All 101 count toward the limit.
	other := target
	other.WebsiteURL = "https://example.org/setup"
	candidates := []malware.EndpointCandidate{{Server: target.Name, Version: target.Version, UpdatedAt: at}}
	for i := range 100 {
		other.Name = fmt.Sprintf("org.example/other-%03d", i)
		_, err := db.CreateServer(ctx, nil, &other, &apiv0.RegistryExtensions{
			Status: model.StatusActive, UpdatedAt: at, PublishedAt: at, StatusChangedAt: at, IsLatest: true,
		})
		require.NoError(t, err)
		candidates = append(candidates, malware.EndpointCandidate{Server: other.Name, Version: other.Version, UpdatedAt: at})
	}
	setWatchMode(t, db, in)
	s := malware.Submission{
		ObservedAt: time.Now().UTC(), CheckedPackages: true,
		Report:    malware.Report{Complete: true, Versions: 102, Packages: 1},
		Endpoints: &malware.EndpointReport{Scanned: len(candidates), Candidates: candidates},
	}
	require.NoError(t, db.RecordSweep(ctx, s))
	preview, err := db.LatestSweepPreview(ctx)
	require.NoError(t, err)
	require.Len(t, preview.Endpoints.Holds, 1)
	// A different listing loses latest between the sweep and verification.
	require.NoError(t, db.UnmarkAsLatest(ctx, nil, other.Name))
	dashboard, err := db.EndpointIncidents(ctx)
	require.NoError(t, err)
	require.Equal(t, 101, dashboard.Incidents["2048"][0].Total)
	v := &SweepVerification{ObservedAt: s.ObservedAt, Policy: SweepPolicy{MaxHolds: 20, MaxEdits: 100}}
	require.NoError(t, db.SaveSweepVerification(ctx, v, onlyVersion))
	require.Zero(t, v.Applied)
	require.True(t, v.NeedsAttention)
}

func TestEndpointMatchAfterLatestRefresh(t *testing.T) {
	ctx := t.Context()
	db := NewTestDB(t).(*PostgreSQL)
	in, l, _ := watchFixture(t, db)
	require.NoError(t, db.UnmarkAsLatest(ctx, nil, l.Name))
	entry, err := db.GetServerByNameAndVersion(ctx, nil, l.Name, l.Version, false)
	require.NoError(t, err)
	s := malware.Submission{
		ObservedAt: time.Now().UTC(), Report: malware.Report{Complete: true, Versions: 1},
		Endpoints: &malware.EndpointReport{Scanned: 1, Candidates: []malware.EndpointCandidate{
			{Server: l.Name, Version: l.Version, UpdatedAt: entry.Meta.Official.UpdatedAt},
		}},
	}
	require.NoError(t, db.RecordSweep(ctx, s))
	preview, err := db.LatestSweepPreview(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, preview.Endpoints.Rechecked)
	require.Empty(t, preview.Endpoints.NewExact)
	check := func(want int) {
		t.Helper()
		p, err := db.EndpointMode(ctx, in, "admin")
		require.NoError(t, err)
		require.Equal(t, want, p.Watch.Total)
	}
	check(1)
	require.NoError(t, db.SetLatestVersion(ctx, nil, l.Name, l.Version))
	check(1)
	l.Remotes[0].URL = "https://other.example.org/mcp"
	_, err = db.UpdateServer(ctx, nil, l.Name, l.Version, &l)
	require.NoError(t, err)
	check(0)
}
