package database

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/registry/internal/malware"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/require"
)

func TestRepositoryMigrationPreview(t *testing.T) {
	db := NewTestDB(t).(*PostgreSQL)
	ctx := t.Context()
	enableCleanup(t, db)
	base := time.Now().UTC().Truncate(time.Microsecond).Add(-26 * time.Hour)
	add := func(repo string, count int) malware.RepositoryCheck {
		t.Helper()
		var o malware.RepositoryCheck
		for i := 1; i <= count; i++ {
			v := fmt.Sprintf("0.%d.%d", count, i)
			at := base.Add(time.Duration(i) * time.Minute)
			name := "io.github." + repo
			pkg := model.Package{RegistryType: "oci", Identifier: "ghcr.io/" + repo + ":" + v}
			l := apiv0.ServerJSON{Name: name, Version: v, Repository: &model.Repository{Source: "github", URL: "https://github.com/" + repo}, Packages: []model.Package{pkg}}
			_, err := db.CreateServer(ctx, nil, &l, &apiv0.RegistryExtensions{Status: model.StatusActive, PublishedAt: at, UpdatedAt: at, StatusChangedAt: at, IsLatest: i == count})
			require.NoError(t, err)
			key := sha256.Sum256([]byte(strings.Join([]string{"option", name, v, "oci", pkg.Identifier, "", "", ""}, "\x00")))
			o = malware.RepositoryCheck{Server: name, Version: v, UpdatedAt: at, Identifier: repo, Canonical: "acme/new", Identity: strings.Repeat("a", 64), Owner: malware.GitHubOwnerKey(12), Kind: "github", RepositoryStatus: 200, State: "visible", Option: fmt.Sprintf("%x", key)}
		}
		return o
	}
	old, next := add("acme/old", 3), add("acme/new", 10)
	old.Option = ""
	run := func(hour int, dest malware.RepositoryCheck, blocked string) *RepositoryFollowUp {
		t.Helper()
		s := malware.Submission{ObservedAt: base.Add(time.Duration(hour) * time.Hour), CheckedPackages: true,
			Report: malware.Report{Complete: true, Versions: 13, Packages: 13}, Coverage: &malware.Coverage{Ecosystems: map[string]*malware.Counts{"oci": {Total: 13, Verified: 10}}},
			Repositories: &malware.RepositoryReport{SourceTotal: 2, SourceChecked: 2, Checks: []malware.RepositoryCheck{old, dest}}}
		if blocked != "" {
			s.Safety = &malware.SweepSafety{Blocked: map[string]string{blocked: "throttled"}}
		}
		require.NoError(t, db.RecordSweep(ctx, s))
		p, err := db.LatestSweepPreview(ctx)
		require.NoError(t, err)
		require.Empty(t, p.Decisions)
		require.NotNil(t, p.FollowUp)
		require.True(t, p.FollowUp.PreviewOnly)
		return p.FollowUp
	}
	first := run(1, next, "")
	require.Len(t, first.Migrations, 1)
	require.Equal(t, wait, first.Migrations[0].Recommendation)
	require.Len(t, first.Notices, 1)
	require.Equal(t, "repository-moved", first.Notices[0].Reason)
	require.Equal(t, review, run(9, next, "ghcr").Migrations[0].Recommendation)
	require.Equal(t, wait, run(17, next, "").Migrations[0].Recommendation)
	confirmed := run(25, next, "")
	require.Len(t, confirmed.Migrations, 1)
	m := confirmed.Migrations[0]
	require.Equal(t, "would-deprecate", m.Recommendation)
	require.Contains(t, m.StatusMessage, next.Server)
	require.Len(t, m.Versions, 3)
	require.Equal(t, next.Version, m.Latest.Version)
	notices, err := db.PublisherNotices(ctx, old.Server)
	require.NoError(t, err)
	require.Len(t, notices, 1)
	require.Equal(t, "possible-migration", notices[0].Reason)
	other, err := db.PublisherNotices(ctx, next.Server)
	require.NoError(t, err)
	require.Empty(t, other)
	_, err = db.pool.Exec(ctx, "UPDATE sweep_preview SET plan=jsonb_set(plan,'{observedAt}',to_jsonb(now()-interval '37 hours'))")
	require.NoError(t, err)
	stale, err := db.PublisherNotices(ctx, old.Server)
	require.NoError(t, err)
	require.Empty(t, stale)
	var active int
	require.NoError(t, db.pool.QueryRow(ctx, "SELECT count(*) FROM servers WHERE status='active' AND server_name=ANY($1)", []string{old.Server, next.Server}).Scan(&active))
	require.Equal(t, 13, active)
	require.Empty(t, run(26, next, "github").Migrations)
	next.Owner = malware.GitHubOwnerKey(77)
	risk := run(27, next, "")
	require.Len(t, risk.Escalations, 1)
	require.Equal(t, "owner-changed", risk.Escalations[0].Reason)
	require.Empty(t, risk.Migrations)
	old.Owner = next.Owner
	require.Empty(t, run(35, next, "").Migrations)
	require.Empty(t, run(43, next, "").Migrations)
}

func TestMigrationRejectsAmbiguousSources(t *testing.T) {
	a := malware.RepositoryCheck{Kind: "github", Server: "io.github.team/old", Identifier: "team/old", Canonical: "team/new", State: "visible", Identity: "id", Owner: "owner", RepositoryStatus: 200}
	b := a
	b.Server = "io.github.team/new"
	b.Identifier = b.Canonical
	require.True(t, pairedSources(a, b))
	for _, change := range []func(*malware.RepositoryCheck){
		func(o *malware.RepositoryCheck) { o.Identity = "other" },
		func(o *malware.RepositoryCheck) { o.Owner = "" },
		func(o *malware.RepositoryCheck) { o.Recommendation = repoStale },
		func(o *malware.RepositoryCheck) { o.Server = "io.github.unrelated/new" },
		func(o *malware.RepositoryCheck) { o.State = "provider-limited" },
		func(o *malware.RepositoryCheck) { o.RepositoryStatus = 403 },
	} {
		changed := b
		change(&changed)
		require.False(t, pairedSources(a, changed))
	}
}

func TestBrokenPackageNoticePreview(t *testing.T) {
	o := malware.Observation{Server: "org.example/app", Version: "1", RegistryType: "npm", Reason: malware.ReasonMissingRelease, Recommendation: "review-alternatives"}
	p := &SweepPreview{Coverage: &malware.Coverage{Issues: []malware.Observation{o, o}}}
	f := newFollowUpBuilder()
	p.Safety = &malware.SweepSafety{Blocked: map[string]string{"npm": "throttled"}}
	f.packageNotices(p)
	require.Empty(t, f.Notices)
	p.Safety = nil
	f.packageNotices(p)
	require.Len(t, f.Notices, 1)
	require.Equal(t, "package-unavailable", f.Notices[0].Reason)
}

func TestPublisherNoticesAcrossServers(t *testing.T) {
	db := NewTestDB(t).(*PostgreSQL)
	ctx := t.Context()
	at := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Hour)
	p := &SweepPreview{CoverageComplete: true, ObservedAt: at.Add(time.Minute), Coverage: &malware.Coverage{}}
	o := malware.Observation{Server: "org.example/early", UpdatedAt: at, RegistryType: "npm", Reason: malware.ReasonMissingRelease, Recommendation: "review-alternatives"}
	for i := range 100 {
		o.Version = fmt.Sprintf("1.0.%d", i)
		p.Coverage.Issues = append(p.Coverage.Issues, o)
	}
	o.Server = "org.example/late"
	for i := range 7 {
		o.Version = fmt.Sprintf("1.0.%d", i)
		p.Coverage.Issues = append(p.Coverage.Issues, o, o)
		l := apiv0.ServerJSON{Name: o.Server, Version: o.Version}
		updated := at
		if i == 0 {
			updated = at.Add(time.Minute) // Edited since the observation.
		}
		_, err := db.CreateServer(ctx, nil, &l, &apiv0.RegistryExtensions{Status: model.StatusActive, PublishedAt: at, UpdatedAt: updated, StatusChangedAt: at, IsLatest: i == 6})
		require.NoError(t, err)
	}
	reconcileRepositories(ctx, nil, malware.Submission{}, nil, p)
	require.Len(t, p.FollowUp.Notices, 107)
	require.Zero(t, p.FollowUp.OmittedNotices)
	require.True(t, p.FollowUp.PreviewOnly)

	source := malware.RepositoryCheck{Server: "io.github.old/tool", Version: "1.0.0", UpdatedAt: at, Kind: githubSource, State: "visible", Identifier: "old/tool", Canonical: "new/tool", Change: githubUsernameChanged}
	p.Repositories = &malware.RepositoryReport{Complete: true, Checks: []malware.RepositoryCheck{source}}
	f, err := repositoryFollowUp(ctx, nil, p, nil, repositoryHistory{source.Key(): {Seen: at.Unix()}})
	require.NoError(t, err)
	require.Len(t, f.Notices, 108)
	require.Equal(t, githubUsernameChanged, f.Notices[107].Reason)
	require.Equal(t, p.FollowUp.Notices, f.Notices[:107])
	p.FollowUp = f
	_, err = db.pool.Exec(ctx, "UPDATE sweep_preview SET plan=$1", p)
	require.NoError(t, err)
	notices, err := db.PublisherNotices(ctx, o.Server)
	require.NoError(t, err)
	require.Equal(t, f.Notices[101:106], notices)
}
