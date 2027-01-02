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

func previewFixture(count int) (malware.Submission, []previewRow) {
	now := time.Now().UTC()
	s := malware.Submission{ObservedAt: now, CheckedPackages: true, Report: malware.Report{Versions: count, Packages: count, Complete: true, ToReview: count}}
	active := "active"
	var rows []previewRow
	for i := 1; i <= count; i++ {
		f := malware.Finding{Reason: malware.ReasonNoFiles, Server: fmt.Sprintf("com.example/test%d", i), Version: "1.0.0", Status: active, RegistryType: "pypi", Package: "demo", PackageVersion: "2.0.0"}
		s.Entries = append(s.Entries, f)
		listing := &apiv0.ServerJSON{Packages: []model.Package{{RegistryType: f.RegistryType, Identifier: f.Package, Version: f.PackageVersion}}}
		rows = append(rows, previewRow{ID: int64(i), Revision: 1, Evidence: f, Status: &active, UpdatedAt: &now, Listing: listing})
	}
	return s, rows
}

func TestSweepPreviewRequiresConsecutiveEvidence(t *testing.T) {
	s, rows := previewFixture(2)
	rows[1].Listing.Remotes = []model.Transport{{URL: "https://example.com/mcp"}}
	initial := buildPreview(s, nil, rows)
	require.Equal(t, 2, initial.Counts[wait])
	for _, age := range []time.Duration{time.Minute, 5 * time.Hour, 37 * time.Hour} {
		s.ObservedAt = initial.ObservedAt.Add(age)
		require.Equal(t, 2, buildPreview(s, &initial, rows).Counts[wait])
	}
	// Cover a late job, the normal cadence, a missed job and the daily fallback.
	for _, gap := range []time.Duration{6*time.Hour + 30*time.Minute, 8 * time.Hour, 16 * time.Hour, 24 * time.Hour} {
		s.ObservedAt = initial.ObservedAt.Add(gap)
		p := buildPreview(s, &initial, rows)
		require.Equal(t, wouldHold, p.Decisions[0].Recommendation)
		require.Equal(t, wouldRemove, p.Decisions[1].Recommendation)
		require.Empty(t, p.Paused)
	}
	rows[0].Revision++
	rows[1].UpdatedAt = &s.ObservedAt
	require.Equal(t, 2, buildPreview(s, &initial, rows).Counts[wait])
	rows[0].Revision--
	s.ExistenceIncomplete = true
	partial := buildPreview(s, &initial, rows)
	require.NotEmpty(t, partial.Paused)
	require.Equal(t, 2, partial.Counts[review])
	s.ExistenceIncomplete = false
	s.ObservedAt = s.ObservedAt.Add(24 * time.Hour)
	require.Equal(t, 2, buildPreview(s, &partial, rows).Counts[wait])
}

func TestSweepPreviewEscalations(t *testing.T) {
	s, rows := previewFixture(6)
	initial := buildPreview(s, nil, rows)
	s.ObservedAt = s.ObservedAt.Add(24 * time.Hour)
	rows[0].Listing = nil
	rows[1].Evidence.Reason = malware.ReasonMalware
	rows[2].Listing.Packages[0].RegistryBaseURL = "https://private.example.org"
	rows[3].Listing.Packages[0].Version = "2.1.0"
	s.Entries[4].Note = "changed"
	rows[5].Listing.Packages = append(rows[5].Listing.Packages, model.Package{Identifier: "other"})
	p := buildPreview(s, &initial, rows)
	require.Equal(t, map[string]int{"would-dismiss": 2, "verify-malware": 1, review: 3}, p.Counts)
	require.False(t, p.Decisions[4].Observed)
}

func TestSweepPreviewProposalLimits(t *testing.T) {
	for _, n := range []int{20, 21, 100, 101} {
		s, rows := previewFixture(n)
		// Independent projects still hit the aggregate stop.
		for i := range rows {
			name := fmt.Sprintf("demo-%d", i)
			s.Entries[i].Package = name
			rows[i].Evidence.Package = name
			rows[i].Listing.Packages[0].Identifier = name
		}
		if n >= 100 {
			for _, r := range rows {
				r.Listing.Remotes = []model.Transport{{URL: "https://example.com/mcp"}}
			}
		}
		initial := buildPreview(s, nil, rows)
		s.ObservedAt = s.ObservedAt.Add(6 * time.Hour)
		p := buildPreview(s, &initial, rows)
		require.Equal(t, n == 21 || n == 101, len(p.Paused) > 0)
		require.Len(t, p.Decisions, n)
	}
}

func TestLargeGroupRequiresApproval(t *testing.T) {
	for _, tc := range []struct {
		action string
		count  int
	}{{wouldHold, 526}, {wouldRemove, 101}, {wouldDismiss, 101}} {
		t.Run(tc.action, func(t *testing.T) {
			s, rows := previewFixture(tc.count + 1)
			for i := range rows {
				name := "Example_Pkg"
				if i%2 == 0 {
					name = "example-pkg"
				}
				if i == tc.count {
					name = "unrelated"
				}
				s.Entries[i].Package = name
				rows[i].Evidence.Package = name
				rows[i].Listing.Packages[0].Identifier = name
				if i == tc.count {
					continue
				}
				switch tc.action {
				case wouldRemove:
					rows[i].Listing.Remotes = []model.Transport{{URL: "https://example.com/mcp"}}
				case wouldDismiss:
					rows[i].Listing = nil
				}
			}
			first := buildPreview(s, nil, rows)
			s.ObservedAt = s.ObservedAt.Add(8 * time.Hour)
			second := buildPreview(s, &first, rows)
			require.Empty(t, second.Paused)
			for _, row := range second.Decisions[:tc.count] {
				require.Equal(t, tc.action, row.Recommendation)
				require.True(t, row.RequiresApproval)
				require.Empty(t, ruleFor(row, VerifiedDecision{Recommendation: tc.action}))
			}
			require.False(t, second.Decisions[tc.count].RequiresApproval)
			s.ObservedAt = s.ObservedAt.Add(8 * time.Hour)
			next := buildPreview(s, &second, rows[:1])
			require.True(t, next.Decisions[0].RequiresApproval)
			rows[0].Revision++
			changed := buildPreview(s, &second, rows[:1])
			require.False(t, changed.Decisions[0].RequiresApproval)
		})
	}
}

func TestOneServerMultipleProjectsStillRequiresApproval(t *testing.T) {
	p := SweepPreview{}
	for i := range 21 {
		p.Decisions = append(p.Decisions, SweepDecision{ID: int64(i + 1), Revision: 1, Recommendation: wouldHold,
			Evidence: malware.Finding{Server: "org.example/many", RegistryType: "npm", Package: fmt.Sprintf("demo-%d", i)}})
	}
	p.routeLargeGroups(nil)
	for _, d := range p.Decisions {
		require.True(t, d.RequiresApproval)
	}
}

func TestSweepPreviewPersistsWithoutApplying(t *testing.T) {
	ctx := t.Context()
	db := NewTestDB(t).(*PostgreSQL)
	s, rows := previewFixture(2)
	rows[1].Listing.Remotes = []model.Transport{{Type: model.TransportTypeStreamableHTTP, URL: "https://example.com/mcp"}}
	for _, r := range rows {
		r.Listing.Name = r.Evidence.Server
		r.Listing.Version = r.Evidence.Version
		_, err := db.CreateServer(ctx, nil, r.Listing, &apiv0.RegistryExtensions{Status: model.StatusActive, UpdatedAt: s.ObservedAt, PublishedAt: s.ObservedAt, StatusChangedAt: s.ObservedAt, IsLatest: true})
		require.NoError(t, err)
	}
	require.NoError(t, db.RecordSweep(ctx, s))
	first := s.ObservedAt
	s.ObservedAt = first.Add(24 * time.Hour)
	require.NoError(t, db.RecordSweep(ctx, s))
	s.ObservedAt = first
	require.NoError(t, db.RecordSweep(ctx, s))
	plan, err := db.LatestSweepPreview(ctx)
	require.NoError(t, err)
	require.Equal(t, map[string]int{wouldHold: 1, wouldRemove: 1}, plan.Counts)
	require.Equal(t, first.Add(24*time.Hour), plan.ObservedAt)
	for _, r := range rows {
		listing, err := db.GetServerByNameAndVersion(ctx, nil, r.Listing.Name, r.Listing.Version, false)
		require.NoError(t, err)
		require.Equal(t, r.Listing.Packages, listing.Server.Packages)
		require.Equal(t, r.Listing.Remotes, listing.Server.Remotes)
	}
	// A failed import must roll back earlier observations and leave the prior plan intact.
	s.ObservedAt = first.Add(48 * time.Hour)
	s.Entries[0].Note = "new evidence"
	s.Entries[1].Note = "invalid\x00jsonb"
	require.Error(t, db.RecordSweep(ctx, s))
	latest, err := db.LatestSweepPreview(ctx)
	require.NoError(t, err)
	require.Equal(t, plan, latest)
	queue, err := db.ListFindings(ctx, 0, 10, false)
	require.NoError(t, err)
	require.Len(t, queue, 2)
	require.EqualValues(t, 1, queue[0].Revision)
}

func TestVerificationStaysWithItsSnapshot(t *testing.T) {
	ctx := t.Context()
	db := NewTestDB(t).(*PostgreSQL)
	s, _ := previewFixture(1)
	first := s.ObservedAt
	require.NoError(t, db.RecordSweep(ctx, s))
	s.ObservedAt = first.Add(time.Hour)
	require.NoError(t, db.RecordSweep(ctx, s))
	require.NoError(t, db.SaveSweepVerification(ctx, &SweepVerification{ObservedAt: first, PreviewOnly: true}, nil))
	plan, err := db.LatestSweepPreview(ctx)
	require.NoError(t, err)
	require.Nil(t, plan.Verification)
	require.NoError(t, db.SaveSweepVerification(ctx, &SweepVerification{ObservedAt: s.ObservedAt, PreviewOnly: true, NeedsAttention: true}, nil))
	require.NoError(t, db.SaveSweepVerification(ctx, &SweepVerification{ObservedAt: s.ObservedAt, PreviewOnly: true}, nil))
	plan, err = db.LatestSweepPreview(ctx)
	require.NoError(t, err)
	require.NotNil(t, plan.Verification)
	require.True(t, plan.Verification.NeedsAttention)
}

func TestWebsiteSetupRequiresReviewOnBrokenPackages(t *testing.T) {
	s, rows := previewFixture(2)
	rows[0].Listing.WebsiteURL = "https://example.com/setup"
	initial := buildPreview(s, nil, rows)
	require.Equal(t, review, initial.Decisions[0].Recommendation)
	s.ObservedAt = initial.ObservedAt.Add(8 * time.Hour)
	f := rows[0].Evidence
	o := malware.Observation{Server: f.Server, Version: f.Version, UpdatedAt: *rows[0].UpdatedAt, RegistryType: f.RegistryType, Identifier: f.Package, Pin: f.PackageVersion, Reason: f.Reason}
	for _, check := range []malware.WebsiteCheck{"", malware.WebsiteSetup, malware.WebsiteNoHints, malware.WebsiteUnavailable, malware.WebsiteUnchecked, malware.WebsiteAuth} {
		o.WebsiteCheck = check
		s.Coverage = &malware.Coverage{Issues: []malware.Observation{o}}
		p := buildPreview(s, &initial, rows)
		require.Equal(t, review, p.Decisions[0].Recommendation)
		require.Equal(t, check.ReviewReason(), p.Decisions[0].Reason)
		if check != "" {
			require.Equal(t, 0, *p.Decisions[0].SetupIssue)
		}
		require.Nil(t, p.Decisions[1].SetupIssue)
		require.Equal(t, wouldHold, p.Decisions[1].Recommendation)
	}
	s.Coverage.Issues[0].WebsiteCheck = malware.WebsiteSetup
	s.Coverage.Issues[0].Setup = &malware.SetupEvidence{CLI: &malware.CLIProof{Executable: "other-cli"}}
	require.Equal(t, review, buildPreview(s, &initial, rows).Decisions[0].Recommendation)
	s.Coverage.Issues[0].UpdatedAt = s.ObservedAt
	require.Nil(t, buildPreview(s, &initial, rows).Decisions[0].SetupIssue)
	require.Equal(t, malware.WebsiteUnchecked.ReviewReason(), buildPreview(s, &initial, rows).Decisions[0].Reason)
	s.Coverage = nil
	require.Equal(t, review, buildPreview(s, &initial, rows).Decisions[0].Recommendation)
	// A pre-upgrade snapshot may still classify this version as a sole install.
	initial.Decisions[0].Recommendation = wouldHold
	require.Equal(t, review, buildPreview(s, &initial, rows).Decisions[0].Recommendation)
	rows[0].Listing.Remotes = []model.Transport{{URL: "https://example.com/mcp"}}
	require.Equal(t, wouldRemove, buildPreview(s, &initial, rows).Decisions[0].Recommendation)
	rows[0].Evidence.Reason = malware.ReasonMalware
	require.Equal(t, "verify-malware", buildPreview(s, &initial, rows).Decisions[0].Recommendation)
}

func TestWebsiteBlocksPreviouslyVerifiedBrokenHold(t *testing.T) {
	_, rows := previewFixture(1)
	row := rows[0]
	entry := &apiv0.ServerResponse{Server: *row.Listing, Meta: apiv0.ResponseMeta{Official: &apiv0.RegistryExtensions{Status: model.StatusActive, UpdatedAt: *row.UpdatedAt}}}
	d := &VerifiedDecision{Rule: RuleBroken, ListingUpdatedAt: row.UpdatedAt}
	require.True(t, matchesLive(row.Evidence, d, entry, nil))
	entry.Server.WebsiteURL = "https://example.org/setup"
	require.False(t, matchesLive(row.Evidence, d, entry, nil))
}
