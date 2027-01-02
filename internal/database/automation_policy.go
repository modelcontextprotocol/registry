package database

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	RuleMalware     = "malware"
	RuleBroken      = "broken"
	RuleRemove      = "remove"
	RuleDismiss     = "dismiss"
	RulePublish     = "publish"
	RulePause       = "pause"
	RuleImageHold   = "image-hold"
	RuleImageRemove = "image-remove"
)

type AutomationPolicy struct {
	Revision  int64           `json:"revision"`
	Rules     map[string]bool `json:"rules"`
	ChangedAt time.Time       `json:"changedAt"`
}

func (p AutomationPolicy) Enabled(rule string) bool {
	return !p.Rules[RulePause] && p.Rules[rule]
}

type LatestSelector func([]VersionMetadata) string

type AutomationStore interface {
	AutomationPolicy(context.Context) (AutomationPolicy, error)
	SetAutomationRule(context.Context, int64, string, bool, string, string) (AutomationPolicy, error)
	AutomationRuns(context.Context, int64, int) ([]SweepPreview, error)
	UndoAutomation(context.Context, int64, string, string, LatestSelector) error
	SaveSweepVerification(context.Context, *SweepVerification, LatestSelector) error
	ReviewSweepActions(context.Context, *SweepApproval, ApprovalRequest, LatestSelector) error
}

func readPolicy(ctx context.Context, exec Executor, lock bool) (AutomationPolicy, error) {
	var p AutomationPolicy
	query := "SELECT revision,rules,changed_at FROM moderation_policy"
	if lock {
		query += " FOR UPDATE"
	}
	err := exec.QueryRow(ctx, query).Scan(&p.Revision, &p.Rules, &p.ChangedAt)
	if err == nil {
		for _, rule := range []string{RuleMalware, RuleBroken, RuleRemove, RuleDismiss, RulePublish, RuleImageHold, RuleImageRemove, RulePause} {
			if _, ok := p.Rules[rule]; !ok {
				p.Rules[rule] = false
			}
		}
	}
	return p, err
}

func (db *PostgreSQL) AutomationPolicy(ctx context.Context) (AutomationPolicy, error) {
	return readPolicy(ctx, db.pool, false)
}

// SetAutomationRule modifies one switch at a time. Never silently overwrite
// another operator's pause or apply an old change to a later policy.
func (db *PostgreSQL) SetAutomationRule(ctx context.Context, revision int64, rule string, enabled bool, actor, reason string) (AutomationPolicy, error) {
	switch rule {
	case RuleMalware, RuleBroken, RuleRemove, RuleDismiss, RulePublish, RuleImageHold, RuleImageRemove, RulePause:
	default:
		return AutomationPolicy{}, ErrInvalidInput
	}
	if strings.TrimSpace(actor) == "" || strings.TrimSpace(reason) == "" {
		return AutomationPolicy{}, ErrInvalidInput
	}
	var saved AutomationPolicy
	err := db.InTransaction(ctx, func(ctx context.Context, tx pgx.Tx) error {
		p, err := readPolicy(ctx, tx, true)
		if err != nil {
			return err
		}
		if p.Revision != revision {
			return ErrFindingChanged
		}
		p.Rules[rule] = enabled
		err = tx.QueryRow(ctx, `UPDATE moderation_policy SET rules=$1,revision=revision+1,changed_at=clock_timestamp()
 RETURNING revision,rules,changed_at`, p.Rules).Scan(&saved.Revision, &saved.Rules, &saved.ChangedAt)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO moderation_history(actor,action,target,reason,detail) VALUES($1,'automation-policy',$2,$3,$4)`, actor, rule, reason, saved)
		return err
	})
	return saved, err
}

func (db *PostgreSQL) AutomationRuns(ctx context.Context, before int64, limit int) ([]SweepPreview, error) {
	rows, err := db.pool.Query(ctx, `SELECT plan FROM moderation_runs WHERE ($1::bigint=0 OR id<$1) ORDER BY id DESC LIMIT $2`, before, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[SweepPreview])
}

func conflictIfMissing(err error) error {
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, ErrNotFound) {
		return ErrFindingChanged
	}
	return err
}
