package database

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

// Only the registry's grouped image verifier can propose an image action.
// Source outages, repository diagnostics, missing bundles and ordinary
// package observations never enter these two rules.
func (p *SweepPreview) imageRule(check CoverageCheck) string {
	if len(check.ImageIssues) == 0 || len(check.BundleIssues) != 0 || check.Issue != check.ImageIssues[0] ||
		check.Issue < 0 || check.Issue >= len(p.Coverage.Issues) {
		return ""
	}
	first := p.Coverage.Issues[check.Issue]
	if !p.Coverage.ConfirmedImage(first) || first.UpdatedAt.IsZero() || first.UpdatedAt.After(p.ObservedAt) {
		return ""
	}
	if !p.completeImageGroup(check) {
		return ""
	}
	switch check.Recommendation {
	case wouldHold:
		if first.OnlyOption && len(check.ImageIssues) == 1 {
			return RuleImageHold
		}
	case wouldRemove:
		if !first.OnlyOption {
			return RuleImageRemove
		}
	}
	return ""
}

func (p *SweepPreview) completeImageGroup(check CoverageCheck) bool {
	first := p.Coverage.Issues[check.Issue]
	// Never split a listing across actions or act alongside another finding.
	for _, row := range p.Decisions {
		if row.Evidence.Server == first.Server && row.Evidence.Version == first.Version {
			return false
		}
	}
	var group []int
	for i, o := range p.Coverage.Issues {
		if o.Server != first.Server || o.Version != first.Version {
			continue
		}
		if !o.UpdatedAt.Equal(first.UpdatedAt) || !p.Coverage.ConfirmedImage(o) || p.Safety.BlocksObservation(o) {
			return false
		}
		group = append(group, i)
	}
	return slices.Equal(check.ImageIssues, group)
}

func (db *PostgreSQL) applyImageActions(ctx context.Context, tx pgx.Tx, p *SweepPreview, choose LatestSelector) error {
	v := p.Verification
	if p.Coverage == nil || p.PreviousAt == nil || p.ObservedAt.Sub(*p.PreviousAt) < 6*time.Hour || p.ObservedAt.Sub(*p.PreviousAt) > 36*time.Hour {
		return nil
	}
	var candidates []*CoverageCheck
	var rules []string
	for i := range v.CoverageChecks {
		c := &v.CoverageChecks[i]
		c.Rule, c.ActionID, c.Deferred = p.imageRule(*c), 0, ""
		if c.Rule == "" || !v.Controls.Enabled(c.Rule) {
			continue
		}
		if slices.Contains(v.Policy.Manual, c.Rule) {
			c.Deferred = "Manual review requested"
			v.NeedsAttention = true
			continue
		}
		candidates = append(candidates, c)
		rules = append(rules, c.Rule)
	}
	if len(candidates) == 0 {
		return nil
	}
	// Existing package and endpoint actions have already spent their share.
	ok, err := withinLimits(ctx, tx, v.Policy, rules)
	if err != nil {
		return err
	}
	for _, check := range candidates {
		if !ok {
			check.Deferred = "24-hour action limit"
			v.NeedsAttention = true
			continue
		}
		err := db.applyImageAction(ctx, tx, p, check, choose)
		if errors.Is(err, errDeferred) {
			check.Deferred = "Listing, moderation history or installation evidence changed"
			v.NeedsAttention = true
			continue
		}
		if err != nil {
			return err
		}
		v.PreviewOnly = false
		v.Applied++
	}
	return nil
}

// HasImageAlternative requires a verified installation path independent of
// MCPB bundles. VerifiedPackages indexes the original listing before removal.
func (c *CoverageCheck) HasImageAlternative(packages []model.Package) bool {
	if len(c.HostedProtocols) > 0 {
		return true
	}
	return slices.ContainsFunc(c.VerifiedPackages, func(i int) bool {
		return i >= 0 && i < len(packages) && packages[i].RegistryType != model.RegistryTypeMCPB
	})
}

// Rebuild the edit from the locked revision, preserving every field except
// the exact set of missing public OCI references. Recheck the verifier's
// alternative against the same signed snapshot, including the package pin
// or remote position and the listing timestamp.
func (p *SweepPreview) imageChange(entry *apiv0.ServerResponse, check *CoverageCheck) (apiv0.ServerJSON, bool) {
	remaining := entry.Server
	remaining.Packages = nil
	missing := map[string]bool{}
	for _, id := range check.ImageIssues {
		missing[p.Coverage.Issues[id].Identifier] = false
	}
	var verified []int
	for i, pkg := range entry.Server.Packages {
		if _, ok := missing[pkg.Identifier]; ok && pkg.RegistryType == model.RegistryTypeOCI && pkg.RegistryBaseURL == "" && pkg.Version == "" {
			missing[pkg.Identifier] = true
			continue
		}
		remaining.Packages = append(remaining.Packages, pkg)
		if p.Coverage.VerifiedOption(remaining.Name, remaining.Version, pkg) && (p.Safety == nil || p.Safety.AllowsOption(pkg)) {
			verified = append(verified, i)
		}
	}
	for _, found := range missing {
		if !found {
			return remaining, false
		}
	}
	if check.Rule == RuleImageHold {
		return remaining, !entry.Meta.Official.IsLatest && len(entry.Server.Packages) == 1 && len(remaining.Remotes) == 0 && remaining.WebsiteURL == ""
	}
	_, protocols := HostedResults(entry, p.Hosted)
	return remaining, slices.Equal(verified, check.VerifiedPackages) && slices.Equal(protocols, check.HostedProtocols) &&
		check.HasImageAlternative(entry.Server.Packages)
}

func (db *PostgreSQL) applyImageAction(ctx context.Context, tx pgx.Tx, p *SweepPreview, check *CoverageCheck, choose LatestSelector) error {
	o := p.Coverage.Issues[check.Issue]
	if err := db.AcquirePublishLock(ctx, tx, o.Server); err != nil {
		return err
	}
	entry, err := db.GetServerByNameAndVersion(ctx, tx, o.Server, o.Version, false)
	if errors.Is(err, ErrNotFound) {
		return errDeferred
	}
	if err != nil {
		return err
	}
	if time.Since(p.ObservedAt) > 2*time.Minute || entry.Meta.Official.Status != model.StatusActive || !entry.Meta.Official.UpdatedAt.Equal(o.UpdatedAt) {
		return errDeferred
	}
	remaining, ok := p.imageChange(entry, check)
	if !ok {
		return errDeferred
	}
	var allowed bool
	err = tx.QueryRow(ctx, `SELECT
   COALESCE((SELECT action FROM moderation_history WHERE requested_revision IS NULL AND target=$1 AND version=$2 ORDER BY id DESC LIMIT 1),'') NOT IN ('restore','automation-undo')
   AND ($3::boolean OR EXISTS(SELECT 1 FROM servers WHERE server_name=$1 AND version<>$2 AND is_latest AND status='active'))`,
		o.Server, o.Version, check.Rule == RuleImageRemove).Scan(&allowed)
	if err != nil {
		return err
	}
	if !allowed {
		return errDeferred
	}
	if check.Rule == RuleImageRemove && len(remaining.Remotes) > 0 {
		_, err = checkEndpointRules(ctx, tx, []endpointListing{{Listing: remaining}})
		if errors.Is(err, ErrEndpointBlocked) {
			return errDeferred
		}
		if err != nil {
			return err
		}
	}
	if err = setAudit(ctx, tx, automationActor, check.Rule, check.Reason); err != nil {
		return err
	}
	var updated *apiv0.ServerResponse
	if check.Rule == RuleImageRemove {
		updated, err = db.UpdateServer(ctx, tx, o.Server, o.Version, &remaining)
	} else {
		updated, err = db.changeHold(ctx, tx, o.Server, o.Version, model.StatusDeleted, &check.Reason, choose)
	}
	if err != nil {
		return err
	}
	return tx.QueryRow(ctx, `INSERT INTO moderation_actions(run_id,image_issue,revision,rule,previous_listing,written_at)
 VALUES($1,$2,$3,$4,$5,$6) RETURNING id`, p.Verification.RunID, check.Issue, p.PolicyRevision, check.Rule, entry, updated.Meta.Official.UpdatedAt).Scan(&check.ActionID)
}
