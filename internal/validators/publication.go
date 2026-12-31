package validators

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/egress"
	"github.com/modelcontextprotocol/registry/internal/malware"
	"github.com/modelcontextprotocol/registry/internal/validators/registries"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"golang.org/x/time/rate"
)

func (r *ValidationResult) onlineIssue(path, reference, message string, severity ValidationIssueSeverity) {
	r.AddIssue(NewValidationIssue(ValidationIssueTypeOnline, path, message, severity, reference))
}

func (r *ValidationResult) inconclusive(path, reference, message string) {
	r.onlineIssue(path, reference, message, ValidationIssueSeverityInconclusive)
}

func (r *ValidationResult) packageFailure(index int, err error) {
	path := fmt.Sprintf("packages[%d]", index)
	code := apiv0.PackageInvalid
	var failure *registries.ValidationError
	if errors.As(err, &failure) {
		code = failure.Code
	}
	if code == apiv0.PackageRegistryUnavailable || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		// Ownership is mandatory. A provider failure prevents publication but
		// is never evidence that a package is missing.
		issue := NewValidationIssue(ValidationIssueTypeOnline, path, "Required package verification could not complete. Retry later before publishing.", ValidationIssueSeverityInconclusive, apiv0.PackageRegistryUnavailable)
		issue.Required = true
		r.AddIssue(issue)
		return
	}
	r.onlineIssue(path, code, err.Error(), ValidationIssueSeverityError)
}

func (r *ValidationResult) verifyBundle(ctx context.Context, index int, pkg model.Package, digest func(context.Context, model.Package) string) error {
	path := fmt.Sprintf("packages[%d].fileSha256", index)
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	actual := digest(ctx, pkg)
	switch {
	case actual == "":
		r.inconclusive(path, "bundle-unverified", "Could not verify a complete binary download within the 16 MiB limit. Check the release and SHA-256 locally.")
	case strings.EqualFold(actual, pkg.FileSHA256):
	default:
		err := errors.New("MCPB release SHA-256 does not match fileSha256. Verify the release asset and regenerate the checksum")
		r.onlineIssue(path, "bundle-digest-mismatch", err.Error(), ValidationIssueSeverityError)
		return &registries.ValidationError{RegistryType: model.RegistryTypeMCPB, Code: apiv0.PackageInvalid, Err: err}
	}
	return nil
}

// Bound additional egress per replica. These checks are advisory. A burst
// must not queue publishes behind public websites or exhaust GitHub's quota.
var (
	advisorySlots   = make(chan struct{}, 8)
	publicationRate = rate.NewLimiter(2, 8)
	sourceRate      = rate.NewLimiter(rate.Every(time.Minute), 2)
)

const (
	publishAdvisoryBudget = 300 * time.Millisecond
	previewAdvisoryBudget = 5 * time.Second
)

// The caller runs mandatory ownership, malware and address checks separately.
// These diagnostics must never cancel those checks or extend their deadlines.
type advisoryProbe struct {
	name  string
	path  string
	check func(context.Context, *ValidationResult)
}

func publicationProbes(ctx context.Context, req apiv0.ServerJSON, cfg *config.Config, preview bool, budget egress.Budget) <-chan *ValidationResult {
	namespace, _, _ := strings.Cut(req.Name, "/")
	access := publicationAccess{namespace: namespace, budget: budget}
	var probes []advisoryProbe
	if len(req.Remotes) != 0 {
		remotes := slices.Clone(req.Remotes)
		probes = append(probes, advisoryProbe{"hosted", "remotes", func(ctx context.Context, result *ValidationResult) {
			result.checkHosted(ctx, remotes, access)
		}})
	}
	if req.WebsiteURL != "" {
		probes = append(probes, advisoryProbe{"website", "websiteUrl", func(ctx context.Context, result *ValidationResult) {
			if !publicationRate.Allow() {
				result.inconclusive("websiteUrl", "probe-busy", "Website check deferred. Retry later.")
				return
			}
			page := access.website(ctx, malware.WebsiteSource(req.WebsiteURL))
			result.checkWebsiteSetup(ctx, page, cfg, len(req.Packages)+len(req.Remotes) == 0)
		}})
	}
	if req.Repository != nil && req.Repository.URL != "" {
		raw := req.Repository.URL
		probes = append(probes, advisoryProbe{"repository", "repository.url", func(ctx context.Context, result *ValidationResult) {
			if !sourceRate.Allow() {
				result.inconclusive("repository.url", "probe-busy", "Repository check deferred. Retry later.")
				return
			}
			result.checkSource(malware.SourceRepository(ctx, raw))
		}})
	}
	return runAdvisoryProbes(ctx, preview, probes)
}

func runAdvisoryProbes(ctx context.Context, preview bool, probes []advisoryProbe) <-chan *ValidationResult {
	done := make(chan *ValidationResult, 1)
	result := &ValidationResult{Valid: true}
	if len(probes) == 0 {
		done <- result
		return done
	}
	select {
	case advisorySlots <- struct{}{}:
	default:
		result.inconclusive("$", "probe-busy", "Optional online checks are busy. Retry later.")
		done <- result
		return done
	}
	budget := publishAdvisoryBudget
	if preview {
		budget = previewAdvisoryBudget
	}
	// Each worker owns its result until it sends it. Keep the concurrency
	// slot until all workers exit, even if a transport is slow to cancel.
	ctx, cancel := context.WithTimeout(ctx, budget)
	results := make([]chan *ValidationResult, len(probes))
	var wg sync.WaitGroup
	for i, probe := range probes {
		ch := make(chan *ValidationResult, 1)
		results[i] = ch
		wg.Go(func() {
			start := time.Now()
			r := &ValidationResult{Valid: true}
			probe.check(ctx, r)
			finished := ctx.Err() == nil
			if finished {
				ch <- r
			}
			slog.InfoContext(ctx, "publication probe", "probe", probe.name, "preview", preview,
				"elapsed_ms", time.Since(start).Milliseconds(), "completed", finished)
		})
	}
	joined := make(chan struct{})
	go func() {
		wg.Wait()
		<-advisorySlots
		close(joined)
	}()
	go func() {
		defer cancel()
		select {
		case <-ctx.Done():
		case <-joined:
		}
		// Keep completed diagnostics in stable order. Never interpret a
		// canceled network response as evidence of a broken alternative.
		for i, ch := range results {
			select {
			case r := <-ch:
				result.Merge(r)
			default:
				result.inconclusive(probes[i].path, "probe-timeout", "Optional check did not finish. Retry with online validation.")
			}
		}
		done <- result
	}()
	return done
}

func (r *ValidationResult) checkHosted(ctx context.Context, remotes []model.Transport, access publicationAccess) {
	seen := map[string]bool{}
	for i, remote := range remotes {
		if seen[remote.URL] {
			continue
		}
		path := fmt.Sprintf("remotes[%d].url", i)
		if remote.Type != model.TransportTypeStreamableHTTP || malware.HostedHost(remote.URL) == "" {
			r.inconclusive(path, "remote-unsupported", "Anonymous MCP discovery requires a literal public HTTPS streamable HTTP URL without a query.")
			continue
		}
		if len(seen) >= 4 || ctx.Err() != nil || !publicationRate.Allow() {
			r.inconclusive("remotes", "probe-busy", "Remaining MCP checks deferred. Retry later.")
			return
		}
		seen[remote.URL] = true
		r.checkHandshake(path, access.hosted(ctx, remote.URL))
	}
}

func (r *ValidationResult) checkHandshake(path string, probe HostedResult) {
	switch {
	case probe.Verified():
	case probe.Status == http.StatusNotFound || probe.Status == http.StatusGone || probe.Status == http.StatusMethodNotAllowed:
		r.onlineIssue(path, "remote-path", fmt.Sprintf("MCP discovery returned HTTP %d. Check the endpoint path and transport.", probe.Status), ValidationIssueSeverityWarning)
	case probe.Status == http.StatusUnauthorized || probe.Status == http.StatusForbidden:
		r.inconclusive(path, "remote-auth", "Anonymous MCP discovery was denied. Verify authentication instructions and test with credentials.")
	default:
		r.inconclusive(path, "remote-unverified", "Could not complete anonymous MCP discovery. Check initialize and tools/list or retry later.")
	}
}

func (r *ValidationResult) checkSource(check malware.RepositoryCheck, name string) {
	const path = "repository.url"
	switch {
	case check.Negative():
		r.onlineIssue(path, "repository-unavailable", "GitHub cannot find this public repository. Check the URL and visibility.", ValidationIssueSeverityWarning)
	case check.Visible() && check.Canonical != name:
		r.onlineIssue(path, "repository-moved", "Update the repository URL to https://github.com/"+check.Canonical, ValidationIssueSeverityWarning)
	case name == "":
		r.inconclusive(path, "repository-unsupported", "Only public GitHub repository roots are checked.")
	case !check.Visible():
		r.inconclusive(path, "repository-unverified", "Could not verify the repository. Retry later.")
	}
}

func (r *ValidationResult) checkWebsiteSetup(ctx context.Context, page malware.WebsiteResult, cfg *config.Config, onlyInstall bool) {
	const path = "websiteUrl"
	switch page.Check {
	case malware.WebsiteNotFound:
		r.onlineIssue(path, "website-missing", "Setup page was not found. Check the public URL.", ValidationIssueSeverityWarning)
	case malware.WebsiteNoHints:
		if onlyInstall {
			r.onlineIssue(path, "website-setup", "No MCP setup instructions detected. Document how to install or connect.", ValidationIssueSeverityWarning)
		}
	case malware.WebsiteSetup:
	case malware.WebsiteUnchecked, malware.WebsiteUnavailable, malware.WebsiteAuth:
		r.inconclusive(path, "website-unverified", "Could not read the public setup page. Check access or retry later.")
	}
	if len(page.Packages) == 0 || (cfg.MalwareCheckMode != config.MalwareCheckReport && cfg.MalwareCheckMode != config.MalwareCheckEnforce) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, malwareCheckTimeout)
	defer cancel()
	matches, complete := malware.NewClient(cfg.OSVAPIURL, malwareCheckTimeout, 0).WebsiteAdvisories(ctx, page.Packages)
	for _, pkg := range page.Packages {
		if ids := matches[pkg]; len(ids) > 0 {
			r.onlineIssue(path, "website-malware", fmt.Sprintf("Review setup instructions for %s package %s. OSV reports malware affecting this package. See https://osv.dev/vulnerability/%s", pkg.RegistryType, pkg.Identifier, ids[0]), ValidationIssueSeverityWarning)
		}
	}
	if !complete {
		r.inconclusive(path, "website-osv-unavailable", "Could not check every setup package with OSV. Retry later.")
	}
}
