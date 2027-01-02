package database

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/registry/internal/malware"
)

type ModerationStore interface {
	PublisherModerationStore
	EndpointPreviewStore
	AutomationStore
	RecordSweep(context.Context, malware.Submission) error
	SweepBudget(context.Context, malware.BudgetRequest) (*malware.BudgetGrant, error)
	SweepCache(context.Context) (*malware.ArtifactCache, error)
	CoverageUpdates(context.Context, *SweepPreview) ([]CoverageUpdate, error)
	LatestOSVPreview(context.Context) (*SweepPreview, error)
	LatestSweepPreview(context.Context) (*SweepPreview, error)
	NamespaceBlockStore
	ModerationHistory(ctx context.Context, before, findingID int64, limit int) ([]ModerationEntry, error)
	CountTakedowns(context.Context) (int64, error)
	LastSweepImport(context.Context) (*time.Time, error)
	ObserveFindings(context.Context, time.Time, []malware.Finding, bool) error
	ListFindings(context.Context, int64, int, bool) ([]SweepFinding, error)
	ReviewFinding(context.Context, int64, int64, string, string, string) error
	SweepDismissal(context.Context, int64, int64, string, *DismissalPreview) (*DismissalPreview, error)
}

type ModerationAction struct {
	PublisherMessage string          `json:"publisherMessage,omitempty"`
	Rule             string          `json:"rule,omitempty"`
	Actor            string          `json:"actor"`
	Action           string          `json:"action"`
	Reason           string          `json:"reason"`
	Detail           json.RawMessage `json:"detail,omitempty"`
}

type moderationKey struct{}

func WithModeration(ctx context.Context, action ModerationAction) context.Context {
	return context.WithValue(ctx, moderationKey{}, action)
}

type ModerationEntry struct {
	ID        int64           `json:"id"`
	At        time.Time       `json:"at"`
	Actor     string          `json:"actor"`
	Action    string          `json:"action"`
	Target    string          `json:"target"`
	Version   string          `json:"version,omitempty"`
	Reason    string          `json:"reason,omitempty"`
	Detail    json.RawMessage `json:"detail,omitempty"`
	FindingID *int64          `json:"findingId,omitempty"`
}

func (db *PostgreSQL) ModerationHistory(ctx context.Context, before, findingID int64, limit int) ([]ModerationEntry, error) {
	rows, err := db.pool.Query(ctx, `SELECT id,recorded_at,actor,action,target,version,reason,detail,finding_id
        FROM moderation_history WHERE ($1::bigint=0 OR id<$1) AND ($2::bigint=0 OR finding_id=$2) ORDER BY id DESC LIMIT $3`, before, findingID, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[ModerationEntry])
}

func (db *PostgreSQL) CountTakedowns(ctx context.Context) (int64, error) {
	var count int64
	err := db.pool.QueryRow(ctx, `SELECT count(DISTINCT (target, version)) FROM moderation_history WHERE action='takedown'`).Scan(&count)
	return count, err
}

type SweepFinding struct {
	ID        int64           `json:"id"`
	Evidence  malware.Finding `json:"evidence"`
	FirstSeen time.Time       `json:"firstSeen"`
	LastSeen  time.Time       `json:"lastSeen"`
	Revision  int64           `json:"revision"`
	Reviewed  bool            `json:"reviewed"`
}

func (db *PostgreSQL) LastSweepImport(ctx context.Context) (*time.Time, error) {
	var through *time.Time
	err := db.pool.QueryRow(ctx, "SELECT max(through_time) FROM sweep_import_progress").Scan(&through)
	return through, err
}

func (db *PostgreSQL) ObserveFindings(ctx context.Context, at time.Time, findings []malware.Finding, finalBatch bool) error {
	return db.InTransaction(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return observeFindings(ctx, tx, at, findings, finalBatch)
	})
}

func observeFindings(ctx context.Context, tx pgx.Tx, at time.Time, findings []malware.Finding, finalBatch bool) error {
	for _, f := range findings {
		identity, err := json.Marshal([]string{f.Server, f.Version, f.Reason, f.RegistryType, f.Package, f.PackageVersion})
		if err != nil {
			return err
		}
		digest := sha256.Sum256(identity)
		slices.Sort(f.OSV)
		f.OSV = slices.Compact(f.OSV)
		_, err = tx.Exec(ctx, `INSERT INTO sweep_findings(identity_hash,evidence,first_seen,last_seen)
                VALUES($1,$2,$3,$3) ON CONFLICT(identity_hash) DO UPDATE SET
                first_seen=least(sweep_findings.first_seen,excluded.first_seen),
                last_seen=greatest(sweep_findings.last_seen,excluded.last_seen),
                evidence=CASE WHEN excluded.last_seen>sweep_findings.last_seen THEN excluded.evidence ELSE sweep_findings.evidence END,
                reviewed=CASE WHEN excluded.last_seen>sweep_findings.last_seen AND excluded.evidence<>sweep_findings.evidence THEN false ELSE sweep_findings.reviewed END,
                revision=sweep_findings.revision+CASE WHEN excluded.last_seen>sweep_findings.last_seen AND excluded.evidence<>sweep_findings.evidence THEN 1 ELSE 0 END
                WHERE excluded.last_seen>sweep_findings.last_seen OR excluded.first_seen<sweep_findings.first_seen`, hex.EncodeToString(digest[:]), f, at)
		if err != nil {
			return err
		}
	}
	if finalBatch {
		_, err := tx.Exec(ctx, `INSERT INTO sweep_import_progress(through_time) VALUES ($1)
                ON CONFLICT(singleton) DO UPDATE SET through_time=greatest(sweep_import_progress.through_time,excluded.through_time)`, at)
		return err
	}
	return nil
}

func (db *PostgreSQL) ListFindings(ctx context.Context, after int64, limit int, all bool) ([]SweepFinding, error) {
	rows, err := db.pool.Query(ctx, `SELECT id,evidence,first_seen,last_seen,revision,reviewed FROM sweep_findings
        WHERE id>$1 AND ($2 OR NOT reviewed) ORDER BY id LIMIT $3`, after, all, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[SweepFinding])
}

var ErrFindingChanged = errors.New("finding changed or already reviewed")

func (db *PostgreSQL) ReviewFinding(ctx context.Context, id, revision int64, actor, outcome, reason string) error {
	return reviewFinding(ctx, db.pool, id, revision, actor, outcome, reason)
}

func reviewFinding(ctx context.Context, exec Executor, id, revision int64, actor, outcome, reason string) error {
	tag, err := exec.Exec(ctx, `WITH reviewed AS (
        UPDATE sweep_findings SET reviewed=true WHERE id=$1 AND revision=$2 AND NOT reviewed RETURNING id,evidence,revision)
        INSERT INTO moderation_history(actor,action,target,version,reason,detail,finding_id)
        SELECT $3,'review',evidence->>'server',evidence->>'version',$4,
        jsonb_build_object('outcome',$5::text,'evidence',evidence,'revision',revision),id FROM reviewed`, id, revision, actor, reason, outcome)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrFindingChanged
	}
	return err
}

// DismissalPreview identifies the exact evidence and the reason it can be closed.
// An empty reason means the reference still needs individual review.
type DismissalPreview struct {
	ID       int64           `json:"id"`
	Revision int64           `json:"revision"`
	Evidence malware.Finding `json:"evidence"`
	Reason   string          `json:"reason"`
}

// SweepDismissal previews one open revision, or rechecks and commits that preview.
func (db *PostgreSQL) SweepDismissal(ctx context.Context, id, revision int64, actor string, apply *DismissalPreview) (*DismissalPreview, error) {
	preview := DismissalPreview{ID: id, Revision: revision}
	err := db.InTransaction(ctx, func(ctx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT evidence FROM sweep_findings WHERE id=$1 AND revision=$2 AND NOT reviewed`, id, revision).Scan(&preview.Evidence)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrFindingChanged
		}
		if err != nil {
			return err
		}
		f := preview.Evidence
		if apply != nil {
			// Serialize the eligibility check with publication, restoration and edits,
			// including the case where the listing does not exist yet.
			if err := db.AcquirePublishLock(ctx, tx, f.Server); err != nil {
				return err
			}
		}
		listing, err := db.GetServerByNameAndVersion(ctx, tx, f.Server, f.Version, false)
		switch {
		case errors.Is(err, ErrNotFound):
			preview.Reason = "The exact listing version is no longer public."
		case err != nil:
			return err
		case !f.ReferencesPackage(listing.Server.Packages):
			preview.Reason = "The public listing no longer contains the flagged package reference."
		}
		if apply == nil {
			return nil
		}
		if preview.Reason == "" || !reflect.DeepEqual(&preview, apply) {
			return ErrFindingChanged
		}
		return reviewFinding(ctx, tx, id, revision, actor, "dismissed", preview.Reason)
	})
	return &preview, err
}
