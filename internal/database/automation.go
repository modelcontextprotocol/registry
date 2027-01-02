package database

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/registry/internal/malware"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

const automationActor = "registry:signed-sweep"

// Only conflicts detected before the first write can be skipped. Any failure
// once a write starts aborts the transaction, including all earlier actions.
var errDeferred = errors.New("automation candidate changed")

// SaveSweepVerification is only called by the signed ingestion path. No stored
// preview can be replayed as a command. Serialize policy changes and delivery,
// and commit any actions, reviews, recovery data and verified plan together.
func (db *PostgreSQL) SaveSweepVerification(ctx context.Context, result *SweepVerification, choose LatestSelector) error {
	var coverage *malware.Coverage
	var committed bool
	err := db.InTransaction(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var plan *SweepPreview
		if err := tx.QueryRow(ctx, "SELECT CASE WHEN $1 THEN osv_plan ELSE plan END FROM sweep_preview FOR UPDATE", result.OSVOnly).Scan(&plan); err != nil {
			return err
		}
		if plan == nil || plan.OSVOnly != result.OSVOnly || plan.Verification != nil || !plan.ObservedAt.Equal(result.ObservedAt) {
			return nil
		}
		p, err := readPolicy(ctx, tx, true)
		if err != nil {
			return err
		}
		result.Controls = &p
		if err := plan.applySafety(ctx, tx, result); err != nil {
			return err
		}
		result.PreviewOnly = true
		result.Applied = 0
		for i := range result.Decisions {
			result.Decisions[i].ActionID = 0
		}
		plan.Verification = result
		if err := tx.QueryRow(ctx, "INSERT INTO moderation_runs(observed_at,plan) VALUES($1,$2) RETURNING id", plan.ObservedAt.Format(time.RFC3339Nano), plan).Scan(&result.RunID); err != nil {
			return err
		}
		if err := db.processDecisions(ctx, tx, plan, choose); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE moderation_runs SET plan=$1 WHERE id=$2", plan, result.RunID); err != nil {
			return err
		}
		update := "UPDATE sweep_preview SET plan=$1"
		if plan.OSVOnly {
			update = "UPDATE sweep_preview SET osv_plan=$1"
		}
		_, err = tx.Exec(ctx, update, plan)
		coverage = plan.Coverage
		committed = err == nil
		return err
	})
	if err == nil && committed && coverage != nil {
		logCoverage(ctx, result.RunID, coverage)
	}
	if err == nil && committed && result.NeedsAttention {
		slog.WarnContext(ctx, "REGISTRY_MODERATION_EXCEPTION", "run", result.RunID, "paused", len(result.Paused), "reviews", result.Counts[review], "applied", result.Applied)
	}
	return err
}

func ruleFor(row SweepDecision, d VerifiedDecision) string {
	switch {
	case row.RequiresApproval || row.Evidence.Reason == malware.ReasonWebsiteMalware:
		return ""
	case row.Recommendation == wouldDismiss && d.Recommendation == wouldDismiss && row.Evidence.Reason != malware.ReasonMalware:
		return RuleDismiss
	case !row.Observed:
		return ""
	case row.Recommendation == "verify-malware" && d.Recommendation == wouldHold && row.Evidence.Reason == malware.ReasonMalware:
		return RuleMalware
	case row.Recommendation == wouldHold && d.Recommendation == wouldHold:
		return RuleBroken
	case row.Recommendation == wouldRemove && d.Recommendation == wouldRemove:
		return RuleRemove
	default:
		return ""
	}
}

const verificationWindow = 10 * time.Minute

func pauseReason(plan *SweepPreview, maxAge time.Duration) string {
	v := plan.Verification
	switch {
	case v.Controls.Rules[RulePause]:
		return "admin pause"
	case plan.PolicyRevision != v.Controls.Revision || (v.Controls.Revision > 1 && plan.ObservedAt.Before(v.Controls.ChangedAt)):
		return "policy changed since observation"
	case !plan.CoverageComplete || plan.ExistenceUnknown != 0 || len(plan.Decisions) != len(v.Decisions):
		return "incomplete observations"
	case time.Since(plan.ObservedAt) > maxAge || time.Until(plan.ObservedAt) > time.Minute:
		return "expired verification"
	case len(v.NewOpenIDs) > 0 || len(v.AdditionalAffectedVersions) > 0:
		return "unverified additional findings"
	}
	return ""
}

// Restrict aggregate impact across consecutive runs, including retries with
// a new timestamp. Undo does not replenish the budget.
func withinLimits(ctx context.Context, tx pgx.Tx, policy SweepPolicy, rules []string) (bool, error) {
	var holds, edits, dismissals int
	err := tx.QueryRow(ctx, `SELECT count(*) FILTER(WHERE rule IN ('malware','broken','endpoint','image-hold')),
 count(*) FILTER(WHERE rule IN ('remove','image-remove')),count(*) FILTER(WHERE rule='dismiss')
 FROM moderation_actions WHERE acted_at>now()-interval '24 hours'`).Scan(&holds, &edits, &dismissals)
	if err != nil {
		return false, err
	}
	for _, rule := range rules {
		switch rule {
		case RuleMalware, RuleBroken, endpointRuleName, RuleImageHold:
			holds++
		case RuleRemove, RuleImageRemove:
			edits++
		case RuleDismiss:
			dismissals++
		}
	}
	return holds <= min(20, policy.MaxHolds) && edits <= min(100, policy.MaxEdits) && dismissals <= 100, nil
}

func (db *PostgreSQL) processDecisions(ctx context.Context, tx pgx.Tx, plan *SweepPreview, choose LatestSelector) error {
	v := plan.Verification
	if reason := pauseReason(plan, verificationWindow); reason != "" {
		v.Paused = append(v.Paused, reason)
	}
	if len(v.Paused) > 0 {
		v.NeedsAttention = true
		return nil
	}
	if err := plan.assignRules(); err != nil {
		return err
	}
	var rules []string
	for _, d := range v.Decisions {
		if v.Controls.Enabled(d.Rule) {
			rules = append(rules, d.Rule)
		}
	}
	ok, err := withinLimits(ctx, tx, v.Policy, rules)
	if err != nil {
		return err
	}
	if !ok {
		v.Paused = append(v.Paused, "24-hour action limit")
		v.NeedsAttention = true
		return nil
	}
	batch := actionBatch{runID: v.RunID, hosted: plan.Hosted, actor: automationActor, choose: choose}
	for i, row := range plan.Decisions {
		d := &v.Decisions[i]
		if d.Rule == "" || !v.Controls.Enabled(d.Rule) {
			continue
		}
		err := db.applyVerified(ctx, tx, batch, row, d)
		if errors.Is(err, errDeferred) {
			d.Deferred = "Finding or listing changed, or a previous action was reversed"
			v.NeedsAttention = true
			continue
		}
		if err != nil {
			return err
		}
		v.PreviewOnly = false
		v.Applied++
	}
	if err := db.applyEndpointHolds(ctx, tx, plan, choose); err != nil {
		return err
	}
	return db.applyImageActions(ctx, tx, plan, choose)
}

// Lock the open finding first, then the exact server. A restored finding
// stays manual for this evidence revision even on a later signed run.
func lockFinding(ctx context.Context, tx pgx.Tx, row SweepDecision) error {
	var evidence malware.Finding
	err := tx.QueryRow(ctx, `SELECT evidence FROM sweep_findings f
 WHERE id=$1 AND revision=$2 AND NOT reviewed AND NOT EXISTS
 (SELECT 1 FROM moderation_actions a WHERE a.finding_id=f.id AND a.undone_at IS NOT NULL AND a.revision+1=f.revision)
 FOR UPDATE`, row.ID, row.Revision).Scan(&evidence)
	if err != nil {
		return conflictIfMissing(err)
	}
	if !reflect.DeepEqual(evidence, row.Evidence) {
		return ErrFindingChanged
	}
	return nil
}

// Both signed delivery and explicit admin approval enter here after selection.
// The actor and reason come from the authenticated request, never a listing.
type actionBatch struct {
	runID         int64
	hosted        malware.HostedEvidence
	actor, reason string
	preview       bool
	choose        LatestSelector
}

func (db *PostgreSQL) applyVerified(ctx context.Context, tx pgx.Tx, batch actionBatch, row SweepDecision, d *VerifiedDecision) error {
	if err := lockFinding(ctx, tx, row); err != nil {
		if errors.Is(err, ErrFindingChanged) {
			return errDeferred
		}
		return err
	}
	if err := db.AcquirePublishLock(ctx, tx, d.Server); err != nil {
		return err
	}
	entry, err := db.GetServerByNameAndVersion(ctx, tx, d.Server, d.Version, false)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if !matchesLive(row.Evidence, d, entry, batch.hosted) {
		return errDeferred
	}
	if batch.preview {
		return nil
	}
	return db.writeDecision(ctx, tx, batch, d, entry)
}

func matchesLive(f malware.Finding, d *VerifiedDecision, entry *apiv0.ServerResponse, hosted malware.HostedEvidence) bool {
	if d.Rule == RuleDismiss {
		return entry == nil || !f.ReferencesPackage(entry.Server.Packages)
	}
	if entry == nil || entry.Meta.Official == nil || entry.Meta.Official.Status != model.StatusActive || d.ListingUpdatedAt == nil || !entry.Meta.Official.UpdatedAt.Equal(*d.ListingUpdatedAt) {
		return false
	}
	if d.Rule == RuleMalware {
		return slices.Contains(d.AffectedListings, [2]string{f.Version, f.PackageVersion}) && slices.ContainsFunc(entry.Server.Packages, func(pkg model.Package) bool {
			return pkg.RegistryType == f.RegistryType && pkg.Identifier == f.Package && pkg.Version == f.PackageVersion
		})
	}
	if !f.ExactBrokenPin(entry.Server.Packages) {
		return false
	}
	if d.Rule == RuleBroken {
		return len(entry.Server.Remotes) == 0 && entry.Server.WebsiteURL == ""
	}
	status, protocols := HostedResults(entry, hosted)
	return d.Rule == RuleRemove && d.RemovalRevision != "" && len(protocols) > 0 && slices.Equal(protocols, d.HostedProtocols) && slices.Equal(status, d.HostedStatus)
}

func (db *PostgreSQL) writeDecision(ctx context.Context, tx pgx.Tx, batch actionBatch, d *VerifiedDecision, entry *apiv0.ServerResponse) error {
	reason := batch.reason
	if reason == "" {
		reason = d.Reason
	}
	var written *time.Time
	outcome := "dismissed"
	if d.Rule != RuleDismiss {
		outcome = "actioned"
		if err := setAudit(ctx, tx, batch.actor, d.Rule, reason); err != nil {
			return err
		}
		var updated *apiv0.ServerResponse
		var err error
		if d.Rule == RuleRemove {
			remaining := entry.Server
			remaining.Packages = nil
			updated, err = db.UpdateServer(ctx, tx, d.Server, d.Version, &remaining)
		} else {
			updated, err = db.changeHold(ctx, tx, d.Server, d.Version, model.StatusDeleted, &d.Reason, batch.choose)
		}
		if err != nil {
			return err
		}
		written = &updated.Meta.Official.UpdatedAt
	} else {
		entry = nil
	}
	if err := reviewFinding(ctx, tx, d.ID, d.Revision, batch.actor, outcome, reason); err != nil {
		return err
	}
	return tx.QueryRow(ctx, `INSERT INTO moderation_actions(run_id,finding_id,revision,rule,previous_listing,written_at)
 VALUES($1,$2,$3,$4,$5,$6) RETURNING id`, batch.runID, d.ID, d.Revision, d.Rule, entry, written).Scan(&d.ActionID)
}

func setAudit(ctx context.Context, tx pgx.Tx, actor, rule, reason string) error {
	action := "status"
	if rule == "undo-reference" {
		action = "edit"
	}
	if rule == RuleRemove || rule == RuleImageRemove {
		action = "remove-package"
	}
	data, err := json.Marshal(ModerationAction{Actor: actor, Action: action, Reason: reason, Rule: rule})
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "SELECT set_config('registry.moderation',$1,true)", string(data))
	return err
}

func (db *PostgreSQL) changeHold(ctx context.Context, tx pgx.Tx, name, version string, status model.Status, message *string, choose LatestSelector) (*apiv0.ServerResponse, error) {
	entry, err := db.SetServerStatus(ctx, tx, name, version, status, message, true)
	if err != nil {
		return nil, err
	}
	versions, err := db.ListVersionMetadata(ctx, tx, name)
	if err != nil {
		return nil, err
	}
	return entry, db.SetLatestVersion(ctx, tx, name, choose(versions))
}

func logCoverage(ctx context.Context, run int64, c *malware.Coverage) {
	omitted := 0
	if c.DigestsOmitted {
		omitted = 1
	}
	for kind, n := range c.Ecosystems {
		if n == nil {
			continue
		}
		// Fixed fields only. Keep URLs, identifiers and hashes out of log labels.
		slog.InfoContext(ctx, "REGISTRY_SWEEP_COVERAGE", "run", run, "ecosystem", kind,
			"total", n.Total, "verified", n.Verified, "skipped", n.Skipped,
			"inconclusive", n.Inconclusive, "awaiting", n.Awaiting, "confirmed", n.Confirmed,
			"deferred", n.Deferred, "cache_hits", n.CacheHits,
			"review", n.Review, "osv_checked", n.OSVChecked, "malware", n.Malware,
			"integrity_checked", n.IntegrityChecked, "integrity_unknown", n.IntegrityUnknown,
			"omitted", c.Omitted, "tag_changes", len(c.TagChanges), "baseline_omitted", omitted)
	}
}

func (plan *SweepPreview) assignRules() error {
	v := plan.Verification
	for i, row := range plan.Decisions {
		d := &v.Decisions[i]
		if d.ID != row.ID || d.Revision != row.Revision || d.Server != row.Evidence.Server || d.Version != row.Evidence.Version {
			return ErrFindingChanged
		}
		d.Rule = ruleFor(row, *d)
		if plan.OSVOnly && d.Rule != "" && d.Rule != RuleMalware {
			return ErrFindingChanged
		}
		if d.Rule != "" && d.Rule != RuleDismiss && plan.Safety.Blocks(row.Evidence) {
			d.Deferred = "Provider health check failed"
			d.Rule = ""
			v.NeedsAttention = true
			continue
		}
		if d.Rule == "" && slices.Contains([]string{wouldHold, wouldRemove, wouldDismiss}, d.Recommendation) {
			d.Deferred = "Requires individual review"
			v.NeedsAttention = true
		}
	}
	return nil
}
