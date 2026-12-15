package database

import (
	"context"
	"time"
)

type SweepPolicy struct {
	MaxHolds     int      `json:"maxHolds"`
	MaxEdits     int      `json:"maxEdits"`
	TrustedHosts []string `json:"trustedHosts" nullable:"false"`
	Manual       []string `json:"manual" nullable:"false"`
}

type VerifiedDecision struct {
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

// SaveSweepVerification attaches results only to the same snapshot. A newer
// sweep or a concurrent completion wins, even if an old request finishes last.
func (db *PostgreSQL) SaveSweepVerification(ctx context.Context, result *SweepVerification) error {
	_, err := db.pool.Exec(ctx, `UPDATE sweep_preview SET plan=jsonb_set(plan,'{verification}',$2::jsonb)
 WHERE plan->>'observedAt'=$1 AND NOT (plan ? 'verification')`, result.ObservedAt.Format(time.RFC3339Nano), result)
	return err
}
