package database

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/registry/internal/malware"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

var ErrEndpointBlocked = errors.New("this exact remote endpoint is blocked by a registry moderator")

const endpointRuleName = "endpoint"

type EndpointModeRequest struct {
	WatchID  int64  `json:"watchId" minimum:"1"`
	Enforce  bool   `json:"enforce"`
	Reason   string `json:"reason" minLength:"1" maxLength:"500"`
	Revision string `json:"revision,omitempty" pattern:"^[0-9a-f]{64}$"`
}

type EndpointModePreview struct {
	Watch    EndpointWatch `json:"watch"`
	Incident string        `json:"incident"`
	Enforce  bool          `json:"enforce"`
	Applied  bool          `json:"applied"`
	Revision string        `json:"revision"`
}

// A mode change is separate from registering a watch. Bind approval to the
// operator, generation, intended state and exact set of affected revisions.
func (db *PostgreSQL) EndpointMode(ctx context.Context, in EndpointModeRequest, actor string) (*EndpointModePreview, error) {
	if strings.TrimSpace(actor) == "" || strings.TrimSpace(in.Reason) == "" {
		return nil, ErrInvalidInput
	}
	return InTransactionT(ctx, db, func(ctx context.Context, tx pgx.Tx) (*EndpointModePreview, error) {
		// Wait for in-flight listing writes to finish recording matches
		// before computing the revision for this watch.
		var id int64
		err := tx.QueryRow(ctx, `SELECT id FROM endpoint_watches WHERE id=$1
            AND revoked_at IS NULL AND expires_at>clock_timestamp() FOR UPDATE`, in.WatchID).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		d, err := endpointIncidents(ctx, tx)
		if err != nil {
			return nil, err
		}
		for issue, watches := range d.Incidents {
			for _, w := range watches {
				if w.ID == in.WatchID {
					if w.Enforcing == in.Enforce || in.Enforce && d.Omitted != 0 {
						return nil, ErrAlreadyExists
					}
					return changeEndpointMode(ctx, tx, in, actor, issue, w)
				}
			}
		}
		return nil, ErrNotFound
	})
}

func changeEndpointMode(ctx context.Context, tx pgx.Tx, in EndpointModeRequest, actor, issue string, w EndpointWatch) (*EndpointModePreview, error) {
	result := &EndpointModePreview{Watch: w, Incident: issue, Enforce: in.Enforce}
	revision := in.Revision
	in.Revision = ""
	data, err := json.Marshal([]any{actor, in, result})
	if err != nil {
		return nil, err
	}
	result.Revision = fmt.Sprintf("%x", sha256.Sum256(data))
	if revision == "" {
		return result, nil
	}
	if revision != result.Revision {
		return nil, ErrAlreadyExists
	}
	tag, err := tx.Exec(ctx, `UPDATE endpoint_watches SET enforcing=$2,mode_revision=mode_revision+1,mode_changed_at=clock_timestamp()
 WHERE id=$1 AND revoked_at IS NULL AND expires_at>clock_timestamp() AND mode_revision=$3`, w.ID, in.Enforce, w.ModeRevision)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() != 1 {
		return nil, ErrAlreadyExists
	}
	action := "endpoint-preview"
	if in.Enforce {
		action = "endpoint-enforce"
	}
	if err := auditWatch(ctx, tx, w.ID, actor, action, in.Reason); err != nil {
		return nil, err
	}
	result.Applied = true
	result.Watch.Enforcing = in.Enforce
	result.Watch.ModeRevision++
	return result, nil
}

// CheckPublicationEndpoints avoids probing an already blocked endpoint. This
// preflight never records observations. Writes recheck inside the transaction.
func (db *PostgreSQL) CheckPublicationEndpoints(ctx context.Context, req apiv0.ServerJSON) error {
	_, err := checkEndpointRules(ctx, db.pool, []endpointListing{{Listing: req}})
	return err
}

// Read active watches under a shared lock in the listing transaction. Only
// exact matches can deny writes. Preview telemetry uses its own savepoint.
func checkEndpointRules(ctx context.Context, tx Executor, listings []endpointListing) ([]endpointRule, error) {
	rules, err := activeWatches(ctx, tx)
	if err != nil {
		return nil, err
	}
	blocked := map[string]bool{}
	for _, r := range rules {
		if r.Enforcing {
			blocked[r.Fingerprint] = true
		}
	}
	if len(blocked) == 0 {
		return rules, nil
	}
	for _, l := range listings {
		for _, remote := range l.Listing.Remotes {
			_, key := malware.EndpointIdentity(remote.URL)
			if blocked[key] {
				policy, err := readPolicy(ctx, tx, false)
				if err != nil {
					return nil, err
				}
				if !policy.Rules[RulePause] {
					return nil, ErrEndpointBlocked
				}
			}
		}
	}
	return rules, nil
}

type EndpointHold struct {
	WatchID  int64     `json:"watchId"`
	Revision int64     `json:"revision"`
	Server   string    `json:"server"`
	Version  string    `json:"version"`
	Updated  time.Time `json:"updatedAt"`
	ActionID int64     `json:"actionId,omitempty"`
}

func soleEndpoint(l apiv0.ServerJSON) string {
	if len(l.Remotes) != 1 || len(l.Packages) != 0 || l.WebsiteURL != "" {
		return ""
	}
	_, key := malware.EndpointIdentity(l.Remotes[0].URL)
	return key
}

func (summary *EndpointSummary) selectHolds(rules []endpointRule, listings []endpointListing, at time.Time) {
	if summary.Omitted > 0 || summary.Candidates != summary.Rechecked {
		return
	}
	for _, row := range listings {
		key := soleEndpoint(row.Listing)
		if key == "" {
			continue
		}
		for _, r := range rules {
			if r.Enforcing && r.Fingerprint == key && r.ChangedAt.Before(at) {
				summary.Holds = append(summary.Holds, EndpointHold{WatchID: r.ID, Revision: r.Revision, Server: row.Listing.Name, Version: row.Listing.Version, Updated: row.Updated})
			}
		}
	}
}

// Only run after ordinary sweep verification, using its same pause, limits,
// publish locks, listing recheck, audit, latest-version selection and undo.
func (db *PostgreSQL) applyEndpointHolds(ctx context.Context, tx pgx.Tx, p *SweepPreview, choose LatestSelector) error {
	v := p.Verification
	if p.Endpoints == nil || len(p.Endpoints.Holds) == 0 || v.Controls.Rules[RulePause] || slices.Contains(v.Policy.Manual, endpointRuleName) {
		return nil
	}
	rules := make([]string, len(p.Endpoints.Holds))
	for i := range rules {
		rules[i] = endpointRuleName
	}
	ok, err := withinLimits(ctx, tx, v.Policy, rules)
	if err != nil {
		return err
	}
	if !ok {
		v.NeedsAttention = true
		return nil
	}
	for i := range p.Endpoints.Holds {
		h := &p.Endpoints.Holds[i]
		err := db.applyEndpointHold(ctx, tx, h, v.RunID, choose)
		if errors.Is(err, errDeferred) {
			v.NeedsAttention = true
			continue
		}
		if err != nil {
			return err
		}
		v.PreviewOnly = false
		v.Applied++
	}
	return nil
}

func (db *PostgreSQL) applyEndpointHold(ctx context.Context, tx pgx.Tx, h *EndpointHold, run int64, choose LatestSelector) error {
	if err := db.AcquirePublishLock(ctx, tx, h.Server); err != nil {
		return err
	}
	entry, err := db.GetServerByNameAndVersion(ctx, tx, h.Server, h.Version, false)
	if errors.Is(err, ErrNotFound) {
		return errDeferred
	}
	if err != nil {
		return err
	}
	key := soleEndpoint(entry.Server)
	if key == "" || entry.Meta.Official.Status != model.StatusActive || !entry.Meta.Official.UpdatedAt.Equal(h.Updated) {
		return errDeferred
	}
	var id int64
	err = tx.QueryRow(ctx, `SELECT id FROM endpoint_watches w WHERE id=$1 AND enforcing AND mode_revision=$2 AND fingerprint=$3
 AND revoked_at IS NULL AND expires_at>clock_timestamp()
 AND (SELECT count(*) FROM endpoint_matches m JOIN servers s ON s.server_name=m.server_name AND s.version=m.version
 AND COALESCE(s.content_updated_at,s.updated_at)=m.updated_at
 JOIN endpoint_watches related ON related.id=m.watch_id
 WHERE related.incident=w.incident AND related.revoked_at IS NULL AND related.expires_at>clock_timestamp() AND s.status<>'deleted')<=100
 AND COALESCE((SELECT action FROM moderation_history WHERE requested_revision IS NULL AND target=$4 AND version=$5 ORDER BY id DESC LIMIT 1),'') NOT IN ('restore','automation-undo')
 FOR SHARE`, h.WatchID, h.Revision, key, h.Server, h.Version).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return errDeferred
	}
	if err != nil {
		return err
	}
	reason := "Only installation option is an endpoint blocked by a registry moderator"
	if err := setAudit(ctx, tx, automationActor, endpointRuleName, reason); err != nil {
		return err
	}
	updated, err := db.changeHold(ctx, tx, h.Server, h.Version, model.StatusDeleted, &reason, choose)
	if err != nil {
		return err
	}
	return tx.QueryRow(ctx, `INSERT INTO moderation_actions(run_id,endpoint_watch_id,revision,rule,previous_listing,written_at)
 VALUES($1,$2,$3,'endpoint',$4,$5) RETURNING id`, run, id, h.Revision, entry, updated.Meta.Official.UpdatedAt).Scan(&h.ActionID)
}
