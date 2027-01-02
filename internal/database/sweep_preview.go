package database

import (
	"context"
	"log/slog"
	"reflect"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/registry/internal/malware"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

// SweepPreview is a point-in-time recommendation. It cannot be submitted
// as a review, listing edit or takedown.
type SweepPreview struct {
	FollowUp         *RepositoryFollowUp       `json:"repositoryFollowUp,omitempty"`
	OSVOnly          bool                      `json:"osvOnly,omitempty"`
	Safety           *malware.SweepSafety      `json:"safety,omitempty"`
	Repositories     *malware.RepositoryReport `json:"repositories,omitempty"`
	Endpoints        *EndpointSummary          `json:"endpoints,omitempty"`
	CoverageUpdates  []CoverageUpdate          `json:"coverageUpdates,omitempty"`
	Hosted           malware.HostedEvidence    `json:"hosted,omitempty"`
	Coverage         *malware.Coverage         `json:"coverage,omitempty"`
	PolicyRevision   int64                     `json:"policyRevision,omitempty"`
	Verification     *SweepVerification        `json:"verification,omitempty"`
	ObservedAt       time.Time                 `json:"observedAt"`
	PreviousAt       *time.Time                `json:"previousAt,omitempty"`
	CoverageComplete bool                      `json:"coverageComplete"`
	Versions         int                       `json:"versions"`
	Packages         int                       `json:"packages"`
	ExistenceUnknown int                       `json:"existenceUnknown"`
	Reported         int                       `json:"reported"`
	Paused           []string                  `json:"paused" nullable:"false"`
	Counts           map[string]int            `json:"counts"`
	Decisions        []SweepDecision           `json:"decisions" nullable:"false"`
}

type SweepDecision struct {
	OAuth *OAuthPreview `json:"oauthPreview,omitempty"`
	// Index into the signed coverage snapshot, never an enforcement input.
	SetupIssue       *int            `json:"setupIssue,omitempty"`
	RequiresApproval bool            `json:"requiresApproval,omitempty"`
	ID               int64           `json:"id"`
	Revision         int64           `json:"revision"`
	Evidence         malware.Finding `json:"evidence"`
	Observed         bool            `json:"observed"`
	Recommendation   string          `json:"recommendation"`
	Reason           string          `json:"reason"`
}

func (db *PostgreSQL) LatestSweepPreview(ctx context.Context) (*SweepPreview, error) {
	var plan *SweepPreview
	err := db.pool.QueryRow(ctx, "SELECT plan FROM sweep_preview").Scan(&plan)
	return plan, err
}

func (db *PostgreSQL) LatestOSVPreview(ctx context.Context) (*SweepPreview, error) {
	var plan *SweepPreview
	err := db.pool.QueryRow(ctx, "SELECT osv_plan FROM sweep_preview").Scan(&plan)
	return plan, err
}

func (db *PostgreSQL) SweepCache(ctx context.Context) (*malware.ArtifactCache, error) {
	var cache malware.ArtifactCache
	err := db.pool.QueryRow(ctx, "SELECT COALESCE(artifact_cache,'{}'::jsonb) FROM sweep_preview").Scan(&cache)
	if err != nil {
		return nil, err
	}
	rules, err := activeWatches(ctx, db.pool)
	if err != nil {
		slog.WarnContext(ctx, "endpoint hints unavailable")
	} else if len(rules) > 0 {
		cache.EndpointHints = make(map[string]bool)
		for _, r := range rules {
			cache.EndpointHints[malware.EndpointHostKey(r.Host)] = true
			cache.EndpointHints[r.Fingerprint] = true
		}
	}
	return &cache, nil
}

func (db *PostgreSQL) RecordSweep(ctx context.Context, s malware.Submission) error {
	osvOnly := s.Event == malware.OSVReportMarker
	var recovered []int64
	var endpoints *EndpointSummary
	var repositories *malware.RepositoryReport
	var followUp *RepositoryFollowUp
	err := db.InTransaction(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var prior *SweepPreview
		updateImages := s.Coverage != nil && !s.Coverage.DigestsOmitted && s.Complete
		var before map[string]string
		if err := tx.QueryRow(ctx, "SELECT CASE WHEN $2 THEN osv_plan ELSE plan END, CASE WHEN $1 THEN image_digests END FROM sweep_preview FOR UPDATE", updateImages, osvOnly).Scan(&prior, &before); err != nil {
			return err
		}
		if prior != nil && !s.ObservedAt.After(prior.ObservedAt) {
			return nil
		}
		if comparableSweeps(s, prior) {
			pins := s.Coverage.Compare(prior.Coverage, prior.ObservedAt, s.ObservedAt, prior.Safety, s.Safety)
			findings, err := missingReleaseFindings(ctx, tx, pins, s.Entries)
			if err != nil {
				return err
			}
			s.Entries = append(s.Entries, findings...)
			s.ToReview += len(findings)
		}
		if err := observeFindings(ctx, tx, s.ObservedAt, s.Entries, false); err != nil {
			return err
		}
		// Read open revisions and their current public listings in a single snapshot.
		rows, err := tx.Query(ctx, `SELECT f.id,f.revision,f.evidence,s.status,s.updated_at,s.value
            FROM sweep_findings f LEFT JOIN servers s ON s.server_name=f.evidence->>'server'
            AND s.version=f.evidence->>'version' AND s.status<>'deleted'
            WHERE NOT f.reviewed AND (NOT $1 OR (f.evidence->>'reason'='malware' AND f.last_seen >= $2))
            ORDER BY f.id`, osvOnly, s.ObservedAt)
		if err != nil {
			return err
		}
		open, err := pgx.CollectRows(rows, pgx.RowToStructByPos[previewRow])
		if err != nil {
			return err
		}
		plan := buildPreview(s, prior, open)
		if err := tx.QueryRow(ctx, "SELECT revision FROM moderation_policy").Scan(&plan.PolicyRevision); err != nil {
			return err
		}
		if osvOnly {
			_, err = tx.Exec(ctx, "UPDATE sweep_preview SET osv_plan=$1", plan)
			return err
		}
		if err := recordRecoveries(ctx, tx, s.Safety); err != nil {
			return err
		}
		if s.Safety != nil {
			recovered = s.Safety.Recovered
		}
		endpoints = reconcileEndpoints(ctx, tx, s)
		plan.Endpoints = endpoints
		repositories = reconcileRepositories(ctx, tx, s, prior, &plan)
		followUp = plan.FollowUp
		plan.Repositories = repositories
		if updateImages {
			plan.Coverage.CompareImages(before, s.ImageDigests)
		}
		_, err = tx.Exec(ctx, `UPDATE sweep_preview SET plan=$1,
            image_digests=CASE WHEN $2 THEN $3 ELSE image_digests END,
            artifact_cache=COALESCE($4::jsonb,artifact_cache)`, plan, updateImages, s.ImageDigests, s.Cache)
		return err
	})
	if err == nil && !osvOnly {
		if len(recovered) > 0 {
			slog.WarnContext(ctx, "REGISTRY_MODERATION_EXCEPTION", "reason", "possible recovery, review before undo", "action_ids", recovered)
		}
		endpoints.notify(ctx)
		notifyRepositories(ctx, repositories, followUp)
	}
	return err
}

func comparableSweeps(s malware.Submission, prior *SweepPreview) bool {
	return s.Coverage != nil && completeSweep(s) && s.ExistenceUnknown == 0 && prior != nil && prior.CoverageComplete && prior.ExistenceUnknown == 0
}

func completeSweep(s malware.Submission) bool {
	return s.Complete && (s.CheckedPackages || s.Event == malware.OSVReportMarker) && !s.ExistenceIncomplete && s.Versions > 0 && s.Packages > 0
}

// Only promote a confirmed pin for the exact active listing observed in both
// sweeps. Look up all candidates together before creating any queue entries.
// The standard verifier and action transaction recheck the listing again.
func missingReleaseFindings(ctx context.Context, tx pgx.Tx, pins []malware.Observation, entries []malware.Finding) ([]malware.Finding, error) {
	if len(pins) == 0 {
		return nil, nil
	}
	counts := map[[2]string]int{}
	for _, f := range entries {
		counts[[2]string{f.Server, f.Version}]++
	}
	names, versions := make([]string, len(pins)), make([]string, len(pins))
	for i, o := range pins {
		counts[[2]string{o.Server, o.Version}]++
		names[i], versions[i] = o.Server, o.Version
	}
	rows, err := tx.Query(ctx, `SELECT p.ord, s.updated_at, s.value
        FROM unnest($1::text[], $2::text[]) WITH ORDINALITY AS p(name, version, ord)
        JOIN servers s ON s.server_name=p.name AND s.version=p.version
        WHERE s.status='active' ORDER BY p.ord`, names, versions)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var findings []malware.Finding
	for rows.Next() {
		var index int
		var updated time.Time
		var listing apiv0.ServerJSON
		if err := rows.Scan(&index, &updated, &listing); err != nil {
			return nil, err
		}
		o := pins[index-1]
		if counts[[2]string{o.Server, o.Version}] != 1 || !updated.Equal(o.UpdatedAt) ||
			listing.WebsiteURL != "" || len(listing.Remotes) != 0 {
			continue
		}
		f := malware.Finding{Reason: malware.ReasonMissingRelease, Server: o.Server, Version: o.Version,
			Status: string(model.StatusActive), RegistryType: o.RegistryType, Package: o.Identifier, PackageVersion: o.Pin}
		if f.ExactBrokenPin(listing.Packages) {
			findings = append(findings, f)
		}
	}
	return findings, rows.Err()
}

type previewRow struct {
	ID, Revision int64
	Evidence     malware.Finding
	Status       *string
	UpdatedAt    *time.Time
	Listing      *apiv0.ServerJSON
}

const (
	wouldDismiss = "would-dismiss"
	wouldHold    = "would-hold"
	wouldRemove  = "would-remove-reference"
	review       = "review"
	wait         = "wait"
)

func buildPreview(s malware.Submission, prior *SweepPreview, open []previewRow) SweepPreview {
	p := SweepPreview{
		Safety: s.Safety, Hosted: s.Hosted, Coverage: s.Coverage, ObservedAt: s.ObservedAt, Versions: s.Versions, Packages: s.Packages,
		ExistenceUnknown: s.ExistenceUnknown, Reported: s.ToReview,
		OSVOnly:          s.Event == malware.OSVReportMarker,
		CoverageComplete: completeSweep(s),
		Counts:           map[string]int{}, Paused: []string{}, Decisions: []SweepDecision{},
	}
	if !p.CoverageComplete {
		p.Paused = append(p.Paused, "incomplete coverage")
	}
	if prior != nil {
		p.PreviousAt = &prior.ObservedAt
	}
	previous := priorCandidates(prior, s.ObservedAt)
	priorOAuth := previousOAuth(prior)
	type target struct{ server, version string }
	current := map[target][]malware.Finding{}
	for _, f := range s.Entries {
		key := target{f.Server, f.Version}
		current[key] = append(current[key], f)
	}
	for _, r := range open {
		f := r.Evidence
		matches := current[target{f.Server, f.Version}]
		d := SweepDecision{ID: r.ID, Revision: r.Revision, Evidence: f}
		for _, entry := range matches {
			if reflect.DeepEqual(entry, f) {
				d.Observed = true
				break
			}
		}
		if p.OSVOnly && (!d.Observed || f.Reason != malware.ReasonMalware) {
			continue
		}
		repeated := prior != nil && previous[r.ID] == r.Revision && r.UpdatedAt != nil && !r.UpdatedAt.After(prior.ObservedAt)
		d.Recommendation, d.Reason = r.recommend(d.Observed, p.CoverageComplete, repeated, len(matches), p.Coverage)
		d.SetupIssue = r.setupIssue(d, len(matches), s.Coverage)
		if len(s.OAuth) > 0 && (d.Recommendation == wait || d.Recommendation == wouldRemove) {
			d.OAuth = r.oauthPreview(s, priorOAuth[d.ID], repeated)
		}
		p.Counts[d.Recommendation]++
		p.Decisions = append(p.Decisions, d)
	}
	p.routeLargeGroups(prior)
	return p
}

func (r previewRow) setupIssue(d SweepDecision, matches int, coverage *malware.Coverage) *int {
	if d.Recommendation == review && d.Observed && r.Listing != nil && r.singleActivePin(matches) &&
		r.Listing.WebsiteURL != "" && len(r.Listing.Remotes) == 0 {
		if i := r.websiteIssue(coverage); i >= 0 && coverage.Issues[i].WebsiteCheck != "" {
			return &i
		}
	}
	return nil
}

// Count proposals before any rechecks. A flaky upstream must never turn an
// oversized incident into an apparently safe subset. Keep the same revisions
// manual if a moderator handles only part of the group between sweeps.
func (p *SweepPreview) routeLargeGroups(prior *SweepPreview) {
	manual := map[int64]int64{}
	if prior != nil {
		for _, d := range prior.Decisions {
			if d.RequiresApproval {
				manual[d.ID] = d.Revision
			}
		}
	}
	// A backlog of newly confirmed npm pins must not pause unrelated rules.
	// Keep an oversized batch manual, including on subsequent deliveries.
	var releases proposalCounts
	servers := map[string]proposalCounts{}
	projects := map[[2]string]proposalCounts{}
	for _, d := range p.Decisions {
		f := d.Evidence
		if f.Reason == malware.ReasonMissingRelease && d.Recommendation == wouldHold && manual[d.ID] != d.Revision {
			releases = releases.add(wouldHold)
		}
		servers[f.Server] = servers[f.Server].add(d.Recommendation)
		projects[f.Project()] = projects[f.Project()].add(d.Recommendation)
	}
	var remaining proposalCounts
	for i := range p.Decisions {
		d := &p.Decisions[i]
		f := d.Evidence
		rev, pending := manual[d.ID]
		d.RequiresApproval = pending && rev == d.Revision
		switch d.Recommendation {
		case wouldHold, wouldRemove, wouldDismiss:
			if servers[f.Server].overLimit() || projects[f.Project()].overLimit() ||
				(f.Reason == malware.ReasonMissingRelease && d.Recommendation == wouldHold && releases.overLimit()) {
				d.RequiresApproval = true
			}
		}
		if !d.RequiresApproval {
			remaining = remaining.add(d.Recommendation)
		}
	}
	if remaining.overLimit() {
		p.Paused = append(p.Paused, "proposal limit exceeded")
	}
}

type proposalCounts struct{ holds, edits, dismissals int }

func (c proposalCounts) add(action string) proposalCounts {
	switch action {
	case wouldHold:
		c.holds++
	case wouldRemove:
		c.edits++
	case wouldDismiss:
		c.dismissals++
	}
	return c
}

func (c proposalCounts) overLimit() bool {
	return c.holds > 20 || c.edits > 100 || c.dismissals > 100
}

// Only adjacent complete scans count. Retry bursts and gaps over 36 hours
// cannot confirm a missing package.
func priorCandidates(prior *SweepPreview, at time.Time) map[int64]int64 {
	if prior == nil || !prior.CoverageComplete || prior.ExistenceUnknown != 0 || at.Sub(prior.ObservedAt) < 6*time.Hour || at.Sub(prior.ObservedAt) > 36*time.Hour {
		return nil
	}
	revisions := map[int64]int64{}
	for _, d := range prior.Decisions {
		if d.Observed && !prior.Safety.Blocks(d.Evidence) && (d.Recommendation == wait || d.Recommendation == wouldHold || d.Recommendation == wouldRemove) {
			revisions[d.ID] = d.Revision
		}
	}
	return revisions
}

func (r previewRow) websiteReview(observed bool) (string, string) {
	f := r.Evidence
	if !observed || r.Listing == nil || r.UpdatedAt == nil || !f.MatchesWebsite(r.Listing.WebsiteURL, *r.UpdatedAt) {
		return review, "Previously flagged website instructions need manual rechecking."
	}
	if f.PackageVersion == "" {
		return review, "Website setup names a package with a malware advisory. No release was specified."
	}
	return review, "Website setup names a release listed in a malware advisory. Review the instructions."
}

func (r previewRow) recommend(observed, complete, repeated bool, matches int, coverage *malware.Coverage) (string, string) {
	f := r.Evidence
	switch {
	case f.Reason == malware.ReasonWebsiteMalware:
		return r.websiteReview(observed)
	case r.Listing == nil || !f.ReferencesPackage(r.Listing.Packages):
		return wouldDismiss, "Listing or package reference is no longer public."
	case f.Reason == malware.ReasonMalware:
		return "verify-malware", "Confirm the exact affected release against the current advisory."
	case f.Reason == malware.ReasonUnchecked:
		return review, "No exact release could be checked."
	case !complete || !observed:
		return review, "No matching observation in a complete current sweep."
	case !r.singleActivePin(matches):
		return review, "Multiple findings, inactive listing or ambiguous package reference."
	default:
		return r.brokenOption(repeated, coverage)
	}
}

func (r previewRow) singleActivePin(matches int) bool {
	return matches == 1 && r.Status != nil && *r.Status == string(model.StatusActive) &&
		r.Evidence.Status == *r.Status && r.Evidence.ExactBrokenPin(r.Listing.Packages)
}

func (r previewRow) brokenOption(repeated bool, coverage *malware.Coverage) (string, string) {
	switch {
	case len(r.Listing.Remotes) == 0 && r.Listing.WebsiteURL != "":
		return review, r.websiteCheck(coverage).ReviewReason()
	case r.Evidence.Reason == malware.ReasonMissingRelease:
		// The registry creates this finding on the second matching sweep.
		// Hosted alternatives remain in the coverage preview even if an edit
		// raced with the live listing lookup.
		if len(r.Listing.Remotes) != 0 {
			return review, "Installation options changed."
		}
		return wouldHold, "Confirmed missing npm release is the only installation option."
	case !repeated:
		return wait, "Requires matching observations in consecutive complete sweeps 6 to 36 hours apart."
	case len(r.Listing.Remotes) == 0:
		return wouldHold, "Broken package is the only installation option."
	case strings.HasPrefix(r.Listing.Remotes[0].URL, "https://"):
		return wouldRemove, "Preserve hosted URLs. Verify availability before removing the package."
	default:
		return review, "Check remaining installation options."
	}
}

// The live website alone prevents a hold, including for an older or truncated
// report. Only use page hints for the exact observed listing and package.
func (r previewRow) websiteCheck(c *malware.Coverage) malware.WebsiteCheck {
	if i := r.websiteIssue(c); i >= 0 {
		return c.Issues[i].WebsiteCheck
	}
	return malware.WebsiteUnchecked
}

func (r previewRow) websiteIssue(c *malware.Coverage) int {
	if c != nil && r.UpdatedAt != nil {
		f := r.Evidence
		for i, o := range c.Issues {
			if o.Server == f.Server && o.Version == f.Version && o.UpdatedAt.Equal(*r.UpdatedAt) &&
				o.RegistryType == f.RegistryType && o.Identifier == f.Package && o.Pin == f.PackageVersion && o.Reason == f.Reason {
				return i
			}
		}
	}
	return -1
}
