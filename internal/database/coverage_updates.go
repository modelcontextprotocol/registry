package database

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// CoverageUpdate annotates the admin read only. The signed report, archived
// moderation run, finding revisions and approval inputs remain unchanged.
type CoverageUpdate struct {
	Issue     int       `json:"issue"`
	HistoryID int64     `json:"historyId"`
	At        time.Time `json:"at"`
	Action    string    `json:"action"`
	State     string    `json:"state"`
}

// Only match a later audit event for the exact version. Check current status
// and reference identity too: an unrelated edit or restore isn't a resolution.
func (db *PostgreSQL) CoverageUpdates(ctx context.Context, plan *SweepPreview) ([]CoverageUpdate, error) {
	if plan.Coverage == nil || len(plan.Coverage.Issues) == 0 {
		return nil, nil
	}
	rows, err := db.pool.Query(ctx, `
	WITH recent AS (
		SELECT DISTINCT ON (target, version) target,version,id,recorded_at,action
		FROM moderation_history WHERE recorded_at > $1 AND action IN ('takedown','edit','remove-package','status','restore')
		ORDER BY target,version,recorded_at DESC,id DESC
	)
	SELECT i.ord-1,h.id,h.recorded_at,h.action,
	CASE WHEN h.action='takedown' AND s.moderation_hold AND s.status='deleted' THEN 'held'
	WHEN h.action IN ('edit','remove-package') AND s.status='active' AND NOT EXISTS (
		SELECT 1 FROM jsonb_array_elements(s.value->'packages') p
		WHERE p->>'registryType'=i.item->>'registryType' AND p->>'identifier'=i.item->>'identifier'
		AND coalesce(p->>'version','')=coalesce(i.item->>'pin','')
	) THEN 'reference-removed'
	ELSE 'changed' END
	FROM jsonb_array_elements($2::jsonb) WITH ORDINALITY AS i(item,ord)
	JOIN recent h ON h.target=i.item->>'server' AND h.version=i.item->>'version'
	JOIN servers s ON s.server_name=h.target AND s.version=h.version
	ORDER BY i.ord`, plan.ObservedAt, plan.Coverage.Issues)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[CoverageUpdate])
}
