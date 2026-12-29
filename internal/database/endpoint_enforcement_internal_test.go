package database

import (
	"testing"
	"time"

	"github.com/modelcontextprotocol/registry/internal/malware"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/require"
)

func watchFixture(t *testing.T, db *PostgreSQL) (EndpointModeRequest, apiv0.ServerJSON, time.Time) {
	t.Helper()
	ctx := t.Context()
	at := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Hour)
	l := apiv0.ServerJSON{Name: "org.example/incident", Version: "1.0.0", Remotes: []model.Transport{{URL: "https://example.org/mcp"}}}
	_, err := db.CreateServer(ctx, nil, &l, &apiv0.RegistryExtensions{Status: model.StatusActive, PublishedAt: at, UpdatedAt: at, StatusChangedAt: at, IsLatest: true})
	require.NoError(t, err)
	in := EndpointRequest{Server: l.Name, Version: l.Version, Incident: 2048, Reason: "confirmed", Days: 90}
	p, err := db.PreviewEndpoint(ctx, in, "admin")
	require.NoError(t, err)
	in.Revision = p.Revision
	p, err = db.PreviewEndpoint(ctx, in, "admin")
	require.NoError(t, err)
	return EndpointModeRequest{WatchID: p.WatchID, Enforce: true, Reason: "confirmed exact endpoint"}, l, at
}

func setWatchMode(t *testing.T, db *PostgreSQL, in EndpointModeRequest) {
	t.Helper()
	p, err := db.EndpointMode(t.Context(), in, "admin")
	require.NoError(t, err)
	require.False(t, p.Applied)
	in.Revision = p.Revision
	_, err = db.EndpointMode(t.Context(), in, "different")
	require.ErrorIs(t, err, ErrAlreadyExists)
	p, err = db.EndpointMode(t.Context(), in, "admin")
	require.NoError(t, err)
	require.True(t, p.Applied)
	require.Equal(t, in.Enforce, p.Watch.Enforcing)
	_, err = db.EndpointMode(t.Context(), in, "admin")
	require.ErrorIs(t, err, ErrAlreadyExists)
}

func TestEndpointEnforcementWritePaths(t *testing.T) {
	db := NewTestDB(t).(*PostgreSQL)
	ctx := t.Context()
	in, l, at := watchFixture(t, db)
	meta := &apiv0.RegistryExtensions{Status: model.StatusActive, UpdatedAt: at, PublishedAt: at, StatusChangedAt: at}
	p, err := db.EndpointMode(ctx, in, "admin")
	require.NoError(t, err)
	other := l
	other.Name = "org.other/second"
	_, err = db.CreateServer(ctx, nil, &other, meta)
	require.NoError(t, err)
	stale := in
	stale.Revision = p.Revision
	_, err = db.EndpointMode(ctx, stale, "admin")
	require.ErrorIs(t, err, ErrAlreadyExists)
	_, err = db.SetServerStatus(ctx, nil, other.Name, other.Version, model.StatusDeleted, nil, false)
	require.NoError(t, err)
	setWatchMode(t, db, in)
	_, err = db.SetServerStatus(ctx, nil, other.Name, other.Version, model.StatusActive, nil, true)
	require.ErrorIs(t, err, ErrEndpointBlocked)
	_, err = db.SetAllVersionsStatus(ctx, nil, other.Name, model.StatusActive, nil, true)
	require.ErrorIs(t, err, ErrEndpointBlocked)
	_, err = db.GetServerByNameAndVersion(ctx, nil, other.Name, other.Version, false)
	require.ErrorIs(t, err, ErrNotFound)
	other.Name = "org.other/third"
	other.Remotes = []model.Transport{{URL: "https://other.example.org/free"}, {URL: "https://EXAMPLE.org:443/mcp"}}
	_, err = db.CreateServer(ctx, nil, &other, meta)
	require.ErrorIs(t, err, ErrEndpointBlocked)
	other.Remotes[1].URL = "https://example.org/mcp?other=tenant"
	_, err = db.CreateServer(ctx, nil, &other, meta)
	require.NoError(t, err)
	other.Remotes[1].URL = "https://example.org/mcp"
	_, err = db.UpdateServer(ctx, nil, other.Name, other.Version, &other)
	require.ErrorIs(t, err, ErrEndpointBlocked)
	actual, err := db.GetServerByNameAndVersion(ctx, nil, other.Name, other.Version, false)
	require.NoError(t, err)
	require.Equal(t, "https://example.org/mcp?other=tenant", actual.Server.Remotes[1].URL)
	l.Remotes = nil
	_, err = db.UpdateServer(ctx, nil, l.Name, l.Version, &l)
	require.NoError(t, err)
	in.Enforce = false
	setWatchMode(t, db, in)
	_, err = db.UpdateServer(ctx, nil, other.Name, other.Version, &other)
	require.NoError(t, err)
}

func TestEndpointHoldsUseSharedAuditAndUndo(t *testing.T) {
	db := NewTestDB(t).(*PostgreSQL)
	ctx := t.Context()
	in, l, at := watchFixture(t, db)
	setWatchMode(t, db, in)
	s := malware.Submission{CheckedPackages: true, Report: malware.Report{Complete: true, Versions: 2, Packages: 1}, Endpoints: &malware.EndpointReport{Scanned: 1, Candidates: []malware.EndpointCandidate{{Server: l.Name, Version: l.Version, UpdatedAt: at}}}}
	run := func(limit int) *SweepPreview {
		t.Helper()
		s.ObservedAt = time.Now().UTC()
		require.NoError(t, db.RecordSweep(ctx, s))
		v := &SweepVerification{ObservedAt: s.ObservedAt, Policy: SweepPolicy{MaxHolds: limit, MaxEdits: 100}}
		require.NoError(t, db.SaveSweepVerification(ctx, v, onlyVersion))
		p, err := db.LatestSweepPreview(ctx)
		require.NoError(t, err)
		return p
	}
	p := run(0)
	require.Len(t, p.Endpoints.Holds, 1)
	require.Zero(t, p.Verification.Applied)
	require.True(t, p.Verification.NeedsAttention)
	p = run(20)
	require.Equal(t, 1, p.Verification.Applied)
	id := p.Endpoints.Holds[0].ActionID
	require.Positive(t, id)
	_, err := db.GetServerByNameAndVersion(ctx, nil, l.Name, l.Version, false)
	require.ErrorIs(t, err, ErrNotFound)
	require.ErrorIs(t, db.UndoAutomation(ctx, id, "admin", "disputed", onlyVersion), ErrEndpointBlocked)
	require.NoError(t, db.RevokeEndpoint(ctx, in.WatchID, "admin", "disputed"))
	require.NoError(t, db.UndoAutomation(ctx, id, "admin", "cleared", onlyVersion))
	entry, err := db.GetServerByNameAndVersion(ctx, nil, l.Name, l.Version, false)
	require.NoError(t, err)
	require.Equal(t, l.Remotes, entry.Server.Remotes)
	history, err := db.ModerationHistory(ctx, 0, 0, 20)
	require.NoError(t, err)
	require.Equal(t, "automation-undo", history[0].Action)
}

func TestEndpointHoldRequiresCurrentWatchAndUnpausedPolicy(t *testing.T) {
	for _, mode := range []string{"pause", "disable", "toggle", "revoke", "incomplete", "omitted"} {
		t.Run(mode, func(t *testing.T) {
			db := NewTestDB(t).(*PostgreSQL)
			ctx := t.Context()
			in, l, at := watchFixture(t, db)
			setWatchMode(t, db, in)
			s := malware.Submission{ObservedAt: time.Now().UTC(), CheckedPackages: true, Report: malware.Report{Complete: mode != "incomplete", Versions: 2, Packages: 1}, Endpoints: &malware.EndpointReport{Scanned: 2, Candidates: []malware.EndpointCandidate{{Server: l.Name, Version: l.Version, UpdatedAt: at}}}}
			if mode == "omitted" {
				s.Endpoints.Omitted = 1
			}
			require.NoError(t, db.RecordSweep(ctx, s))
			switch mode {
			case "pause":
				p, err := db.AutomationPolicy(ctx)
				require.NoError(t, err)
				_, err = db.SetAutomationRule(ctx, p.Revision, RulePause, true, "admin", "incident")
				require.NoError(t, err)
				l.Version = "1.0.1"
				_, err = db.CreateServer(ctx, nil, &l, &apiv0.RegistryExtensions{Status: model.StatusActive, UpdatedAt: at, PublishedAt: at, StatusChangedAt: at})
				require.NoError(t, err)
			case "disable", "toggle":
				in.Enforce = false
				setWatchMode(t, db, in)
				if mode == "toggle" {
					in.Enforce = true
					setWatchMode(t, db, in)
				}
			case "revoke":
				require.NoError(t, db.RevokeEndpoint(ctx, in.WatchID, "admin", "cleared"))
			}
			v := &SweepVerification{ObservedAt: s.ObservedAt, Policy: SweepPolicy{MaxHolds: 20, MaxEdits: 100}}
			require.NoError(t, db.SaveSweepVerification(ctx, v, onlyVersion))
			require.Zero(t, v.Applied)
			_, err := db.GetServerByNameAndVersion(ctx, nil, l.Name, "1.0.0", false)
			require.NoError(t, err)
		})
	}
}

func TestOnlyExactSingleOptionCanBeHeld(t *testing.T) {
	now := time.Now()
	remote := model.Transport{URL: "https://example.org/mcp"}
	_, key := malware.EndpointIdentity(remote.URL)
	rules := []endpointRule{{ID: 1, Fingerprint: key, Revision: 2, Enforcing: true, ChangedAt: now.Add(-time.Hour)}}
	var listings []endpointListing
	for _, l := range []apiv0.ServerJSON{
		{Name: "exact", Remotes: []model.Transport{remote}},
		{Name: "package", Remotes: []model.Transport{remote}, Packages: []model.Package{{Identifier: "fallback"}}},
		{Name: "website", Remotes: []model.Transport{remote}, WebsiteURL: "https://example.org/setup"},
		{Name: "remote", Remotes: []model.Transport{remote, remote}},
		{Name: "tenant", Remotes: []model.Transport{{URL: "https://example.org/other"}}},
	} {
		listings = append(listings, endpointListing{Listing: l, Updated: now})
	}
	s := EndpointSummary{Candidates: len(listings), Rechecked: len(listings)}
	s.selectHolds(rules, listings, now.Add(-2*time.Hour))
	require.Empty(t, s.Holds)
	s.selectHolds(rules, listings, now)
	require.Len(t, s.Holds, 1)
	require.Equal(t, "exact", s.Holds[0].Server)
}
