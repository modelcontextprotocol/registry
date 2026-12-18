package database

import (
	"net/url"
	"slices"
	"time"

	"github.com/modelcontextprotocol/registry/pkg/model"
)

type SweepPolicy struct {
	HandshakeURLs []string `json:"handshakeURLs,omitempty"`
	MaxHolds      int      `json:"maxHolds"`
	MaxEdits      int      `json:"maxEdits"`
	TrustedHosts  []string `json:"trustedHosts" nullable:"false"`
	Manual        []string `json:"manual" nullable:"false"`
}

type VerifiedDecision struct {
	HostedProtocols  []string    `json:"hostedProtocols,omitempty"`
	ListingUpdatedAt *time.Time  `json:"listingUpdatedAt,omitempty"`
	ActionID         int64       `json:"actionId,omitempty"`
	Rule             string      `json:"rule,omitempty"`
	Deferred         string      `json:"deferred,omitempty"`
	ID               int64       `json:"id"`
	Revision         int64       `json:"revision"`
	Server           string      `json:"server"`
	Version          string      `json:"version"`
	Recommendation   string      `json:"recommendation"`
	Reason           string      `json:"reason"`
	AffectedListings [][2]string `json:"affectedListings,omitempty"`
	HostedStatus     []int       `json:"hostedStatus,omitempty"`
	RemovalRevision  string      `json:"removalRevision,omitempty"`
}

// CoverageCheck points to an observation in coverage.issues. No finding ID,
// action rule or revision can be supplied through this channel.
type CoverageCheck struct {
	BundleIssues     []int    `json:"bundleIssues,omitempty"`
	VerifiedPackages []int    `json:"verifiedPackages,omitempty"`
	Issue            int      `json:"issue"`
	Recommendation   string   `json:"recommendation"`
	Reason           string   `json:"reason"`
	HostedProtocols  []string `json:"hostedProtocols,omitempty"`
}

type SweepVerification struct {
	CoverageChecks             []CoverageCheck    `json:"coverageChecks,omitempty"`
	RunID                      int64              `json:"runId,omitempty"`
	Controls                   *AutomationPolicy  `json:"controls,omitempty"`
	Applied                    int                `json:"applied"`
	PreviewOnly                bool               `json:"previewOnly"`
	ObservedAt                 time.Time          `json:"observedAt"`
	Policy                     SweepPolicy        `json:"policy"`
	Paused                     []string           `json:"paused" nullable:"false"`
	Counts                     map[string]int     `json:"counts"`
	Decisions                  []VerifiedDecision `json:"decisions" nullable:"false"`
	AdditionalAffectedVersions [][2]string        `json:"additionalAffectedVersions" nullable:"false"`
	NewOpenIDs                 []int64            `json:"newOpenIds" nullable:"false"`
	NeedsAttention             bool               `json:"needsAttention"`
}

// VerifiedRemote checks evidence against the same remote index at proposal
// and commit time. An approved MCP URL can never fall back to HEAD alone.
func (d *VerifiedDecision) VerifiedRemote(remotes []model.Transport, policy SweepPolicy) string {
	if len(d.HostedStatus) != len(remotes) || (len(d.HostedProtocols) > 0 && len(d.HostedProtocols) != len(remotes)) {
		return ""
	}
	method := ""
	for i, remote := range remotes {
		status := d.HostedStatus[i]
		if status < 200 || status >= 300 {
			continue
		}
		if remote.Type == model.TransportTypeStreamableHTTP && slices.Contains(policy.HandshakeURLs, remote.URL) {
			if status == 200 && len(d.HostedProtocols) > 0 && d.HostedProtocols[i] != "" {
				return "mcp"
			}
			continue
		}
		u, err := url.Parse(remote.URL)
		if err == nil && slices.Contains(policy.TrustedHosts, u.Hostname()) && (len(d.HostedProtocols) == 0 || d.HostedProtocols[i] == "") {
			method = "head"
		}
	}
	return method
}
