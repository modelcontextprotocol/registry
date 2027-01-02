package database

import (
	"time"

	"github.com/modelcontextprotocol/registry/internal/malware"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

type SweepPolicy struct {
	MaxHolds int      `json:"maxHolds"`
	MaxEdits int      `json:"maxEdits"`
	Manual   []string `json:"manual" nullable:"false"`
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

// CoverageCheck is produced by the registry after signed delivery. Only the
// action transaction sets the rule, deferral and action ID for image checks.
type CoverageCheck struct {
	Rule             string   `json:"rule,omitempty"`
	ActionID         int64    `json:"actionId,omitempty"`
	Deferred         string   `json:"deferred,omitempty"`
	ImageIssues      []int    `json:"imageIssues,omitempty"`
	BundleIssues     []int    `json:"bundleIssues,omitempty"`
	VerifiedPackages []int    `json:"verifiedPackages,omitempty"`
	Issue            int      `json:"issue"`
	Recommendation   string   `json:"recommendation"`
	Reason           string   `json:"reason"`
	HostedProtocols  []string `json:"hostedProtocols,omitempty"`
}

type SweepVerification struct {
	OSVOnly bool `json:"-"` // The enclosing plan persists the scope.
	// Transient delivery-time signals. The signed plan records only the reasons.
	Cooldowns                  map[string]int64     `json:"-"`
	Safety                     *malware.SweepSafety `json:"-"`
	CoverageChecks             []CoverageCheck      `json:"coverageChecks,omitempty"`
	RunID                      int64                `json:"runId,omitempty"`
	Controls                   *AutomationPolicy    `json:"controls,omitempty"`
	Applied                    int                  `json:"applied"`
	PreviewOnly                bool                 `json:"previewOnly"`
	ObservedAt                 time.Time            `json:"observedAt"`
	Policy                     SweepPolicy          `json:"policy"`
	Paused                     []string             `json:"paused" nullable:"false"`
	Counts                     map[string]int       `json:"counts"`
	Decisions                  []VerifiedDecision   `json:"decisions" nullable:"false"`
	AdditionalAffectedVersions [][2]string          `json:"additionalAffectedVersions" nullable:"false"`
	NewOpenIDs                 []int64              `json:"newOpenIds" nullable:"false"`
	NeedsAttention             bool                 `json:"needsAttention"`
}

// HostedResults reconstructs the ordered evidence for this exact listing.
// Old sweeps without proofs and listings edited since the scan fail closed.
func HostedResults(entry *apiv0.ServerResponse, evidence malware.HostedEvidence) ([]int, []string) {
	remotes := entry.Server.Remotes
	status := make([]int, len(remotes))
	var protocols []string
	meta := entry.Meta.Official
	if meta == nil || meta.Status != model.StatusActive || meta.UpdatedAt.IsZero() {
		return status, nil
	}
	for i, remote := range remotes {
		if remote.Type != model.TransportTypeStreamableHTTP || malware.HostedHost(remote.URL) == "" {
			continue
		}
		r := evidence[malware.HostedKey(entry.Server.Name, entry.Server.Version, meta.UpdatedAt, i, remote)]
		status[i] = r.Status
		if r.Verified() {
			if protocols == nil {
				protocols = make([]string, len(remotes))
			}
			protocols[i] = r.Protocol
		}
	}
	return status, protocols
}
