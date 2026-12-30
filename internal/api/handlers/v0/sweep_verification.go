package v0

import (
	"context"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/malware"
	"github.com/modelcontextprotocol/registry/internal/service"
	"github.com/modelcontextprotocol/registry/internal/validators"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

const (
	previewHold    = "would-hold"
	previewEdit    = "would-remove-reference"
	previewDismiss = "would-dismiss"
	previewVerify  = "verify-malware"
	previewReview  = "review"
	previewWait    = "wait"
)

type listingReader interface {
	GetServerByNameAndVersion(context.Context, string, string, bool) (*apiv0.ServerResponse, error)
	GetAllVersionsByServerName(context.Context, string, bool) ([]*apiv0.ServerResponse, error)
}

type sweepVerifier struct {
	listings listingReader
	cfg      *config.Config
	check    interface {
		ExplicitVersions(context.Context, malware.Finding) map[string]bool
		Missing(context.Context, malware.Finding) bool
	}
	dismiss func(context.Context, int64, int64) (*database.DismissalPreview, error)
	hosted  malware.HostedEvidence
}

func newSweepVerifier(store database.ModerationStore, registry listingReader, cfg *config.Config, hosted malware.HostedEvidence) (sweepVerifier, *malware.Rechecker) {
	check := malware.NewRechecker(cfg.OSVAPIURL)
	v := sweepVerifier{listings: registry, cfg: cfg, check: check, hosted: hosted,
		dismiss: func(ctx context.Context, id, rev int64) (*database.DismissalPreview, error) {
			return store.SweepDismissal(ctx, id, rev, "", nil)
		}}
	return v, check
}

// Network checks run after the ingestion transaction releases its locks.
// A duplicate delivery can finish an interrupted verification.
func verifySweep(ctx context.Context, store database.ModerationStore, registry service.RegistryService, cfg *config.Config, s malware.Submission) error {
	at := s.ObservedAt
	load := store.LatestSweepPreview
	if s.Event == malware.OSVReportMarker {
		load = store.LatestOSVPreview
	}
	plan, err := load(ctx)
	if err != nil || plan == nil || plan.Verification != nil || !plan.ObservedAt.Equal(at) {
		return err
	}
	v, check := newSweepVerifier(store, registry, cfg, plan.Hosted)
	check.RespectSafety(plan.Safety)
	// Leave time in the signed request for storing the result, even if a
	// registry times out. Never treat an unanswered check as confirmation.
	bounded, cancel := context.WithTimeout(ctx, 22*time.Second)
	defer cancel()
	results, timedOut := v.verifyAll(bounded, plan, check.ReviewPins)
	open := map[int64]database.SweepFinding{}
	var after int64
	for {
		rows, err := store.ListFindings(ctx, after, 500, false)
		if err != nil {
			return err
		}
		for _, row := range rows {
			after = row.ID
			// Only malware observations from this delivery (or newer) belong to
			// this verification. PostgreSQL stores timestamps to microseconds.
			if plan.OSVOnly && (row.Evidence.Reason != malware.ReasonMalware || row.LastSeen.Before(at.Truncate(time.Microsecond))) {
				continue
			}
			open[row.ID] = row
		}
		if len(rows) < 500 {
			break
		}
	}
	result := summarizeSweep(plan, results, open, cfg)
	result.OSVOnly = plan.OSVOnly
	if plan.Coverage != nil {
		result.CoverageChecks = v.checkCoverage(bounded, plan, check.ConfirmPreviewAdvisory)
	}
	result.Safety = check.MergeSafety(plan.Safety)
	result.Cooldowns = check.Cooldowns()
	if timedOut {
		result.Paused = append(result.Paused, "verification timed out")
		result.NeedsAttention = true
	}
	return store.SaveSweepVerification(ctx, result, service.LatestVersion)
}

// Keep result positions aligned with the signed decisions. Only hold checks
// run concurrently. Hosted results come from the signed sweep.
func (v *sweepVerifier) verifyAll(ctx context.Context, plan *database.SweepPreview, reviewPins func(context.Context, []malware.Finding) map[int]bool) ([]database.VerifiedDecision, bool) {
	results := make([]database.VerifiedDecision, len(plan.Decisions))
	var holds, manual []int
	var findings []malware.Finding
	for i, row := range plan.Decisions {
		switch {
		case row.RequiresApproval:
			manual = append(manual, i)
			findings = append(findings, row.Evidence)
		case row.Recommendation == previewHold:
			holds = append(holds, i)
		default:
			results[i] = v.verify(ctx, row, plan.ObservedAt)
		}
	}
	for chunk := range slices.Chunk(holds, 4) {
		var wg sync.WaitGroup
		for _, i := range chunk {
			wg.Go(func() { results[i] = v.verify(ctx, plan.Decisions[i], plan.ObservedAt) })
		}
		wg.Wait()
	}
	timedOut := ctx.Err() != nil
	if len(manual) == 0 {
		return results, timedOut
	}

	// Supplement manual proposals only after all eligible checks finish.
	// Unavailable or slow manual evidence cannot authorize any action.
	extra, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	missing := reviewPins(extra, findings)
	for j, i := range manual {
		row := plan.Decisions[i]
		reason := "Oversized group requires individual verification and approval"
		if missing[j] && row.Observed {
			reason = "PyPI index and release metadata confirm missing files. Admin approval required"
		}
		results[i] = database.VerifiedDecision{ID: row.ID, Revision: row.Revision, Server: row.Evidence.Server, Version: row.Evidence.Version,
			Recommendation: previewReview, Reason: reason, Deferred: "Oversized group requires admin approval"}
	}
	return results, timedOut
}

func sweepPolicy(cfg *config.Config) database.SweepPolicy {
	return database.SweepPolicy{
		MaxHolds: min(cfg.SweepMaxHolds, 20), MaxEdits: min(cfg.SweepMaxEdits, 100),
		Manual: append([]string{}, cfg.SweepManual...),
	}
}

func summarizeSweep(plan *database.SweepPreview, results []database.VerifiedDecision, open map[int64]database.SweepFinding, cfg *config.Config) *database.SweepVerification {
	policy := sweepPolicy(cfg)
	result := &database.SweepVerification{
		PreviewOnly: true, ObservedAt: plan.ObservedAt, Paused: append([]string{}, plan.Paused...), Policy: policy,
		Counts: map[string]int{}, Decisions: results, AdditionalAffectedVersions: [][2]string{},
	}
	rules := map[string]string{previewHold: "broken", previewEdit: "remove", previewDismiss: "dismiss", previewVerify: "malware"}
	targets, related := map[[2]string]bool{}, map[[2]string]bool{}
	if len(results) != len(plan.Decisions) {
		result.Paused = append(result.Paused, "incomplete verification")
		result.NeedsAttention = true
		return result
	}
	for i := range results {
		row := plan.Decisions[i]
		d := &results[i]
		current, ok := open[row.ID]
		delete(open, row.ID)
		rule := rules[row.Recommendation]
		switch {
		case !ok:
			d.Recommendation, d.Reason = "handled", "Already reviewed"
		case current.Revision != row.Revision || !reflect.DeepEqual(current.Evidence, row.Evidence):
			d.Recommendation, d.Reason = previewReview, "Evidence changed"
		case slices.Contains(policy.Manual, rule) && slices.Contains([]string{previewHold, previewEdit, previewDismiss}, d.Recommendation):
			d.Recommendation, d.Reason = previewReview, "Manual review requested for "+rule
		}
		if d.Recommendation == previewHold {
			targets[[2]string{d.Server, d.Version}] = true
		}
		if d.Recommendation != "handled" {
			for _, match := range d.AffectedListings {
				related[[2]string{d.Server, match[0]}] = true
			}
		}
		result.Counts[d.Recommendation]++
	}
	for pair := range related {
		if !targets[pair] {
			result.AdditionalAffectedVersions = append(result.AdditionalAffectedVersions, pair)
		}
	}
	sortPairs(result.AdditionalAffectedVersions)
	result.NewOpenIDs = slices.AppendSeq([]int64{}, maps.Keys(open))
	slices.Sort(result.NewOpenIDs)
	if len(targets)+len(result.AdditionalAffectedVersions) > policy.MaxHolds || result.Counts[previewEdit] > policy.MaxEdits {
		result.Paused = append(result.Paused, "policy limit exceeded")
	}
	if cfg.SweepPaused {
		result.Paused = append(result.Paused, "operator pause")
	}
	result.NeedsAttention = len(result.Paused) > 0 || len(result.NewOpenIDs) > 0 || len(related) > 0 || result.Counts[previewReview] > 0
	return result
}

func sortPairs(pairs [][2]string) {
	slices.SortFunc(pairs, func(a, b [2]string) int { return slices.Compare(a[:], b[:]) })
}

func (v *sweepVerifier) verify(ctx context.Context, row database.SweepDecision, at time.Time) database.VerifiedDecision {
	f := row.Evidence
	d := database.VerifiedDecision{ID: row.ID, Revision: row.Revision, Server: f.Server, Version: f.Version, Recommendation: previewReview, Reason: "Recheck failed or returned ambiguous evidence"}
	if ctx.Err() != nil {
		return d
	}
	switch row.Recommendation {
	case previewDismiss:
		check, err := v.dismiss(ctx, row.ID, row.Revision)
		if err == nil && check.Reason != "" && reflect.DeepEqual(check.Evidence, f) {
			d.Recommendation, d.Reason = previewDismiss, check.Reason
		}
	case previewVerify:
		v.advisory(ctx, f, &d)
	case previewHold, previewEdit:
		v.broken(ctx, row, at, &d)
	case previewWait:
		d.Recommendation, d.Reason = previewWait, row.Reason
	case previewReview:
		d.Reason = row.Reason
	}
	return d
}

func (v *sweepVerifier) advisory(ctx context.Context, f malware.Finding, d *database.VerifiedDecision) {
	affected := v.check.ExplicitVersions(ctx, f)
	if len(affected) == 0 {
		d.Reason = "No explicit current advisory match"
		return
	}
	versions, err := v.listings.GetAllVersionsByServerName(ctx, f.Server, false)
	if err != nil {
		d.Reason = "Incomplete version inventory"
		return
	}
	matches := map[[2]string]bool{}
	for _, entry := range versions {
		if entry.Server.Name != f.Server {
			continue
		}
		for _, pkg := range entry.Server.Packages {
			if affected[pkg.Version] && pkg.RegistryType == f.RegistryType && pkg.Identifier == f.Package && publicSource(pkg) {
				matches[[2]string{entry.Server.Version, pkg.Version}] = true
				if entry.Server.Version == f.Version && pkg.Version == f.PackageVersion && entry.Meta.Official != nil {
					d.ListingUpdatedAt = &entry.Meta.Official.UpdatedAt
				}
			}
		}
	}
	d.AffectedListings = slices.Collect(maps.Keys(matches))
	sortPairs(d.AffectedListings)
	d.Reason = "Flagged release no longer matches"
	if matches[[2]string{f.Version, f.PackageVersion}] {
		d.Recommendation, d.Reason = previewHold, "Exact release confirmed by a current malware advisory"
	}
}

func publicSource(p model.Package) bool {
	base := strings.TrimRight(p.RegistryBaseURL, "/")
	return base == "" || p.RegistryType == model.RegistryTypeNPM && base == model.RegistryURLNPM ||
		p.RegistryType == model.RegistryTypePyPI && (base == model.RegistryURLPyPI || base == model.RegistryURLPyPI+"/simple")
}

func (v *sweepVerifier) broken(ctx context.Context, row database.SweepDecision, at time.Time, d *database.VerifiedDecision) {
	f := row.Evidence
	if !row.Observed || !v.check.Missing(ctx, f) {
		d.Reason = "Missing release could not be reconfirmed"
		return
	}
	entry, err := v.listings.GetServerByNameAndVersion(ctx, f.Server, f.Version, false)
	if err != nil {
		d.Reason = "Listing unavailable"
		return
	}
	meta := entry.Meta.Official
	if meta == nil || meta.Status != model.StatusActive || meta.UpdatedAt.IsZero() || meta.UpdatedAt.After(at) || entry.Server.Name != f.Server || entry.Server.Version != f.Version || !f.ExactBrokenPin(entry.Server.Packages) {
		d.Reason = "Listing changed or package ambiguous"
		return
	}
	d.ListingUpdatedAt = &meta.UpdatedAt
	if row.Recommendation == previewHold && len(entry.Server.Remotes) == 0 {
		if entry.Server.WebsiteURL != "" {
			d.Reason = malware.WebsiteUnchecked.ReviewReason()
			return
		}
		d.Recommendation, d.Reason = previewHold, "Only installation option still missing"
		return
	}
	if row.Recommendation != previewEdit || len(entry.Server.Remotes) == 0 {
		d.Reason = "Installation options changed"
		return
	}
	v.removal(entry, d)
}

func (v *sweepVerifier) removal(entry *apiv0.ServerResponse, d *database.VerifiedDecision) {
	pkg := entry.Server.Packages[0]
	plan, err := planRemoval(entry, packageReference{pkg.RegistryType, pkg.Identifier, pkg.Version, pkg.RegistryBaseURL})
	if err != nil || len(plan.Remaining.Packages) != 0 || !reflect.DeepEqual(plan.Remaining.Remotes, entry.Server.Remotes) ||
		!validators.ValidateSubmission(&plan.Remaining, validators.ValidationSchemaVersionAndSemantic.WithConfig(v.cfg)).Valid {
		d.Reason = "Remaining listing could not be validated"
		return
	}
	d.RemovalRevision = plan.Revision
	d.HostedStatus, d.HostedProtocols = database.HostedResults(entry, v.hosted)
	switch {
	case len(d.HostedProtocols) > 0:
		d.Recommendation, d.Reason = previewEdit, "Removal preserves hosted URLs and MCP initialization and tool discovery succeeded"
	case slices.Contains(d.HostedStatus, http.StatusUnauthorized):
		d.Reason = "Hosted alternative requires authentication"
	default:
		d.Reason = "Hosted alternative unverified"
	}
}

// Keep explicit security checks ahead of all supplemental availability
// checks. The budget counts attempted listing reads, including stale rows.
func coverageQueue(plan *database.SweepPreview) ([][]int, map[int]malware.Finding) {
	advisory := map[[5]string]malware.Finding{}
	for _, d := range plan.Decisions {
		f := d.Evidence
		if d.Observed && f.Reason == malware.ReasonMalware && (f.RegistryType == model.RegistryTypeNuGet || f.RegistryType == model.RegistryTypeCargo) {
			advisory[[5]string{f.RegistryType, f.Package, f.PackageVersion, f.Server, f.Version}] = f
		}
	}
	const budget = 100
	matched := map[int]malware.Finding{}
	var security, packages [][]int
	for i, o := range plan.Coverage.Issues {
		if o.RegistryType == model.RegistryTypeMCPB || o.RegistryType == model.RegistryTypeOCI {
			continue
		}
		f, found := advisory[[5]string{o.RegistryType, o.Identifier, o.Pin, o.Server, o.Version}]
		if found && o.Reason == malware.ReasonMalware {
			matched[i] = f
			security = append(security, []int{i})
		} else if o.Recommendation == "review-alternatives" {
			packages = append(packages, []int{i})
		}
	}
	images := artifactGroups(plan.Coverage, model.RegistryTypeOCI)
	bundles := artifactGroups(plan.Coverage, model.RegistryTypeMCPB)
	security = security[:min(budget, len(security))]
	return append(security, coverageWindow(plan.ObservedAt, budget-len(security), images, bundles, packages)...), matched
}

// Only use the remaining verification budget, after processing all existing
// decisions. A failed check leaves the coverage observation up for review.
func (v *sweepVerifier) checkCoverage(ctx context.Context, plan *database.SweepPreview, confirm func(context.Context, malware.Finding) bool) []database.CoverageCheck {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	var checks []database.CoverageCheck
	order, matched := coverageQueue(plan)
	for _, ids := range order {
		if ctx.Err() != nil {
			break
		}
		i := ids[0]
		o := plan.Coverage.Issues[i]
		entry, err := v.listings.GetServerByNameAndVersion(ctx, o.Server, o.Version, false)
		if err != nil || !matchesObservation(entry, o) {
			continue
		}
		if f, security := matched[i]; security {
			if confirm(ctx, f) {
				checks = append(checks, database.CoverageCheck{Issue: i, Recommendation: previewHold, Reason: "Explicit malware advisory confirmed for this release"})
			}
			continue
		}
		if o.RegistryType == model.RegistryTypeMCPB || o.RegistryType == model.RegistryTypeOCI {
			checks = append(checks, v.artifactPreview(entry, plan.Coverage, ids))
			continue
		}
		if len(entry.Server.Packages) != 1 || len(entry.Server.Remotes) == 0 {
			continue
		}
		d := database.VerifiedDecision{Recommendation: previewReview}
		v.removal(entry, &d)
		checks = append(checks, database.CoverageCheck{Issue: i, Recommendation: d.Recommendation, Reason: d.Reason, HostedProtocols: d.HostedProtocols})
	}
	return checks
}

func matchesObservation(entry *apiv0.ServerResponse, o malware.Observation) bool {
	if entry == nil || entry.Meta.Official == nil || entry.Meta.Official.Status != model.StatusActive || o.UpdatedAt.IsZero() || !entry.Meta.Official.UpdatedAt.Equal(o.UpdatedAt) || entry.Server.Name != o.Server || entry.Server.Version != o.Version {
		return false
	}
	return slices.ContainsFunc(entry.Server.Packages, func(p model.Package) bool {
		return p.RegistryType == o.RegistryType && p.Identifier == o.Identifier && p.Version == o.Pin
	})
}
