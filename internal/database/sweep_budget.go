package database

import (
	"context"
	"errors"
	"maps"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/registry/internal/malware"
)

// A late verification throttle must survive the job releasing its lease.
// Take the longer deadline per provider and discard expired entries.
const mergeCooldowns = `(SELECT coalesce(jsonb_object_agg(provider,until_at),'{}'::jsonb) FROM (
 SELECT provider,max(until_at::bigint) AS until_at FROM (
  SELECT * FROM jsonb_each_text(cooldowns)
  UNION ALL SELECT * FROM jsonb_each_text($1::jsonb)
 ) AS deadlines(provider,until_at)
 WHERE until_at::bigint>extract(epoch FROM clock_timestamp()) GROUP BY provider
) AS valid)`

// Only add exclusions during live verification. Recovery IDs are taken
// exclusively from the report reconciled against committed actions.
func (p *SweepPreview) applySafety(ctx context.Context, tx pgx.Tx, v *SweepVerification) error {
	if v.Safety != nil && len(v.Safety.Blocked) > 0 {
		if p.Safety == nil {
			p.Safety = &malware.SweepSafety{}
		}
		if p.Safety.Blocked == nil {
			p.Safety.Blocked = map[string]string{}
		}
		maps.Copy(p.Safety.Blocked, v.Safety.Blocked)
	}
	if p.Safety != nil && (len(p.Safety.Blocked) > 0 || len(p.Safety.Recovered) > 0) {
		v.NeedsAttention = true
	}
	if len(v.Cooldowns) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE sweep_budget SET cooldowns=`+mergeCooldowns, v.Cooldowns)
	return err
}

var ErrSweepBusy = errors.New("sweep budget already reserved or expired")

func (db *PostgreSQL) SweepBudget(ctx context.Context, b malware.BudgetRequest) (*malware.BudgetGrant, error) {
	if !b.Valid(time.Now()) {
		return nil, ErrInvalidInput
	}
	var grant malware.BudgetGrant
	err := db.InTransaction(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if b.Finish {
			if b.Cooldowns == nil {
				b.Cooldowns = map[string]int64{}
			}
			// Leave one full interval even for the slowest provider (1 request/s).
			tag, err := tx.Exec(ctx, `UPDATE sweep_budget SET owner=NULL,reserved_until=clock_timestamp()+interval '1 second',cooldowns=`+mergeCooldowns+`
     WHERE owner=$2 AND reserved_until>clock_timestamp()`, b.Cooldowns, b.ID)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return ErrSweepBusy
			}
			return nil
		}
		err := tx.QueryRow(ctx, `UPDATE sweep_budget SET owner=$1,started_at=$2,reserved_until=clock_timestamp()+$3::interval
     WHERE reserved_until<=clock_timestamp() AND started_at<$2 RETURNING cooldowns`, b.ID, b.At, malware.SweepLeaseTTL).Scan(&grant.Cooldowns)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrSweepBusy
		}
		if err != nil {
			return err
		}
		grant.Recheck, err = recoveryTargets(ctx, tx)
		return err
	})
	return &grant, err
}

// Select only untouched actions. Send public package coordinates, never
// previous listings, credentials, admin reasons, or signing material.
const recoverable = ` FROM moderation_actions a
 JOIN servers s ON s.server_name=a.previous_listing->'server'->>'name'
 AND s.version=a.previous_listing->'server'->>'version'
 AND COALESCE(s.content_updated_at, s.updated_at)=a.written_at
 LEFT JOIN moderation_history request ON request.recheck_action_id=a.id
 WHERE (a.acted_at>now()-interval '7 days' OR
   (request.recorded_at>now()-interval '7 days' AND request.requested_revision=a.written_at
    AND s.moderation_hold AND a.rule IN ('broken','image-hold')
    AND (a.recovery_checked_at IS NULL OR a.recovery_checked_at<request.recorded_at)))
 AND a.undone_at IS NULL AND a.recovery_alerted_at IS NULL
 AND a.rule IN ('broken','remove','image-hold','image-remove','malware')`

func recoveryTargets(ctx context.Context, tx Executor) ([]malware.RecoveryTarget, error) {
	rows, err := tx.Query(ctx, `WITH candidates AS (
 SELECT a.id,a.rule,a.finding_id,a.revision,a.run_id,a.image_issue,a.recovery_checked_at `+recoverable+`
 ORDER BY (a.acted_at>now()-interval '7 days') DESC, a.recovery_checked_at NULLS FIRST,a.id LIMIT $1)
 SELECT c.id, f.evidence, CASE WHEN c.image_issue IS NOT NULL THEN
  (SELECT jsonb_agg(o->>'identifier') FROM jsonb_array_elements(r.plan->'coverage'->'issues') o
    WHERE o->>'server'=r.plan->'coverage'->'issues'->c.image_issue->>'server'
    AND o->>'version'=r.plan->'coverage'->'issues'->c.image_issue->>'version'
    AND o->>'registryType'='oci' AND o->>'reason'='missing-release') END
 FROM candidates c LEFT JOIN sweep_findings f ON f.id=c.finding_id AND f.revision=c.revision
 LEFT JOIN moderation_runs r ON r.id=c.run_id AND c.image_issue IS NOT NULL
 ORDER BY c.recovery_checked_at NULLS FIRST,c.id`, malware.MaxRecoveryChecks)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var targets []malware.RecoveryTarget
	for rows.Next() {
		var f *malware.Finding
		var t malware.RecoveryTarget
		if err := rows.Scan(&t.ActionID, &f, &t.Images); err != nil {
			return nil, err
		}
		if f != nil {
			t.Kind, t.Name, t.Pin = f.RegistryType, f.Package, f.PackageVersion
			if f.Reason == malware.ReasonMalware {
				t.Kind = "osv"
				t.Advisories = f.OSV
			}
		}
		if len(t.Images) > 0 {
			t.Kind = "oci"
		}
		if t.Valid() {
			targets = append(targets, t)
		}
	}
	return targets, rows.Err()
}

func recordRecoveries(ctx context.Context, tx pgx.Tx, guard *malware.SweepSafety) error {
	if guard == nil || len(guard.Checked) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `UPDATE moderation_actions SET recovery_checked_at=now(),
 recovery_alerted_at=CASE WHEN id=ANY($2::bigint[]) THEN now() END
 WHERE id IN (SELECT a.id `+recoverable+` AND a.id=ANY($1::bigint[]))
 AND undone_at IS NULL AND recovery_alerted_at IS NULL RETURNING id,recovery_alerted_at IS NOT NULL`, guard.Checked, guard.Recovered)
	if err != nil {
		return err
	}
	defer rows.Close()
	guard.Recovered = nil
	for rows.Next() {
		var id int64
		var recovered bool
		if err := rows.Scan(&id, &recovered); err != nil {
			return err
		}
		if recovered {
			guard.Recovered = append(guard.Recovered, id)
		}
	}
	return rows.Err()
}
