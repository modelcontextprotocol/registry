package v0

import (
	"time"

	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/malware"
	"github.com/modelcontextprotocol/registry/internal/validators"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

// Keep each listing's confirmed references together. A single check can
// then validate the exact options left after removing all affected references.
func artifactGroups(c *malware.Coverage, kind string) [][]int {
	type version struct{ server, version string }
	groups := map[version]int{}
	var ordered [][]int
	for i, o := range c.Issues {
		preview := kind == model.RegistryTypeMCPB && o.Recommendation == malware.BundleOutageReview
		if o.RegistryType != kind || o.Reason != malware.ReasonMissingRelease || (!preview && o.Recommendation != "review-alternatives") {
			continue
		}
		key := version{o.Server, o.Version}
		idx, ok := groups[key]
		if !ok {
			idx = len(ordered)
			groups[key] = idx
			ordered = append(ordered, nil)
		}
		ordered[idx] = append(ordered[idx], i)
	}
	return ordered
}

// After security checks, share the supplemental window between images,
// bundles and other packages (1:1:2). Unused slots flow to the other queues.
// Rotate each queue independently so large backlogs cannot pin the first page.
func coverageWindow(at time.Time, budget int, images, bundles, packages [][]int) [][]int {
	slot := max(0, at.Unix()/int64(8*time.Hour/time.Second))
	queues := [3][][]int{images, bundles, packages}
	var order [][]int
	var used [3]int
	for len(order) < budget {
		before := len(order)
		for _, k := range []int{0, 1, 2, 2} {
			q := queues[k]
			if used[k] == len(q) || len(order) == budget {
				continue
			}
			step := max(1, budget/4)
			if k == 2 {
				step *= 2
			}
			order = append(order, q[(int(slot)*step+used[k])%len(q)])
			used[k]++
		}
		if len(order) == before {
			break
		}
	}
	return order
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
	if first.Recommendation == malware.BundleOutageReview {
		return bundleOutagePreview(entry, first, out)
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
	if image && !out.HasImageAlternative(entry.Server.Packages) {
		out.Reason = "Only MCPB bundles were verified as alternatives to the missing image"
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

// This preview never removes references or treats an alternative as broken.
func bundleOutagePreview(entry *apiv0.ServerResponse, o malware.Observation, out database.CoverageCheck) database.CoverageCheck {
	s := entry.Server
	if len(out.BundleIssues) == 1 && o.OnlyOption && matchesObservation(entry, o) &&
		len(s.Packages) == 1 && s.Packages[0].RegistryBaseURL == "" && len(s.Remotes) == 0 && s.WebsiteURL == "" &&
		(s.Repository == nil || o.MatchesBundleRepository(s.Repository.URL)) {
		out.Recommendation = previewHold
		out.Reason = "Preview only. The sole bundle and its repository were unavailable in two sweeps despite healthy GitHub controls."
	}
	return out
}
