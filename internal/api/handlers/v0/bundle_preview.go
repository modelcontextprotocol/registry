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

// Group by listing version and artifact kind. Never turn checks into decisions,
// even if all existing moderation switches are enabled.
func (v *sweepVerifier) checkArtifacts(ctx context.Context, plan *database.SweepPreview, budget int) []database.CoverageCheck {
	type version struct{ server, version, kind string }
	groups := map[version][]int{}
	var order []version
	for i, o := range plan.Coverage.Issues {
		if (o.RegistryType != model.RegistryTypeMCPB && o.RegistryType != model.RegistryTypeOCI) || o.Reason != "missing-release" || o.Recommendation != "review-alternatives" {
			continue
		}
		key := version{o.Server, o.Version, o.RegistryType}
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
		checks = append(checks, v.artifactPreview(entry, plan.Coverage, ids))
	}
	return checks
}

func (v *sweepVerifier) artifactPreview(entry *apiv0.ServerResponse, c *malware.Coverage, ids []int) database.CoverageCheck {
	out := database.CoverageCheck{Issue: ids[0], Recommendation: previewReview, Reason: "Unverified alternative or changed listing"}
	first := c.Issues[ids[0]]
	image := first.RegistryType == model.RegistryTypeOCI
	if image {
		out.ImageIssues = ids
	} else {
		out.BundleIssues = ids
	}
	remaining := entry.Server
	remaining.Packages = nil
	missing := map[[2]string]bool{}
	for _, id := range ids {
		o := c.Issues[id]
		if !matchesObservation(entry, o) || image && o.ImageControl == "" {
			return out
		}
		missing[[2]string{o.Identifier, o.Pin}] = true
	}
	for i, p := range entry.Server.Packages {
		if p.RegistryType == first.RegistryType && missing[[2]string{p.Identifier, p.Version}] && p.RegistryBaseURL == "" {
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
		return soleArtifactPreview(entry, first, out)
	}
	_, out.HostedProtocols = database.HostedResults(entry, v.hosted)
	if len(out.VerifiedPackages) == 0 && len(out.HostedProtocols) == 0 {
		return out
	}
	if !validators.ValidateSubmission(&remaining, validators.ValidationSchemaVersionAndSemantic.WithConfig(v.cfg)).Valid {
		out.Reason = "Remaining listing failed validation"
		return out
	}
	out.Recommendation, out.Reason = previewEdit, "Removing only the confirmed references preserves a verified installation option"
	return out
}

func soleArtifactPreview(entry *apiv0.ServerResponse, first malware.Observation, out database.CoverageCheck) database.CoverageCheck {
	if entry.Server.WebsiteURL != "" {
		out.Reason = first.WebsiteCheck.ReviewReason()
		return out
	}
	if first.RegistryType == model.RegistryTypeOCI {
		if entry.Meta.Official.IsLatest || !first.OnlyOption || len(out.ImageIssues) != 1 || len(entry.Server.Packages) != 1 {
			out.Reason = "Review current or multi-package listing manually"
			return out
		}
		out.Recommendation, out.Reason = previewHold, "Historical version has only a missing tag confirmed against a healthy sibling in both sweeps"
		return out
	}
	out.Recommendation, out.Reason = previewHold, "All installation options are confirmed missing bundles"
	return out
}
