package database

import "time"

type SweepPolicy struct {
	MaxHolds     int      `json:"maxHolds"`
	MaxEdits     int      `json:"maxEdits"`
	TrustedHosts []string `json:"trustedHosts" nullable:"false"`
	Manual       []string `json:"manual" nullable:"false"`
}

type VerifiedDecision struct {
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

type SweepVerification struct {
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
