package database

import (
	"context"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

type recovery struct {
	finding, revision int64
	rule              string
	previous          *apiv0.ServerResponse
	written           *time.Time
}

// UndoAutomation is a one-shot, audited reversal. A later edit, restoration
// or finding revision must never be overwritten by this operation.
func (db *PostgreSQL) UndoAutomation(ctx context.Context, id int64, actor, reason string, choose LatestSelector) error {
	if strings.TrimSpace(actor) == "" || strings.TrimSpace(reason) == "" {
		return ErrInvalidInput
	}
	return db.InTransaction(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var r recovery
		err := tx.QueryRow(ctx, `SELECT coalesce(finding_id,0),revision,rule,previous_listing,written_at
 FROM moderation_actions WHERE id=$1 AND undone_at IS NULL FOR UPDATE`, id).Scan(&r.finding, &r.revision, &r.rule, &r.previous, &r.written)
		if err != nil {
			return conflictIfMissing(err)
		}
		if r.finding == 0 {
			if err := db.restoreListing(ctx, tx, r, actor, reason, choose); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "UPDATE moderation_actions SET undone_at=clock_timestamp() WHERE id=$1", id); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `INSERT INTO moderation_history(actor,action,target,version,reason,detail)
 VALUES($1,'automation-undo',$2,$3,$4,jsonb_build_object('actionId',$5::bigint))`, actor, r.previous.Server.Name, r.previous.Server.Version, reason, id)
			return err
		}
		var server, version string
		err = tx.QueryRow(ctx, `UPDATE sweep_findings SET reviewed=false,revision=revision+1
 WHERE id=$1 AND revision=$2 AND reviewed RETURNING evidence->>'server',evidence->>'version'`, r.finding, r.revision).Scan(&server, &version)
		if err != nil {
			return conflictIfMissing(err)
		}
		if r.rule != RuleDismiss {
			if err := db.restoreListing(ctx, tx, r, actor, reason, choose); err != nil {
				return err
			}
		}
		if _, err = tx.Exec(ctx, "UPDATE moderation_actions SET undone_at=clock_timestamp() WHERE id=$1", id); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO moderation_history(actor,action,target,version,reason,finding_id,detail)
 VALUES($1,'automation-undo',$2,$3,$4,$5,jsonb_build_object('actionId',$6::bigint))`, actor, server, version, reason, r.finding, id)
		return err
	})
}

func (db *PostgreSQL) restoreListing(ctx context.Context, tx pgx.Tx, r recovery, actor, reason string, choose LatestSelector) error {
	if r.previous == nil || r.written == nil {
		return ErrFindingChanged
	}
	name, version := r.previous.Server.Name, r.previous.Server.Version
	if err := db.AcquirePublishLock(ctx, tx, name); err != nil {
		return err
	}
	var ok bool
	edit := r.rule == RuleRemove || r.rule == RuleImageRemove
	err := tx.QueryRow(ctx, `SELECT COALESCE(content_updated_at, updated_at)=$3 AND moderation_hold=$4 FROM servers
 WHERE server_name=$1 AND version=$2 FOR UPDATE`, name, version, *r.written, !edit).Scan(&ok)
	if err != nil {
		return conflictIfMissing(err)
	}
	if !ok {
		return ErrFindingChanged
	}
	if edit {
		if err = setAudit(ctx, tx, actor, "undo-reference", reason); err != nil {
			return err
		}
		_, err = db.UpdateServer(ctx, tx, name, version, &r.previous.Server)
		return err
	}
	if err = setAudit(ctx, tx, actor, r.rule, reason); err != nil {
		return err
	}
	_, err = db.changeHold(ctx, tx, name, version, model.StatusActive, r.previous.Meta.Official.StatusMessage, choose)
	return err
}
