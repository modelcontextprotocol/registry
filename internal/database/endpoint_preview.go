package database

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/modelcontextprotocol/registry/internal/malware"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

type EndpointPreviewStore interface {
	EndpointMode(context.Context, EndpointModeRequest, string) (*EndpointModePreview, error)
	PreviewEndpoint(context.Context, EndpointRequest, string) (*EndpointPreview, error)
	RevokeEndpoint(context.Context, int64, string, string) error
	EndpointIncidents(context.Context) (*EndpointDashboard, error)
}

type EndpointRequest struct {
	Server      string `json:"server" minLength:"1" maxLength:"512"`
	Version     string `json:"version" minLength:"1" maxLength:"256"`
	RemoteIndex int    `json:"remoteIndex" minimum:"0"`
	Incident    int64  `json:"incident" minimum:"1"`
	Days        int    `json:"days" minimum:"1" maximum:"365"`
	Reason      string `json:"reason" minLength:"1" maxLength:"500"`
	Revision    string `json:"revision,omitempty" pattern:"^[0-9a-f]{64}$"`
}

type EndpointPreview struct {
	PreviewOnly bool            `json:"previewOnly"`
	WatchID     int64           `json:"watchId,omitempty"`
	Host        string          `json:"host"`
	Fingerprint string          `json:"fingerprint"`
	Matches     []EndpointMatch `json:"matches"`
	Total       int             `json:"total"`
	Revision    string          `json:"revision,omitempty"`
}

type EndpointMatch struct {
	Server         string       `json:"server"`
	Version        string       `json:"version"`
	UpdatedAt      time.Time    `json:"updatedAt"`
	Status         model.Status `json:"status"`
	Held           bool         `json:"held"`
	LastAction     string       `json:"lastAction,omitempty"`
	Exact          bool         `json:"exact"`
	Source         string       `json:"source"`
	Remotes        int          `json:"remotes"`
	Packages       int          `json:"packages"`
	Website        bool         `json:"website"`
	VerifiedAt     *time.Time   `json:"verifiedAt,omitempty"`
	Recommendation string       `json:"recommendation"`
}

// A human still has to review the incident. Never feed these suggestions to
// the enforcement queue, including when a package proof is available.
func (m *EndpointMatch) recommend(size int) {
	m.Recommendation = review
	switch {
	case m.Status == model.StatusDeleted:
		m.Recommendation = "historical"
	case !m.Exact || m.LastAction == "restore" || m.LastAction == "automation-undo" || size > 100 || m.Status != model.StatusActive || m.Held || m.Website || m.Remotes != 1:
		return
	case m.Packages == 0:
		m.Recommendation = wouldHold
	case m.Packages == 1 && m.VerifiedAt != nil && time.Since(*m.VerifiedAt) < 9*time.Hour:
		m.Recommendation = wouldRemove
	}
}

const endpointFields = `s.server_name,s.version,s.updated_at,s.status,s.moderation_hold,
 COALESCE((SELECT action FROM moderation_history WHERE requested_revision IS NULL AND target=s.server_name AND version=s.version ORDER BY id DESC LIMIT 1),''),
 COALESCE(jsonb_array_length(s.value->'remotes'),0),COALESCE(jsonb_array_length(s.value->'packages'),0),
 COALESCE(s.value->>'websiteUrl','')<>''`

func (m *EndpointMatch) fields() []any {
	return []any{&m.Server, &m.Version, &m.UpdatedAt, &m.Status, &m.Held, &m.LastAction, &m.Remotes, &m.Packages, &m.Website}
}

func (p *EndpointPreview) lookup(ctx context.Context, tx pgx.Tx, in EndpointRequest) error {
	var listing apiv0.ServerJSON
	err := tx.QueryRow(ctx, "SELECT value FROM servers WHERE server_name=$1 AND version=$2", in.Server, in.Version).Scan(&listing)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if in.RemoteIndex < 0 || in.RemoteIndex >= len(listing.Remotes) {
		return ErrInvalidInput
	}
	raw := listing.Remotes[in.RemoteIndex].URL
	p.Host, p.Fingerprint = malware.EndpointIdentity(raw)
	if p.Fingerprint == "" {
		return ErrInvalidInput
	}
	// Use the existing GIN index for literal reuse, including deleted versions.
	// Case/default-port variants and unrelated tenants are checked in the sweep.
	rows, err := tx.Query(ctx, `SELECT `+endpointFields+`,count(*) OVER()
 FROM servers s WHERE s.value->'remotes' @> jsonb_build_array(jsonb_build_object('url',$1::text))
 ORDER BY s.server_name,s.version LIMIT $2`, raw, malware.MaxEndpointCandidates)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		m := EndpointMatch{Source: "lookup", Exact: true}
		if err := rows.Scan(append(m.fields(), &p.Total)...); err != nil {
			return err
		}
		m.recommend(p.Total)
		p.Matches = append(p.Matches, m)
	}
	return rows.Err()
}

func (db *PostgreSQL) PreviewEndpoint(ctx context.Context, in EndpointRequest, actor string) (*EndpointPreview, error) {
	if in.Days < 1 || in.Days > 365 || in.Incident <= 0 || strings.TrimSpace(in.Reason) == "" {
		return nil, ErrInvalidInput
	}
	p := &EndpointPreview{PreviewOnly: true}
	err := db.InTransaction(ctx, func(ctx context.Context, tx pgx.Tx) error {
		revision := in.Revision
		in.Revision = ""
		if revision != "" {
			if _, err := tx.Exec(ctx, "LOCK TABLE endpoint_watches IN SHARE ROW EXCLUSIVE MODE"); err != nil {
				return err
			}
		}
		if err := p.lookup(ctx, tx, in); err != nil {
			return err
		}
		var generation int64
		var watching bool
		var active int
		if err := tx.QueryRow(ctx, `SELECT COALESCE(max(id) FILTER (WHERE fingerprint=$1),0),
   count(*) FILTER(WHERE revoked_at IS NULL AND expires_at>now()),
 count(*) FILTER(WHERE fingerprint=$1 AND revoked_at IS NULL AND expires_at>now())>0 FROM endpoint_watches`, p.Fingerprint).Scan(&generation, &active, &watching); err != nil {
			return err
		}
		data, err := json.Marshal([]any{in, actor, generation, p})
		if err != nil {
			return err
		}
		if !watching && p.Total == len(p.Matches) && p.Total > 0 {
			p.Revision = fmt.Sprintf("%x", sha256.Sum256(data))
		}
		if revision == "" {
			return nil
		}
		if revision != p.Revision || active >= malware.MaxEndpointCandidates {
			return ErrAlreadyExists
		}
		return p.register(ctx, tx, in, actor)
	})
	return p, err
}

func (p *EndpointPreview) register(ctx context.Context, tx pgx.Tx, in EndpointRequest, actor string) error {
	if _, err := tx.Exec(ctx, `UPDATE endpoint_watches SET revoked_at=now() WHERE fingerprint=$1 AND expires_at<=now() AND revoked_at IS NULL`, p.Fingerprint); err != nil {
		return err
	}
	err := tx.QueryRow(ctx, `INSERT INTO endpoint_watches(incident,host,fingerprint,actor,reason,expires_at)
 VALUES($1,$2,$3,$4,$5,now()+make_interval(days=>$6)) ON CONFLICT DO NOTHING RETURNING id`,
		in.Incident, p.Host, p.Fingerprint, actor, in.Reason, in.Days).Scan(&p.WatchID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrAlreadyExists
	}
	if err != nil {
		return err
	}
	if err := auditWatch(ctx, tx, p.WatchID, actor, "endpoint-watch", in.Reason); err != nil {
		return err
	}
	return saveMatches(ctx, tx, p.WatchID, p.Matches)
}

func auditWatch(ctx context.Context, tx pgx.Tx, id int64, actor, action, reason string) error {
	_, err := tx.Exec(ctx, `INSERT INTO moderation_history(actor,action,target,reason,detail)
 SELECT $1,$2,fingerprint,$3,jsonb_build_object('watchId',id,'incident',incident,'expiresAt',expires_at)
 FROM endpoint_watches WHERE id=$4`, actor, action, reason, id)
	return err
}

func (db *PostgreSQL) RevokeEndpoint(ctx context.Context, id int64, actor, reason string) error {
	if strings.TrimSpace(reason) == "" {
		return ErrInvalidInput
	}
	return db.InTransaction(ctx, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "UPDATE endpoint_watches SET revoked_at=now() WHERE id=$1 AND revoked_at IS NULL AND expires_at>now()", id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return auditWatch(ctx, tx, id, actor, "endpoint-revoke", reason)
	})
}

type EndpointDashboard struct {
	Omitted     int                        `json:"omitted"`
	PreviewOnly bool                       `json:"previewOnly"`
	Incidents   map[string][]EndpointWatch `json:"incidents"`
}
type EndpointWatch struct {
	Enforcing    bool            `json:"enforcing"`
	ModeRevision int64           `json:"modeRevision"`
	ID           int64           `json:"id"`
	Host         string          `json:"host"`
	Fingerprint  string          `json:"fingerprint"`
	Reviewer     string          `json:"reviewer"`
	Reason       string          `json:"reason"`
	ExpiresAt    time.Time       `json:"expiresAt"`
	Total        int             `json:"total"`
	Matches      []EndpointMatch `json:"matches,omitempty"`
}

func (db *PostgreSQL) EndpointIncidents(ctx context.Context) (*EndpointDashboard, error) {
	return endpointIncidents(ctx, db.pool)
}
func endpointIncidents(ctx context.Context, exec Executor) (*EndpointDashboard, error) {
	rows, err := exec.Query(ctx, `SELECT id,incident::text,host,fingerprint,actor,reason,expires_at,enforcing,mode_revision FROM endpoint_watches
 WHERE revoked_at IS NULL AND expires_at>now() ORDER BY id`)
	if err != nil {
		return nil, err
	}
	out := &EndpointDashboard{PreviewOnly: true, Incidents: map[string][]EndpointWatch{}}
	byID := map[int64]*EndpointWatch{}
	groups := map[string][]*EndpointWatch{}
	for rows.Next() {
		var incident string
		w := &EndpointWatch{}
		if err := rows.Scan(&w.ID, &incident, &w.Host, &w.Fingerprint, &w.Reviewer, &w.Reason, &w.ExpiresAt, &w.Enforcing, &w.ModeRevision); err != nil {
			rows.Close()
			return nil, err
		}
		if w.Enforcing {
			out.PreviewOnly = false
		}
		byID[w.ID] = w
		groups[incident] = append(groups[incident], w)
	}
	if rows.Err() != nil {
		return nil, rows.Err()
	}
	if len(byID) == 0 {
		return out, nil
	}
	rows, err = exec.Query(ctx, `SELECT `+endpointFields+`,m.watch_id,m.exact,m.source,m.verified_at,count(*) OVER(PARTITION BY m.watch_id),count(*) OVER()
 FROM endpoint_matches m JOIN servers s ON s.server_name=m.server_name AND s.version=m.version
 AND COALESCE(s.content_updated_at,s.updated_at)=m.updated_at
 JOIN endpoint_watches w ON w.id=m.watch_id
 WHERE s.status<>'deleted' AND w.revoked_at IS NULL AND w.expires_at>now()
 ORDER BY m.exact DESC,m.watch_id,s.server_name,s.version LIMIT $1`, malware.MaxEndpointCandidates)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var m EndpointMatch
		var id int64
		var total, all int
		if err := rows.Scan(append(m.fields(), &id, &m.Exact, &m.Source, &m.VerifiedAt, &total, &all)...); err != nil {
			return nil, err
		}
		out.Omitted = max(0, all-malware.MaxEndpointCandidates)
		if w := byID[id]; w != nil {
			w.Total = total
			w.Matches = append(w.Matches, m)
		}
	}
	for incident, watches := range groups {
		size := 0
		if out.Omitted > 0 {
			size = malware.MaxEndpointCandidates
		}
		for _, w := range watches {
			size += w.Total
		}
		for _, w := range watches {
			for i := range w.Matches {
				w.Matches[i].recommend(size)
			}
			out.Incidents[incident] = append(out.Incidents[incident], *w)
		}
	}
	return out, rows.Err()
}
