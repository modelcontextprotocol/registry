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

func TestRepositoryPreviewNeverPromotesFindings(t *testing.T) {
	db := NewTestDB(t).(*PostgreSQL)
	ctx := t.Context()
	at := time.Now().UTC().Truncate(time.Microsecond).Add(-72 * time.Hour)
	image := model.Package{RegistryType: "oci", Identifier: "ghcr.io/acme/tool:one"}
	l := apiv0.ServerJSON{Name: "org.example/incident", Version: "1.0", Packages: []model.Package{image}}
	_, err := db.CreateServer(ctx, nil, &l, &apiv0.RegistryExtensions{Status: model.StatusActive, PublishedAt: at, UpdatedAt: at, StatusChangedAt: at})
	require.NoError(t, err)
	missing := malware.RepositoryCheck{Server: l.Name, Version: l.Version, UpdatedAt: at, Kind: "oci", Identifier: image.Identifier, State: "publicly-unavailable", Corroborated: true, RepositoryStatus: 404, ManifestStatus: 404}
	run := func(hour int, o malware.RepositoryCheck, complete bool) malware.RepositoryCheck {
		t.Helper()
		s := malware.Submission{ObservedAt: at.Add(time.Duration(hour) * time.Hour), CheckedPackages: true,
			Report:       malware.Report{Complete: complete, Versions: 1, Packages: 1},
			Coverage:     &malware.Coverage{Ecosystems: map[string]*malware.Counts{"oci": {Total: 100, Inconclusive: 1}}},
			Repositories: &malware.RepositoryReport{Checks: []malware.RepositoryCheck{o}}}
		require.NoError(t, db.RecordSweep(ctx, s))
		p, err := db.LatestSweepPreview(ctx)
		require.NoError(t, err)
		require.Empty(t, p.Decisions)
		require.NotNil(t, p.Repositories)
		require.Len(t, p.Repositories.Checks, 1)
		return p.Repositories.Checks[0]
	}
	require.False(t, run(1, missing, true).Confirmed)
	require.False(t, run(2, missing, true).Confirmed)
	require.False(t, run(10, missing, false).Confirmed)
	require.False(t, run(18, missing, true).Confirmed)
	decision := run(26, missing, true)
	require.True(t, decision.Confirmed)
	require.Equal(t, wouldHold, decision.Recommendation)
	unknown := missing
	unknown.State = "access-denied"
	unknown.Corroborated = false
	unknown.ManifestStatus = 403
	require.False(t, run(34, unknown, true).Confirmed)
	require.False(t, run(42, unknown, true).Confirmed)
	good := missing
	good.State = "visible"
	good.Corroborated = false
	good.Owner = "owner-A"
	require.Equal(t, "reappeared", run(50, good, true).Change)
	good.Owner = "owner-B"
	require.Equal(t, "owner-changed", run(58, good, true).Change)
	good.UpdatedAt = at.Add(time.Minute)
	require.Equal(t, repoStale, run(66, good, true).Recommendation)
	entry, err := db.GetServerByNameAndVersion(ctx, nil, l.Name, l.Version, false)
	require.NoError(t, err)
	require.Equal(t, model.StatusActive, entry.Meta.Official.Status)
}

func TestSourceContinuity(t *testing.T) {
	h := repositoryHistory{}
	now := time.Now()
	o := malware.RepositoryCheck{Kind: "github", Identifier: "old/app", State: "visible", Canonical: "new/app", Owner: "a", Identity: "x"}
	h.compare(&o, now)
	require.Equal(t, "owner-transfer", o.Change)
	o.Change = ""
	h.compare(&o, now)
	require.Empty(t, o.Change)
	o.Owner = "b"
	h.compare(&o, now)
	require.Equal(t, "owner-changed", o.Change)
	o.Identity = "y"
	h.compare(&o, now)
	require.Equal(t, "identity-changed", o.Change)
}

func TestImageNameReappearsUnderAnotherTag(t *testing.T) {
	h := repositoryHistory{}
	lost := malware.RepositoryCheck{Kind: "oci", Identifier: "ghcr.io/acme/app:1", State: "publicly-unavailable", Corroborated: true}
	h.compare(&lost, time.Now())
	back := malware.RepositoryCheck{Kind: "oci", Identifier: "ghcr.io/acme/app:2", State: "visible"}
	h.compare(&back, time.Now())
	require.Equal(t, "reappeared", back.Change)
	require.False(t, back.Confirmed)
}

func TestRepositoryAlternativesRequireLiveProof(t *testing.T) {
	o := malware.RepositoryCheck{Kind: "oci", State: "publicly-unavailable", Confirmed: true, Recommendation: review}
	l := apiv0.ServerJSON{Packages: []model.Package{{RegistryType: "oci"}}}
	inspectAlternatives(&o, l, true, nil)
	require.Equal(t, review, o.Recommendation)
	remote := model.Transport{Type: model.TransportTypeStreamableHTTP, URL: "https://example.org/mcp"}
	l.Remotes = []model.Transport{remote}
	inspectAlternatives(&o, l, false, nil)
	require.Equal(t, review, o.Recommendation)
	hosted := malware.HostedEvidence{malware.HostedKey(o.Server, o.Version, o.UpdatedAt, 0, remote): {Status: 200, Protocol: malware.ProbeProtocol}}
	l.WebsiteURL = "https://example.org/setup"
	inspectAlternatives(&o, l, false, hosted)
	require.Equal(t, review, o.Recommendation)
	l.WebsiteURL = ""
	inspectAlternatives(&o, l, true, hosted)
	require.Equal(t, wouldRemove, o.Recommendation)
}

func TestGitHubUsernameEvidence(t *testing.T) {
	owner := malware.GitHubOwnerKey(17)
	move := malware.RepositoryCheck{Kind: githubSource, Identifier: "old/app", Canonical: "new/app",
		State: "visible", RepositoryStatus: 200, Owner: owner, Identity: "repository"}
	bound := sourceBinding{id: 17, verified: true}
	previous := repoBaseline{Canonical: move.Identifier, Identity: move.Identity, Owner: owner, Seen: 1}
	for _, tc := range []struct {
		name     string
		baseline repoBaseline
		binding  sourceBinding
		want     string
	}{
		{"prior direct observation", previous, sourceBinding{}, githubUsernameChanged},
		{"verified account", repoBaseline{}, bound, githubUsernameChanged},
		{"no prior evidence", repoBaseline{}, sourceBinding{}, "owner-transfer"},
		{"cutover alone", repoBaseline{}, sourceBinding{id: 17}, "owner-transfer"},
		{"namespace mismatch", previous, sourceBinding{id: 18, verified: true}, namespaceOwnerMismatch},
		{"other publisher", repoBaseline{Owner: "other"}, bound, "owner-changed"},
		{"recreated repository", repoBaseline{Identity: "different"}, bound, repoIdentityChanged},
		{"unresolved risk", repoBaseline{RiskAt: 1}, bound, "owner-transfer"},
		{"previously inaccessible", repoBaseline{Unavailable: true}, bound, "owner-transfer"},
		{"different redirect", repoBaseline{Canonical: "third/app", Identity: move.Identity, Owner: owner}, sourceBinding{}, "owner-transfer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := repositoryHistory{move.Key(): tc.baseline}
			o := move
			h.compareListing(&o, time.Now(), apiv0.ServerJSON{Repository: &model.Repository{}}, tc.binding)
			require.Equal(t, tc.want, o.Change)
		})
	}
	for _, change := range []func(*malware.RepositoryCheck){
		func(o *malware.RepositoryCheck) { o.Canonical = "new/other" },
		func(o *malware.RepositoryCheck) { o.RepositoryStatus = 403 },
		func(o *malware.RepositoryCheck) { o.Owner = "" },
		func(o *malware.RepositoryCheck) { o.Identity = "" },
	} {
		o := move
		change(&o)
		require.False(t, previous.sameAccount(o, bound))
	}
	h := repositoryHistory{}
	h.compareListing(&move, time.Now(), apiv0.ServerJSON{Repository: &model.Repository{ID: "123"}}, bound)
	require.Equal(t, repoIdentityChanged, move.Change)
}

func TestUsernamePreviewOnFirstSample(t *testing.T) {
	db := NewTestDB(t).(*PostgreSQL)
	ctx := t.Context()
	enableCleanup(t, db)
	at := time.Now().UTC().Truncate(time.Microsecond).Add(-24 * time.Hour)
	const name = "io.github.OldName/tool"
	l := apiv0.ServerJSON{Name: name, Version: "1.0.0", Repository: &model.Repository{Source: githubSource, URL: "https://github.com/OldName/tool"}}
	_, err := db.CreateServer(ctx, nil, &l, &apiv0.RegistryExtensions{Status: model.StatusActive, PublishedAt: at, UpdatedAt: at, StatusChangedAt: at, IsLatest: true})
	require.NoError(t, err)
	_, err = db.pool.Exec(ctx, "INSERT INTO github_namespace_owners(namespace,owner_id) VALUES ('io.github.oldname',17)")
	require.NoError(t, err)
	o := malware.RepositoryCheck{Kind: githubSource, Server: name, Version: l.Version, UpdatedAt: at, Identifier: "oldname/tool", Canonical: "newname/tool",
		State: "visible", RepositoryStatus: 200, Owner: malware.GitHubOwnerKey(17), Identity: strings.Repeat("a", 64)}
	run := func(hour int, safety *malware.SweepSafety) *SweepPreview {
		t.Helper()
		s := malware.Submission{ObservedAt: at.Add(time.Duration(hour) * time.Hour), CheckedPackages: true, Safety: safety,
			Report:       malware.Report{Complete: true, Versions: 1, Packages: 1},
			Coverage:     &malware.Coverage{Ecosystems: map[string]*malware.Counts{"oci": {Total: 1}}},
			Repositories: &malware.RepositoryReport{SourceTotal: 1, SourceChecked: 1, Checks: []malware.RepositoryCheck{o}}}
		require.NoError(t, db.RecordSweep(ctx, s))
		p, err := db.LatestSweepPreview(ctx)
		require.NoError(t, err)
		require.Empty(t, p.Decisions)
		require.NotNil(t, p.FollowUp)
		require.True(t, p.FollowUp.PreviewOnly)
		require.Empty(t, p.FollowUp.Migrations)
		require.Len(t, p.Repositories.Checks, 1)
		return p
	}
	blocked := run(1, &malware.SweepSafety{Blocked: map[string]string{githubSource: "throttled"}})
	require.Empty(t, blocked.FollowUp.Notices)
	require.Zero(t, blocked.Repositories.Changes)
	first := run(9, nil)
	require.Equal(t, githubUsernameChanged, first.Repositories.Checks[0].Change)
	require.Equal(t, 1, first.Repositories.Changes)
	require.Empty(t, first.FollowUp.Escalations)
	require.Len(t, first.FollowUp.Notices, 1)
	require.Equal(t, githubUsernameChanged, first.FollowUp.Notices[0].Reason)
	require.Contains(t, first.FollowUp.Notices[0].Message, o.Canonical)
	require.Zero(t, run(17, nil).Repositories.Changes)
	o.Owner = malware.GitHubOwnerKey(19)
	risk := run(23, nil)
	require.Len(t, risk.FollowUp.Escalations, 1)
	require.Equal(t, namespaceOwnerMismatch, risk.FollowUp.Escalations[0].Reason)
	require.Empty(t, risk.FollowUp.Notices)
	row, err := db.GetServerByNameAndVersion(ctx, nil, name, l.Version, false)
	require.NoError(t, err)
	require.Equal(t, model.StatusActive, row.Meta.Official.Status)
	require.Equal(t, l.Repository, row.Server.Repository)
}
