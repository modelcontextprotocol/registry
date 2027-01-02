package database

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/modelcontextprotocol/registry/internal/malware"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

type endpointRule struct {
	ID                int64
	Host, Fingerprint string
	Enforcing         bool
	Revision          int64
	ChangedAt         time.Time
}

func activeWatches(ctx context.Context, exec Executor) ([]endpointRule, error) {
	rows, err := exec.Query(ctx, `SELECT id,host,fingerprint,enforcing,mode_revision,mode_changed_at FROM endpoint_watches WHERE revoked_at IS NULL AND expires_at>clock_timestamp() ORDER BY id FOR SHARE`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[endpointRule])
}

func saveMatches(ctx context.Context, tx pgx.Tx, id int64, matches []EndpointMatch) error {
	if len(matches) == 0 {
		return nil
	}
	// Check the public revision before saving evidence, but key the match
	// on content so later latest-only changes leave the incident intact.
	// Re-observation refreshes proof without repeating notifications.
	_, err := tx.Exec(ctx, `INSERT INTO endpoint_matches AS old(watch_id,server_name,version,updated_at,exact,source,verified_at,reported)
 SELECT $1,x.server,x.version,COALESCE(s.content_updated_at,s.updated_at),x.exact,x.source,x."verifiedAt",x.source='lookup'
 FROM jsonb_to_recordset($2::jsonb) AS x(server text,version text,"updatedAt" timestamptz,exact boolean,source text,"verifiedAt" timestamptz)
 JOIN servers s ON s.server_name=x.server AND s.version=x.version AND s.updated_at=x."updatedAt"
 WHERE s.status<>'deleted' ORDER BY x.server,x.version
 ON CONFLICT(watch_id,server_name,version) DO UPDATE SET
 updated_at=excluded.updated_at,exact=excluded.exact,verified_at=excluded.verified_at,
 reported=old.reported AND old.exact,
 source=CASE WHEN old.updated_at=excluded.updated_at THEN old.source ELSE excluded.source END
 WHERE old.updated_at<excluded.updated_at OR (old.updated_at=excluded.updated_at AND old.verified_at IS DISTINCT FROM excluded.verified_at)`, id, matches)
	return err
}

type endpointListing struct {
	Listing  apiv0.ServerJSON
	Updated  time.Time
	Verified *time.Time
}

func observeListings(ctx context.Context, tx pgx.Tx, rules []endpointRule, source string, listings []endpointListing) error {
	hosts := map[string][]endpointRule{}
	for _, rule := range rules {
		hosts[rule.Host] = append(hosts[rule.Host], rule)
	}
	hits := map[int64][]EndpointMatch{}
	for _, row := range listings {
		matched := map[int64]bool{}
		for _, remote := range row.Listing.Remotes {
			host, key := malware.EndpointIdentity(remote.URL)
			for _, rule := range hosts[host] {
				matched[rule.ID] = matched[rule.ID] || rule.Fingerprint == key
			}
		}
		for id, exact := range matched {
			hits[id] = append(hits[id], EndpointMatch{Server: row.Listing.Name, Version: row.Listing.Version, UpdatedAt: row.Updated, Source: source, Exact: exact, VerifiedAt: row.Verified})
		}
	}
	for _, rule := range rules {
		if err := saveMatches(ctx, tx, rule.ID, hits[rule.ID]); err != nil {
			return err
		}
	}
	return nil
}

func checkEndpointWrites(ctx context.Context, tx pgx.Tx, source string, entries ...*apiv0.ServerResponse) error {
	var listings []endpointListing
	for _, entry := range entries {
		if entry.Meta.Official.Status != model.StatusDeleted && len(entry.Server.Remotes) > 0 {
			listings = append(listings, endpointListing{Listing: entry.Server, Updated: entry.Meta.Official.UpdatedAt.Truncate(time.Microsecond)})
		}
	}
	if len(listings) == 0 {
		return nil
	}
	rules, err := checkEndpointRules(ctx, tx, listings)
	if err != nil || len(rules) == 0 {
		return err
	}
	if err = pgx.BeginFunc(ctx, tx, func(inner pgx.Tx) error { return observeListings(ctx, inner, rules, source, listings) }); err != nil {
		slog.WarnContext(ctx, "endpoint write preview unavailable")
	}
	return nil
}

type EndpointSummary struct {
	Holds      []EndpointHold `json:"holds,omitempty"`
	NewExact   map[string]int `json:"newExact,omitempty"`
	Scanned    int            `json:"scanned"`
	Candidates int            `json:"candidates"`
	Omitted    int            `json:"omitted"`
	Rechecked  int            `json:"rechecked"`
}

func reconcileEndpoints(ctx context.Context, tx pgx.Tx, s malware.Submission) *EndpointSummary {
	r := s.Endpoints
	if r == nil || !s.Complete {
		return nil
	}
	summary := &EndpointSummary{Scanned: r.Scanned, Candidates: len(r.Candidates), Omitted: r.Omitted}
	if len(r.Candidates) == 0 {
		return summary
	}
	err := pgx.BeginFunc(ctx, tx, func(inner pgx.Tx) error {
		rules, err := activeWatches(ctx, inner)
		if err != nil || len(rules) == 0 {
			return err
		}
		listings, err := endpointCandidates(ctx, inner, s)
		if err != nil {
			return err
		}
		summary.Rechecked = len(listings)
		if completeSweep(s) && s.ExistenceUnknown == 0 {
			summary.selectHolds(rules, listings, s.ObservedAt)
		}
		if err := observeListings(ctx, inner, rules, "sweep", listings); err != nil {
			return err
		}
		return summary.collectNew(ctx, inner)
	})
	if err != nil {
		slog.WarnContext(ctx, "endpoint sweep preview unavailable")
		return nil
	}
	return summary
}

func (s *EndpointSummary) notify(ctx context.Context) {
	if s != nil && len(s.NewExact) > 0 {
		slog.WarnContext(ctx, "REGISTRY_MODERATION_EXCEPTION", "reason", "new exact endpoint matches", "incidents", s.NewExact)
	}
}

// Only emit a grouped alert after the parent report commits. Matches from
// initial registration were already shown to the reviewer.
func (s *EndpointSummary) collectNew(ctx context.Context, tx pgx.Tx) error {
	rows, err := tx.Query(ctx, `WITH fresh AS (
 UPDATE endpoint_matches m SET reported=true FROM endpoint_watches w,servers s
 WHERE m.watch_id=w.id AND w.revoked_at IS NULL AND w.expires_at>now()
 AND s.server_name=m.server_name AND s.version=m.version AND COALESCE(s.content_updated_at,s.updated_at)=m.updated_at
 AND s.status<>'deleted' AND m.exact AND NOT m.reported
 RETURNING w.incident)
 SELECT incident::text,count(*) FROM fresh GROUP BY incident`)
	if err != nil {
		return err
	}
	defer rows.Close()
	s.NewExact = map[string]int{}
	for rows.Next() {
		var incident string
		var count int
		if err := rows.Scan(&incident, &count); err != nil {
			return err
		}
		s.NewExact[incident] = count
	}
	return rows.Err()
}

func endpointCandidates(ctx context.Context, tx pgx.Tx, s malware.Submission) ([]endpointListing, error) {
	rows, err := tx.Query(ctx, `SELECT s.value,s.updated_at,c.option
 FROM jsonb_to_recordset($1::jsonb) AS c(server text,version text,"updatedAt" timestamptz,option text)
 JOIN servers s ON s.server_name=c.server AND s.version=c.version AND s.updated_at=c."updatedAt"
 WHERE s.status<>'deleted'`, s.Endpoints.Candidates)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var listings []endpointListing
	for rows.Next() {
		var row endpointListing
		var option *string
		if err := rows.Scan(&row.Listing, &row.Updated, &option); err != nil {
			return nil, err
		}
		if option != nil && completeSweep(s) && s.ExistenceUnknown == 0 && s.Endpoints.Omitted == 0 && len(row.Listing.Packages) == 1 {
			candidate := malware.EndpointCandidate{Server: row.Listing.Name, Version: row.Listing.Version, Option: *option}
			if candidate.Verified(row.Listing.Packages[0]) {
				row.Verified = &s.ObservedAt
			}
		}
		listings = append(listings, row)
	}
	return listings, rows.Err()
}
