package v0

import (
	"context"
	"time"

	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/malware"
	"github.com/modelcontextprotocol/registry/internal/validators"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

// One preview per listing version. Never turn bundle checks into decisions,
// even if all existing moderation switches are enabled.
func (v *sweepVerifier) checkBundles(ctx context.Context, plan *database.SweepPreview, budget int) []database.CoverageCheck {
	type version struct{ server, version string }
	groups := map[version][]int{}
	var order []version
	for i, o := range plan.Coverage.Issues {
		if o.RegistryType != model.RegistryTypeMCPB || o.Reason != "missing-release" || o.Recommendation != "review-alternatives" {
			continue
		}
		key := version{o.Server, o.Version}
		if len(groups[key]) == 0 {
			order = append(order, key)
		}
		groups[key] = append(groups[key], i)
	}
	// Rotate across large batches instead of always inspecting the first page.
	slot := max(0, plan.ObservedAt.Unix()/int64(8*time.Hour/time.Second))
	var checks []database.CoverageCheck
	for i := range min(budget, len(order)) {
		if ctx.Err() != nil {
			break
		}
		key := order[(int(slot)*budget+i)%len(order)]
		ids := groups[key]
		entry, err := v.listings.GetServerByNameAndVersion(ctx, key.server, key.version, false)
		if err != nil || !matchesObservation(entry, plan.Coverage.Issues[ids[0]]) {
			continue
		}
		checks = append(checks, v.bundlePreview(entry, plan.Coverage, ids))
	}
	return checks
}

func (v *sweepVerifier) bundlePreview(entry *apiv0.ServerResponse, c *malware.Coverage, ids []int) database.CoverageCheck {
	out := database.CoverageCheck{Issue: ids[0], BundleIssues: ids, Recommendation: previewReview, Reason: "Unverified alternative or changed listing"}
	remaining := entry.Server
	remaining.Packages = nil
	missing := map[[2]string]bool{}
	for _, id := range ids {
		o := c.Issues[id]
		if !matchesObservation(entry, o) {
			return out
		}
		missing[[2]string{o.Identifier, o.Pin}] = true
	}
	for i, p := range entry.Server.Packages {
		if p.RegistryType == model.RegistryTypeMCPB && missing[[2]string{p.Identifier, p.Version}] && p.RegistryBaseURL == "" {
			continue
		}
		remaining.Packages = append(remaining.Packages, p)
		if c.VerifiedOption(remaining.Name, remaining.Version, p) {
			out.VerifiedPackages = append(out.VerifiedPackages, i)
		}
	}
	if len(remaining.Packages) == len(entry.Server.Packages) {
		return out
	}
	if len(remaining.Packages) == 0 && len(remaining.Remotes) == 0 {
		if remaining.WebsiteURL != "" {
			out.Reason = c.Issues[ids[0]].WebsiteCheck.ReviewReason()
			return out
		}
		out.Recommendation, out.Reason = previewHold, "All installation options are confirmed missing bundles"
		return out
	}
	_, out.HostedProtocols = database.HostedResults(entry, v.hosted)
	if len(out.VerifiedPackages) == 0 && len(out.HostedProtocols) == 0 {
		return out
	}
	if !validators.ValidateSubmission(&remaining, validators.ValidationSchemaVersionAndSemantic.WithConfig(v.cfg)).Valid {
		out.Reason = "Remaining listing failed validation"
		return out
	}
	out.Recommendation, out.Reason = previewEdit, "Removing only the confirmed bundles preserves a verified installation option"
	return out
}
