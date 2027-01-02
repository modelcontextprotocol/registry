package database

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
)

type PublisherModerationStore interface {
	PublisherHistory(context.Context, string, int64, int) (*apiv0.PublisherHistory, error)
	RequestRevalidation(context.Context, string, string, string) (*apiv0.PublisherEvent, error)
}

// A login may have been recycled. Require a verified ID even for an exact
// GitHub grant, without ever creating or modifying a binding on a read.
func checkPublisherOwner(ctx context.Context, tx pgx.Tx, name string) error {
	owner, ok := ctx.Value(githubOwnerKey{}).(githubOwner)
	namespace, _, _ := strings.Cut(strings.ToLower(name), "/")
	if !ok && !strings.HasPrefix(namespace, "io.github.") {
		return nil
	}
	if owner.id <= 0 || owner.namespace != namespace || (owner.existingServer != "" && owner.existingServer != name) {
		return ErrGitHubOwner
	}
	var id int64
	err := tx.QueryRow(ctx, githubServerOwnerIDSQL+" FOR SHARE", name).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && id != owner.id) {
		return ErrGitHubOwner
	}
	return err
}

const publisherEvents = `SELECT h.id,h.recorded_at,h.version,h.action,
 h.publisher_change->>'rule', h.publisher_change->>'message',
 CASE WHEN coalesce(h.publisher_change,h.detail)->>'status' IN ('active','deleted','deprecated')
 THEN coalesce(h.publisher_change,h.detail)->>'status' END,
 h.publisher_change->'affected',h.publisher_change->'removed',h.publisher_change->'added',
 h.requested_revision IS NOT NULL,
 (a.id IS NOT NULL AND (a.image_issue IS NOT NULL OR EXISTS (
   SELECT FROM sweep_findings f WHERE f.id=a.finding_id AND f.revision=a.revision))),
 a.recovery_checked_at,a.recovery_alerted_at, s.moderation_hold
 FROM moderation_history h
 LEFT JOIN servers s ON h.requested_revision=COALESCE(s.content_updated_at, s.updated_at) AND h.target=s.server_name AND h.version=s.version
 LEFT JOIN moderation_actions a ON a.id=h.recheck_action_id AND a.rule IN ('broken','image-hold') AND a.undone_at IS NULL AND COALESCE(s.content_updated_at, s.updated_at)=a.written_at
 WHERE h.target=$1 AND h.version<>'' AND h.action IN ('edit','status','remove-package','takedown','restore','revalidation-request')`

func (db *PostgreSQL) PublisherHistory(ctx context.Context, name string, before int64, limit int) (*apiv0.PublisherHistory, error) {
	if before < 0 || limit < 1 || limit > 50 {
		return nil, ErrInvalidInput
	}
	return InTransactionT(ctx, db, func(ctx context.Context, tx pgx.Tx) (*apiv0.PublisherHistory, error) {
		if err := checkPublisherOwner(ctx, tx, name); err != nil {
			return nil, err
		}
		rows, err := tx.Query(ctx, publisherEvents+` AND ($2::bigint=0 OR h.id<$2) ORDER BY h.id DESC LIMIT $3`, name, before, limit+1)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		page := &apiv0.PublisherHistory{Events: []apiv0.PublisherEvent{}}
		var last int64
		for rows.Next() {
			if len(page.Events) == limit {
				page.NextBefore = last
				break
			}
			e, id, err := publisherEvent(rows)
			if err != nil {
				return nil, err
			}
			last = id
			page.Events = append(page.Events, *e)
		}
		return page, rows.Err()
	})
}

// Only the immutable action which wrote this exact hold can supply a recovery
// target. A publisher cannot supply a URL, a rule, an action ID or evidence.
func (db *PostgreSQL) RequestRevalidation(ctx context.Context, name, version, actor string) (*apiv0.PublisherEvent, error) {
	return InTransactionT(ctx, db, func(ctx context.Context, tx pgx.Tx) (*apiv0.PublisherEvent, error) {
		if err := checkPublisherOwner(ctx, tx, name); err != nil {
			return nil, err
		}
		var revision time.Time
		err := tx.QueryRow(ctx, `SELECT COALESCE(content_updated_at, updated_at) FROM servers WHERE server_name=$1 AND version=$2
 AND moderation_hold AND status='deleted' FOR SHARE`, name, version).Scan(&revision)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		_, err = tx.Exec(ctx, `INSERT INTO moderation_history(actor,action,target,version,requested_revision,recheck_action_id)
 SELECT $1,'revalidation-request',$2,$3,$4,(
 SELECT a.id FROM moderation_actions a
 WHERE a.previous_listing->'server'->>'name'=$2 AND a.previous_listing->'server'->>'version'=$3
 AND a.written_at=$4 AND a.undone_at IS NULL AND a.recovery_alerted_at IS NULL AND a.rule IN ('broken','image-hold')
 AND (a.image_issue IS NOT NULL OR EXISTS (SELECT FROM sweep_findings f WHERE f.id=a.finding_id AND f.revision=a.revision))
 ) ON CONFLICT DO NOTHING`, actor, name, version, revision)
		if err != nil {
			return nil, err
		}
		e, _, err := publisherEvent(tx.QueryRow(ctx, publisherEvents+" AND h.version=$2 AND h.requested_revision=$3", name, version, revision))
		return e, err
	})
}

func publisherEvent(row pgx.Row) (*apiv0.PublisherEvent, int64, error) {
	var id int64
	var e apiv0.PublisherEvent
	var rule, message, status *string
	var request, eligible bool
	var checked, recovered *time.Time
	var held *bool
	err := row.Scan(&id, &e.At, &e.Version, &e.Action, &rule, &message, &status, &e.Affected, &e.Removed, &e.Added, &request, &eligible, &checked, &recovered, &held)
	if err != nil {
		return nil, 0, err
	}
	if message != nil {
		e.Message = *message
	}
	if status != nil {
		e.Status = *status
	}
	if request {
		e.Revalidation = &apiv0.RevalidationPreview{Preview: true}
		switch {
		case held == nil || !*held:
			e.Revalidation.State = "superseded"
			e.Reason = "The listing changed after this request."
			e.NextStep = "Check the current version and its latest history."
		case !eligible || (recovered != nil && (recovered.Before(e.At) || time.Since(*recovered) > 36*time.Hour)):
			e.Revalidation.State = "moderator_review"
			e.Reason = "This hold requires review by a registry moderator."
			e.NextStep = "Share remediation evidence with the registry maintainers."
		case recovered != nil:
			e.Revalidation.State = "reinstatement_candidate"
			e.Revalidation.CheckedAt = checked
			e.Reason = "A sweep detected possible recovery of an installation option. The version remains held."
			e.NextStep = "A moderator must verify safety and restore the version."
		case (checked != nil && !checked.Before(e.At)) || time.Since(e.At) > 7*24*time.Hour:
			e.Revalidation.State = "unconfirmed"
			if checked != nil && !checked.Before(e.At) {
				e.Revalidation.CheckedAt = checked
			}
			e.Reason = "Recovery was not confirmed. The version remains held."
			e.NextStep = "Verify the exact release is accessible and contact the registry maintainers if it is."
		default:
			e.Revalidation.State = "pending"
			e.Reason = "Revalidation requested for a comprehensive sweep. The version remains held."
			e.NextStep = "Check moderation history after the sweep."
		}
		e.Code = e.Revalidation.State
	} else {
		e.Code, e.Reason, e.NextStep = explainChange(e, rule)
	}
	return &e, id, nil
}

func explainChange(e apiv0.PublisherEvent, rule *string) (string, string, string) {
	const review = "Fix the issue and run mcp-publisher revalidate <server> <version> to request review. Only a moderator can restore this version."
	const correct = "Update your server.json before the next release and run mcp-publisher validate --online."
	if e.Action == "restore" {
		return "restored", "A moderator restored the listing.", "Check the current status before distributing this version."
	}
	if rule != nil {
		switch *rule {
		case RuleMalware:
			return "malware", "A listed package matched a malware advisory.", "Stop distributing the affected package and contact the registry security team for review."
		case endpointRuleName:
			return "blocked_endpoint", "A listed endpoint matched a security block.", "Remove the unsafe endpoint and contact registry maintainers for security review."
		case RuleBroken, RuleImageHold:
			return "installation_unavailable", "The sweep confirmed the pinned installation was unavailable.", review
		case RuleRemove, RuleImageRemove:
			return "reference_unavailable", "The sweep removed an unavailable installation reference and retained an alternative.", correct
		case "undo-reference":
			return "correction_reversed", "A moderator reversed a reference removal.", correct
		}
	}
	switch e.Action {
	case "takedown":
		return "moderator_hold", "A registry moderator placed this version on hold.", review
	case "status":
		if e.Status == "deprecated" {
			return "deprecated", "A moderator deprecated this version.", "Direct users to the supported replacement."
		}
		return "status_changed", "A moderator updated this version’s status or notice.", "Review the latest status before distributing this version."
	case "remove-package":
		return "reference_removed", "A moderator removed a package reference.", correct
	default:
		return "listing_corrected", "A moderator corrected the listing.", correct
	}
}

// PublisherHoldNotice reads only the current public notice. An empty notice
// on a held version is distinct from a missing or withdrawn version.
func (db *PostgreSQL) PublisherHoldNotice(ctx context.Context, name, version string) (string, error) {
	return InTransactionT(ctx, db, func(ctx context.Context, tx pgx.Tx) (string, error) {
		if err := checkPublisherOwner(ctx, tx, name); err != nil {
			return "", err
		}
		var notice string
		err := tx.QueryRow(ctx, `SELECT coalesce(status_message,'') FROM servers
 WHERE server_name=$1 AND version=$2 AND moderation_hold`, name, version).Scan(&notice)
		return notice, err
	})
}
