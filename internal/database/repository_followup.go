package database

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/registry/internal/malware"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

// Derived only after signed submission validation. These records have no finding
// IDs and cannot enter automatic or manual enforcement.
type RepositoryFollowUp struct {
	PreviewOnly    bool               `json:"previewOnly"`
	Migrations     []MigrationPreview `json:"migrations,omitempty"`
	Escalations    []RepositoryRisk   `json:"escalations,omitempty"`
	Notices        []PublisherNotice  `json:"notices,omitempty"`
	OmittedNotices int                `json:"omittedNotices,omitempty"`
}

type RepositoryRisk struct {
	Server  string `json:"server"`
	Version string `json:"version"`
	Kind    string `json:"kind"`
	Reason  string `json:"reason"`
}

type PublisherNotice struct {
	Server    string    `json:"server"`
	Version   string    `json:"version"`
	UpdatedAt time.Time `json:"updatedAt"`
	Reason    string    `json:"reason"`
	Message   string    `json:"message"`
}

type MigrationVersion struct {
	Version   string    `json:"version"`
	UpdatedAt time.Time `json:"updatedAt"`
}

type MigrationPreview struct {
	Server         string             `json:"server"`
	Versions       []MigrationVersion `json:"versions"`
	Replacement    string             `json:"replacement"`
	Latest         MigrationVersion   `json:"latest"`
	Recommendation string             `json:"recommendation"`
	StatusMessage  string             `json:"statusMessage"`
}

// Require a direct match under the same GitHub account. A transfer or a
// different slug in a shared monorepo cannot establish succession.
func pairedSources(old, next malware.RepositoryCheck) bool {
	owner, _, _ := strings.Cut(old.Identifier, "/")
	return old.Kind == githubSource && next.Kind == githubSource && old.Visible() && next.Visible() &&
		old.RepositoryStatus == 200 && next.RepositoryStatus == 200 &&
		old.Recommendation != repoStale && next.Recommendation != repoStale &&
		old.Identifier != old.Canonical && old.Canonical == next.Identifier && next.Identifier == next.Canonical &&
		strings.HasPrefix(next.Identifier, owner+"/") &&
		old.Server == "io.github."+old.Identifier && next.Server == "io.github."+next.Identifier &&
		old.Identity != "" && old.Identity == next.Identity && old.Owner != "" && old.Owner == next.Owner
}

func (m MigrationPreview) repeated(prior *SweepPreview, at time.Time) bool {
	if prior == nil || prior.FollowUp == nil || len(prior.Paused) > 0 ||
		(prior.Verification != nil && len(prior.Verification.Paused) > 0) ||
		at.Sub(prior.ObservedAt) < 6*time.Hour || at.Sub(prior.ObservedAt) > 36*time.Hour {
		return false
	}
	for _, prev := range prior.FollowUp.Migrations {
		if m.Server == prev.Server && m.Replacement == prev.Replacement && m.Latest == prev.Latest && slices.Equal(m.Versions, prev.Versions) &&
			(prev.Recommendation == wait || prev.Recommendation == wouldDeprecate) {
			return true
		}
	}
	return false
}

const (
	migrationVersionLimit = 20
	repoIdentityChanged   = "identity-changed"
	githubSource          = "github"
	wouldDeprecate        = "would-deprecate"
	repoPublicMissing     = "publicly-unavailable"
)

func migrationListing(l apiv0.ServerJSON, v MigrationVersion, at time.Time, source malware.RepositoryCheck) bool {
	return l.Repository != nil && l.Repository.Subfolder == "" && l.Repository.Source == githubSource &&
		!v.UpdatedAt.After(at) && l.Version == v.Version && source.MatchesSourceID(l.Repository.ID)
}

func exactSource(o malware.RepositoryCheck, l apiv0.ServerJSON, v MigrationVersion) bool {
	return v.Version == o.Version && v.UpdatedAt.Equal(o.UpdatedAt) && currentRepository(o, l)
}

func migrationCandidate(ctx context.Context, tx pgx.Tx, p, prior *SweepPreview, old, next malware.RepositoryCheck) (MigrationPreview, error) {
	// Retrieve only one active latest destination and a bounded, deterministic
	// set of original versions. Never suggest a partial migration.
	rows, err := tx.Query(ctx, `
	 (SELECT version,updated_at,published_at,value FROM servers
	  WHERE server_name=$1 AND status='active' ORDER BY version LIMIT $3)
	 UNION ALL
	 (SELECT version,updated_at,published_at,value FROM servers
	  WHERE server_name=$2 AND status='active' AND is_latest LIMIT 2)`, old.Server, next.Server, migrationVersionLimit+1)
	if err != nil {
		return MigrationPreview{}, err
	}
	defer rows.Close()
	m := MigrationPreview{Server: old.Server, Replacement: next.Server, Recommendation: review}
	var newest, replacement time.Time
	var checked bool
	for rows.Next() {
		var v MigrationVersion
		var published time.Time
		var listing apiv0.ServerJSON
		if err := rows.Scan(&v.Version, &v.UpdatedAt, &published, &listing); err != nil {
			return MigrationPreview{}, err
		}
		v.UpdatedAt = v.UpdatedAt.UTC()
		if !migrationListing(listing, v, p.ObservedAt, old) {
			return MigrationPreview{}, nil
		}
		switch listing.Name {
		case old.Server:
			if !currentRepository(old, listing) || len(m.Versions) >= migrationVersionLimit {
				return MigrationPreview{}, nil
			}
			m.Versions = append(m.Versions, v)
			if published.After(newest) {
				newest = published
			}
		case next.Server:
			if !replacement.IsZero() || !exactSource(next, listing, v) {
				return MigrationPreview{}, nil
			}
			m.Latest = v
			replacement = published
			checked = slices.ContainsFunc(listing.Packages, func(pkg model.Package) bool {
				return pkg.RegistryType != model.RegistryTypeMCPB && next.Matches(pkg) && p.Safety.AllowsOption(pkg)
			})
		}
	}
	if err := rows.Err(); err != nil {
		return MigrationPreview{}, err
	}
	if len(m.Versions) == 0 || !replacement.After(newest) || !slices.Contains(m.Versions, MigrationVersion{old.Version, old.UpdatedAt.UTC()}) {
		return MigrationPreview{}, nil
	}
	slices.SortFunc(m.Versions, func(a, b MigrationVersion) int { return strings.Compare(a.Version, b.Version) })
	m.StatusMessage = "This project moved to " + m.Replacement + ". Use that listing for current releases and installation instructions."
	if checked {
		m.Recommendation = wait
		if m.repeated(prior, p.ObservedAt) {
			m.Recommendation = wouldDeprecate
		}
	}
	return m, nil
}

func (f *RepositoryFollowUp) addNotice(n PublisherNotice) {
	if slices.Contains(f.Notices, n) {
		return
	}
	if len(f.Notices) >= 100 {
		f.OmittedNotices++
		return
	}
	f.Notices = append(f.Notices, n)
}

func (f *RepositoryFollowUp) packageNotices(p *SweepPreview) {
	for _, o := range p.Coverage.Issues {
		if (o.Recommendation != "review-alternatives" && o.Recommendation != wouldHold) || p.Safety.BlocksObservation(o) {
			continue
		}
		switch o.Reason {
		case malware.ReasonMissingPackage, malware.ReasonMissingRelease, malware.ReasonNoFiles:
			f.addNotice(PublisherNotice{o.Server, o.Version, o.UpdatedAt, "package-unavailable",
				fmt.Sprintf("Repeated checks could not find a listed %s package or release. Check the installation instructions and publish a corrected reference.", o.RegistryType)})
		}
	}
}

func (f *RepositoryFollowUp) source(ctx context.Context, tx pgx.Tx, p, prior *SweepPreview, h repositoryHistory, o malware.RepositoryCheck) error {
	if o.Kind != githubSource || !o.Visible() || o.Canonical == o.Identifier || o.Canonical == "" || h[o.Key()].RiskAt != 0 || h[o.Key()].Seen == 0 {
		return nil
	}
	if o.Change == "renamed-or-transferred" {
		f.addNotice(PublisherNotice{o.Server, o.Version, o.UpdatedAt, "repository-moved", "GitHub now resolves this repository to https://github.com/" + o.Canonical + ". Verify the move and update repository.url."})
	}
	for _, next := range p.Repositories.Checks {
		if !pairedSources(o, next) || h[next.Key()].RiskAt != 0 || h[next.Key()].Seen == 0 {
			continue
		}
		m, err := migrationCandidate(ctx, tx, p, prior, o, next)
		if err != nil {
			return err
		}
		if m.Server != "" {
			f.Migrations = append(f.Migrations, m)
			if m.Recommendation == wouldDeprecate {
				f.addNotice(PublisherNotice{o.Server, o.Version, o.UpdatedAt, "possible-migration", "Check whether " + m.Replacement + " supersedes this server and deprecate any obsolete versions."})
			}
		}
		break
	}
	return nil
}

// Ownership changes are security reviews, never invitations to move. The
// namespace key is a stronger signal than a matching GitHub login string.
func namespaceRisk(ctx context.Context, tx pgx.Tx, o malware.RepositoryCheck) (bool, error) {
	owner, _, _ := strings.Cut(o.Identifier, "/")
	if o.Kind != githubSource || !o.Visible() || o.Owner == "" || !strings.HasPrefix(o.Server, "io.github."+owner+"/") {
		return false, nil
	}
	var id int64
	err := tx.QueryRow(ctx, `SELECT COALESCE(owner_id,cutover_id,0) FROM github_namespace_owners WHERE namespace=$1`, "io.github."+owner).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return id != 0 && malware.GitHubOwnerKey(id) != o.Owner, err
}

func repositoryFollowUp(ctx context.Context, tx pgx.Tx, p, prior *SweepPreview, h repositoryHistory) (*RepositoryFollowUp, error) {
	f := &RepositoryFollowUp{PreviewOnly: true}
	r := p.Repositories
	if !r.Complete {
		return f, nil
	}
	if err := f.reviewRisks(ctx, tx, p, h); err != nil {
		return nil, err
	}
	// Keep ownership history and security signals even if the proposal
	// cap paused the rest of the preview.
	if len(p.Paused) != 0 {
		f.Notices = nil
		return f, nil
	}
	f.packageNotices(p)
	if p.Safety != nil && p.Safety.Blocked[githubSource] != "" {
		return f, nil
	}
	for _, o := range r.Checks {
		if o.Recommendation != repoStale {
			if err := f.source(ctx, tx, p, prior, h, o); err != nil {
				return nil, err
			}
		}
	}
	return f, nil
}

// Collect all security exceptions before considering either side of a move.
func (f *RepositoryFollowUp) reviewRisks(ctx context.Context, tx pgx.Tx, p *SweepPreview, h repositoryHistory) error {
	r := p.Repositories
	seen := map[string]bool{}
	for _, o := range r.Checks {
		if o.Recommendation == repoStale {
			continue
		}
		if p.Safety.BlocksObservation(malware.Observation{RegistryType: o.Kind, Identifier: o.Identifier}) {
			continue
		}
		if seen[o.Key()] && o.Kind == githubSource {
			return fmt.Errorf("duplicate source sample")
		}
		seen[o.Key()] = true
		risk, err := namespaceRisk(ctx, tx, o)
		if err != nil {
			return err
		}
		reason := o.Change
		if risk {
			reason = "namespace-owner-mismatch"
		}
		switch reason {
		case "owner-changed", repoIdentityChanged, "namespace-owner-mismatch", "owner-transfer":
			b := h[o.Key()]
			if b.Seen != 0 {
				b.RiskAt = p.ObservedAt.Unix()
				h[o.Key()] = b
			}
			f.Escalations = append(f.Escalations, RepositoryRisk{o.Server, o.Version, o.Kind, reason})
		default:
			if o.Confirmed && o.Corroborated && o.State == repoPublicMissing && h[o.Key()].RiskAt == 0 {
				f.addNotice(PublisherNotice{o.Server, o.Version, o.UpdatedAt, "repository-unavailable",
					"Repeated checks could not reach the public " + o.Kind + " repository. Check its visibility and the reference in your listing."})
			}
		}
	}
	return nil
}

// PublisherNotices is used only by an authenticated online preflight for
// this exact server. A later edit, hold, deprecation or stale scan silences it.
func (db *PostgreSQL) PublisherNotices(ctx context.Context, server string) ([]PublisherNotice, error) {
	rows, err := db.pool.Query(ctx, `SELECT n.item FROM sweep_preview p
	 CROSS JOIN LATERAL jsonb_array_elements(p.plan->'repositoryFollowUp'->'notices') n(item)
	 JOIN servers s ON s.server_name=$1 AND s.version=n.item->>'version'
	 WHERE n.item->>'server'=$1 AND s.status='active' AND s.updated_at=(n.item->>'updatedAt')::timestamptz
	 AND (p.plan->>'observedAt')::timestamptz BETWEEN now()-interval '36 hours' AND now()
	 AND COALESCE(p.plan->'verification'->'paused','[]'::jsonb) IN ('[]'::jsonb,'null'::jsonb)
	 LIMIT 5`, server)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[PublisherNotice])
}
