package database

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// A selection is reconstructed from the signed run on both requests. Only
// finding IDs are selectable. Coverage checks have no finding or action ID.
type ApprovalAction struct {
	Finding  SweepDecision    `json:"finding"`
	Decision VerifiedDecision `json:"decision"`
}

type SweepApproval struct {
	ValidUntil     time.Time        `json:"validUntil"`
	RunID          int64            `json:"runId"`
	PolicyRevision int64            `json:"policyRevision"`
	ObservedAt     time.Time        `json:"observedAt"`
	Actions        []ApprovalAction `json:"actions"`
}

// ApprovalRequest is populated by the handler after authorization, token
// validation and fresh upstream verification, before taking database locks.
type ApprovalRequest struct {
	Actor, Reason string
	Apply         bool
	ExpiresAt     time.Time
}

var (
	ErrApprovalBlocked    = errors.New("sweep is paused, incomplete, superseded or expired")
	ErrApprovalLimit      = errors.New("rolling 24-hour moderation limit exceeded")
	ErrApprovalIneligible = errors.New("selection contains a finding without an eligible verified action")
)

// Manual review can span one sweep interval because the API refreshes
// package and advisory checks. Signed hosted evidence expires sooner.
const approvalWindow = 8 * time.Hour

func approvalIDs(ids []int64) (map[int64]bool, error) {
	if len(ids) == 0 || len(ids) > 100 {
		return nil, ErrInvalidInput
	}
	selected := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if id <= 0 || selected[id] {
			return nil, ErrInvalidInput
		}
		selected[id] = true
	}
	return selected, nil
}

func (p *SweepPreview) SelectApproval(runID int64, ids []int64) (*SweepApproval, error) {
	selected, err := approvalIDs(ids)
	if err != nil || runID <= 0 {
		return nil, ErrInvalidInput
	}
	if p == nil || p.Verification == nil || p.Verification.RunID != runID {
		return nil, ErrApprovalBlocked
	}
	v := p.Verification
	if v.Controls == nil || !v.ObservedAt.Equal(p.ObservedAt) || len(p.Paused) > 0 || len(v.Paused) > 0 ||
		pauseReason(p, approvalWindow) != "" {
		return nil, ErrApprovalBlocked
	}
	review := &SweepApproval{ValidUntil: p.ObservedAt.Add(approvalWindow), RunID: runID, PolicyRevision: p.PolicyRevision, ObservedAt: p.ObservedAt}
	for i, row := range p.Decisions {
		if !selected[row.ID] {
			continue
		}
		d := v.Decisions[i]
		if !eligibleForApproval(v.Policy, row, d) {
			return nil, ErrApprovalIneligible
		}
		// Hosted discovery can only run in a signed sweep. Unlike package and
		// advisory checks it cannot be refreshed by the admin request.
		if d.Rule == RuleRemove {
			review.ValidUntil = p.ObservedAt.Add(verificationWindow)
			if !review.ValidUntil.After(time.Now()) {
				return nil, ErrApprovalBlocked
			}
		}
		review.Actions = append(review.Actions, ApprovalAction{Finding: row, Decision: d})
	}
	if len(review.Actions) != len(ids) {
		return nil, ErrApprovalIneligible
	}
	return review, nil
}

func eligibleForApproval(policy SweepPolicy, row SweepDecision, d VerifiedDecision) bool {
	return d.ID == row.ID && d.Revision == row.Revision && d.Server == row.Evidence.Server &&
		d.Version == row.Evidence.Version && d.ActionID == 0 && d.Deferred == "" &&
		d.Rule != "" && d.Rule == ruleFor(row, d) && !slices.Contains(policy.Manual, d.Rule)
}

// Compare with the locked run after the upstream recheck. The reviewed
// snapshot remains immutable, including when a later approval succeeds.
func (selected *SweepApproval) lockedSelection(plan *SweepPreview, policy AutomationPolicy, request ApprovalRequest) (*SweepApproval, error) {
	ids := make([]int64, len(selected.Actions))
	for i, a := range selected.Actions {
		ids[i] = a.Finding.ID
	}
	current, err := plan.SelectApproval(selected.RunID, ids)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(current, selected) || policy.Revision != current.PolicyRevision || policy.Rules[RulePause] ||
		request.ExpiresAt.After(current.ValidUntil) || !request.ExpiresAt.After(time.Now()) {
		return nil, ErrApprovalBlocked
	}
	return current, nil
}

// ReviewSweepActions does not mutate the signed snapshot or any rule. A
// selection is atomic: even a single deferred action invalidates the batch.
func (db *PostgreSQL) ReviewSweepActions(ctx context.Context, selected *SweepApproval, request ApprovalRequest, choose LatestSelector) error {
	if selected == nil || strings.TrimSpace(request.Actor) == "" || request.Apply && strings.TrimSpace(request.Reason) == "" {
		return ErrInvalidInput
	}
	var saved *SweepApproval
	err := db.InTransaction(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var plan *SweepPreview
		if err := tx.QueryRow(ctx, "SELECT plan FROM sweep_preview FOR UPDATE").Scan(&plan); err != nil {
			return err
		}
		policy, err := readPolicy(ctx, tx, true)
		if err != nil {
			return err
		}
		current, err := selected.lockedSelection(plan, policy, request)
		if err != nil {
			return err
		}
		rules := make([]string, len(current.Actions))
		for i, a := range current.Actions {
			rules[i] = a.Decision.Rule
		}
		if err := checkApprovalQueue(ctx, tx, plan); err != nil {
			return err
		}
		ok, err := withinLimits(ctx, tx, plan.Verification.Policy, rules)
		if err != nil {
			return err
		}
		if !ok {
			return ErrApprovalLimit
		}
		batch := actionBatch{runID: current.RunID, hosted: plan.Hosted, actor: request.Actor, reason: request.Reason, preview: !request.Apply, choose: choose}
		for i := range current.Actions {
			if err := db.reviewAction(ctx, tx, batch, &current.Actions[i]); err != nil {
				return err
			}
		}
		if !request.ExpiresAt.After(time.Now()) {
			return ErrApprovalBlocked
		}
		saved = current
		return nil
	})
	if err == nil {
		*selected = *saved
	}
	return err
}

// Refuse newly opened or revised findings outside the reviewed snapshot.
// Previously handled siblings need not be approved again.
func checkApprovalQueue(ctx context.Context, tx pgx.Tx, plan *SweepPreview) error {
	revisions := make(map[int64]int64, len(plan.Decisions))
	for _, d := range plan.Decisions {
		revisions[d.ID] = d.Revision
	}
	rows, err := tx.Query(ctx, "SELECT id,revision FROM sweep_findings WHERE NOT reviewed")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, rev int64
		if err := rows.Scan(&id, &rev); err != nil {
			return err
		}
		if revisions[id] != rev {
			return ErrFindingChanged
		}
	}
	return rows.Err()
}

func (db *PostgreSQL) reviewAction(ctx context.Context, tx pgx.Tx, batch actionBatch, a *ApprovalAction) error {
	d := &a.Decision
	err := db.applyVerified(ctx, tx, batch, a.Finding, d)
	if errors.Is(err, errDeferred) {
		return ErrFindingChanged
	}
	if err != nil || batch.preview {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO moderation_history(actor,action,target,version,reason,finding_id,detail)
 VALUES($1,'automation-approve',$2,$3,$4,$5,jsonb_build_object('runId',$6::bigint,'actionId',$7::bigint,'rule',$8::text,'revision',$9::bigint))`,
		batch.actor, d.Server, d.Version, batch.reason, d.ID, batch.runID, d.ActionID, d.Rule, d.Revision)
	return err
}
