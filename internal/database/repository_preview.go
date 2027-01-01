package database

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/registry/internal/malware"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

// Keep opaque identity history separately from consecutive negative proofs.
// A missed sample breaks confirmation but must not erase the last owner.
type repoBaseline struct {
	RiskAt      int64  `json:"riskAt,omitempty"`
	Canonical   string `json:"canonical,omitempty"`
	Identity    string `json:"id,omitempty"`
	Owner       string `json:"owner,omitempty"`
	Unavailable bool   `json:"unavailable,omitempty"`
	Seen        int64  `json:"seen"`
}
type repositoryHistory map[string]repoBaseline

const maxRepositoryHistory = 8192

func (h repositoryHistory) trackImageName(o *malware.RepositoryCheck, at time.Time) {
	// A name can return under a different tag. Store that signal only
	// after an independently corroborated repository-level failure.
	if name := o.ImageNameKey(); name != "" {
		if o.Corroborated && o.Negative() && len(h) < maxRepositoryHistory {
			h[name] = repoBaseline{Unavailable: true, Seen: at.Unix()}
		} else if o.Visible() && h[name].Unavailable {
			o.Change = "reappeared"
			delete(h, name)
		}
	}
}

func (h repositoryHistory) compare(o *malware.RepositoryCheck, at time.Time) {
	h.trackImageName(o, at)
	key := o.Key()
	prev := h[key]
	switch {
	case o.Negative():
		prev.Unavailable = true
	case o.Visible():
		switch {
		case prev.Identity != "" && o.Identity != "" && prev.Identity != o.Identity:
			o.Change = repoIdentityChanged
		case prev.Owner != "" && o.Owner != "" && prev.Owner != o.Owner:
			o.Change = "owner-changed"
		case o.Canonical != "" && o.Canonical != o.Identifier && prev.Canonical != o.Canonical:
			o.Change = "renamed-or-transferred"
			owner, _, _ := strings.Cut(o.Identifier, "/")
			if !strings.HasPrefix(o.Canonical, owner+"/") {
				o.Change = repoOwnerTransfer
			}
		case prev.Unavailable:
			o.Change = "reappeared"
		}
		prev.Unavailable = false
		prev.Canonical = o.Canonical
		if o.Owner != "" {
			prev.Owner = o.Owner
		}
		if o.Identity != "" {
			prev.Identity = o.Identity
		}
	default:
		return
	}
	prev.Seen = at.Unix()
	if len(h) < maxRepositoryHistory || h[key].Seen != 0 {
		h[key] = prev
	}
}

func previousRepositories(p *SweepPreview, at time.Time) map[[3]string]malware.RepositoryCheck {
	if p == nil || p.Repositories == nil || !p.Repositories.Complete || at.Sub(p.ObservedAt) < 6*time.Hour || at.Sub(p.ObservedAt) > 36*time.Hour {
		return nil
	}
	prev := map[[3]string]malware.RepositoryCheck{}
	for _, o := range p.Repositories.Checks {
		if o.Negative() && o.Recommendation != repoStale && !o.UpdatedAt.After(p.ObservedAt) {
			prev[[3]string{o.Server, o.Version, o.Key()}] = o
		}
	}
	return prev
}

const repoStale = "listing-changed"

func inspectAlternatives(o *malware.RepositoryCheck, l apiv0.ServerJSON, latest bool, hosted malware.HostedEvidence) {
	if o.Kind != model.RegistryTypeOCI {
		return
	}
	for _, p := range l.Packages {
		if p.Identifier != o.Identifier && o.Matches(p) {
			o.Alternative = "verified-package"
			break
		}
	}
	if o.Alternative == "" {
		for i, r := range l.Remotes {
			if r.Type == model.TransportTypeStreamableHTTP && hosted[malware.HostedKey(o.Server, o.Version, o.UpdatedAt, i, r)].Verified() {
				o.Alternative = "verified-hosted"
				break
			}
		}
	}
	if !o.Confirmed || o.Change != "" || o.State != repoPublicMissing {
		return
	}
	// No website or unverified fallback may silently be dropped.
	switch {
	case o.Alternative != "" && len(l.Packages)+len(l.Remotes) == 2 && l.WebsiteURL == "":
		o.Recommendation = wouldRemove
	case !latest && len(l.Packages) == 1 && len(l.Remotes) == 0 && l.WebsiteURL == "":
		o.Recommendation = wouldHold
	}
}

func currentRepository(o malware.RepositoryCheck, l apiv0.ServerJSON) bool {
	if o.Kind == model.RegistryTypeOCI {
		return slices.ContainsFunc(l.Packages, func(p model.Package) bool {
			return p.RegistryType == model.RegistryTypeOCI && p.Identifier == o.Identifier && p.RegistryBaseURL == "" && p.Version == ""
		})
	}
	if l.Repository == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSuffix(strings.TrimSuffix(l.Repository.URL, "/"), ".git"), "https://github.com/"+o.Identifier)
}

func repeatRepository(before, o malware.RepositoryCheck) bool {
	return o.State == repoPublicMissing && before.State == o.State && before.UpdatedAt.Equal(o.UpdatedAt) &&
		before.ManifestStatus == o.ManifestStatus && before.RepositoryStatus == o.RepositoryStatus &&
		before.Corroborated && o.Corroborated && o.RepositoryStatus == 404 &&
		(o.Kind != model.RegistryTypeOCI || o.ManifestStatus == 404)
}

const (
	repoOwnerTransfer      = "owner-transfer"
	githubUsernameChanged  = "username-changed"
	namespaceOwnerMismatch = "namespace-owner-mismatch"
)

type sourceBinding struct {
	id       int64
	verified bool
}

// Compare against the state before this sample. Observing the same redirect
// twice cannot establish who owned the original path.
func (h repositoryHistory) compareListing(o *malware.RepositoryCheck, at time.Time, l apiv0.ServerJSON, binding sourceBinding) {
	prev := h[o.Key()]
	h.compare(o, at)
	if o.Kind != githubSource || !o.Visible() {
		return
	}
	switch {
	case binding.id > 0 && o.Owner != "" && malware.GitHubOwnerKey(binding.id) != o.Owner:
		o.Change = namespaceOwnerMismatch
	case !o.MatchesSourceID(l.Repository.ID):
		o.Change = repoIdentityChanged
	case o.Change == repoOwnerTransfer && prev.sameAccount(*o, binding):
		o.Change = githubUsernameChanged
	}
}

func (prev repoBaseline) sameAccount(o malware.RepositoryCheck, binding sourceBinding) bool {
	if prev.RiskAt != 0 || prev.Unavailable || o.RepositoryStatus != 200 || o.Owner == "" || o.Identity == "" {
		return false
	}
	_, oldRepo, _ := strings.Cut(o.Identifier, "/")
	_, newRepo, _ := strings.Cut(o.Canonical, "/")
	if oldRepo == "" || oldRepo != newRepo {
		return false
	}
	// A cutover observation can contradict a claim, but does not attest
	// to the original publisher. Only a verified binding can stand alone.
	return (binding.verified && binding.id > 0 && malware.GitHubOwnerKey(binding.id) == o.Owner) ||
		(prev.Canonical == o.Identifier && prev.Identity == o.Identity && prev.Owner == o.Owner)
}

func reviewRepositories(ctx context.Context, tx pgx.Tx, s malware.Submission, prior *SweepPreview, h repositoryHistory) error {
	r := s.Repositories
	r.Complete = completeSweep(s) && s.ExistenceUnknown == 0 && r.Omitted == 0 && s.Coverage != nil && !s.Coverage.DigestsOmitted && s.Coverage.Omitted == 0
	prev := previousRepositories(prior, s.ObservedAt)
	rows, err := tx.Query(ctx, `SELECT i.ord,s.value,s.is_latest,
   COALESCE(g.owner_id,g.cutover_id,0), g.owner_id IS NOT NULL AND NOT g.require_login
 FROM jsonb_array_elements($1::jsonb) WITH ORDINALITY AS i(item,ord)
 JOIN servers s ON s.server_name=i.item->>'server' AND s.version=i.item->>'version' AND s.updated_at=(i.item->>'updatedAt')::timestamptz
 LEFT JOIN github_namespace_owners g ON i.item->>'kind'='github'
   AND g.namespace=lower(split_part(s.server_name,'/',1))
   AND g.namespace=('io.github.' || lower(split_part(i.item->>'identifier','/',1)))
 WHERE s.status='active' ORDER BY i.ord`, r.Checks)
	if err != nil {
		return err
	}
	defer rows.Close()
	for i := range r.Checks {
		r.Checks[i].Recommendation = repoStale
	}
	for rows.Next() {
		var ord int
		var l apiv0.ServerJSON
		var latest bool
		var binding sourceBinding
		if err := rows.Scan(&ord, &l, &latest, &binding.id, &binding.verified); err != nil {
			return err
		}
		o := &r.Checks[ord-1]
		if !currentRepository(*o, l) {
			continue
		}
		o.Recommendation = review
		if r.Complete && !s.Safety.BlocksObservation(malware.Observation{RegistryType: o.Kind, Identifier: o.Identifier}) {
			h.compareListing(o, s.ObservedAt, l, binding)
			before, ok := prev[[3]string{o.Server, o.Version, o.Key()}]
			o.Confirmed = ok && repeatRepository(before, *o)
			inspectAlternatives(o, l, latest, s.Hosted)
		}
		if o.Visible() && o.Change == "" {
			o.Recommendation = "observed"
		}
		if o.Change != "" {
			r.Changes++
		}
	}
	return rows.Err()
}

func reconcileRepositories(ctx context.Context, tx pgx.Tx, s malware.Submission, prior, plan *SweepPreview) *malware.RepositoryReport {
	if s.Repositories == nil {
		if plan.CoverageComplete && plan.ExistenceUnknown == 0 && plan.Coverage != nil && plan.Coverage.Omitted == 0 && len(plan.Paused) == 0 {
			plan.FollowUp = &RepositoryFollowUp{PreviewOnly: true}
			plan.FollowUp.packageNotices(plan)
		}
		return nil
	}
	err := pgx.BeginFunc(ctx, tx, func(inner pgx.Tx) error {
		var h repositoryHistory
		if err := inner.QueryRow(ctx, "SELECT COALESCE(repository_history,'{}'::jsonb) FROM sweep_preview").Scan(&h); err != nil {
			return err
		}
		for k, b := range h {
			if b.Seen < s.ObservedAt.Add(-90*24*time.Hour).Unix() {
				delete(h, k)
			}
		}
		plan.Repositories = s.Repositories
		if err := reviewRepositories(ctx, inner, s, prior, h); err != nil {
			return err
		}
		follow, err := repositoryFollowUp(ctx, inner, plan, prior, h)
		if err != nil {
			return err
		}
		plan.FollowUp = follow
		_, err = inner.Exec(ctx, "UPDATE sweep_preview SET repository_history=$1", h)
		return err
	})
	if err != nil {
		plan.FollowUp = nil
		slog.WarnContext(ctx, "repository preview unavailable")
		return nil
	}
	return s.Repositories
}

func notifyRepositories(ctx context.Context, r *malware.RepositoryReport, follow *RepositoryFollowUp) {
	if r == nil {
		return
	}
	if follow != nil && len(follow.Escalations) > 0 {
		slog.WarnContext(ctx, "REGISTRY_MODERATION_EXCEPTION", "reason", "repository ownership or identity requires security review (preview)", "count", len(follow.Escalations), "repository_changes", r.Changes)
		return
	}
	changes := r.Changes
	for _, o := range r.Checks {
		if o.Change == githubUsernameChanged {
			changes--
		}
	}
	if changes > 0 {
		slog.WarnContext(ctx, "REGISTRY_MODERATION_EXCEPTION", "reason", "repository identity or availability change (preview)", "count", changes)
	}
}
