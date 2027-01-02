package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/egress"
	"github.com/modelcontextprotocol/registry/internal/validators"
	"github.com/modelcontextprotocol/registry/internal/validators/registries"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

const maxServerVersionsPerServer = 10000

// Publish phase names emitted on the structured "publish complete"/"publish failed"
// log. validate and tx_begin happen in CreateServer, before or while starting the
// transaction; the rest inside createServerInTransaction. Constants because
// version_checks is reported from multiple branches.
const (
	phaseValidate      = "validate"
	phaseTxBegin       = "tx_begin"
	phaseAcquireLock   = "acquire_lock"
	phaseVersionChecks = "version_checks"
	phaseUnmarkLatest  = "unmark_latest"
	phaseDBCreate      = "db_create"
	phaseCommit        = "commit"
)

// publishTimings accumulates the per-phase durations reported on the single
// structured "publish complete"/"publish failed" event emitted per publish.
//
// CreateServer records the phases that run before the transaction body starts
// (validate, tx_begin); createServerInTransaction records the phases inside it.
// Splitting it that way is deliberate: the previous shape started its clock after
// pool.Begin had already returned, so a publish that spent 40s getting a
// connection logged total_ms=200 and looked healthy. That is why the HTTP
// histogram and these logs disagreed — over 7 days the histogram saw 17 publishes
// above 10s while no logged publish exceeded 6.5s.
//
// tx_begin_ms is that missing time, but note what it covers: pgxpool's Begin both
// acquires a pooled connection and issues BEGIN over the wire, so this figure is
// acquisition *plus* one database round-trip. BEGIN is normally sub-millisecond,
// so a large value still points at acquisition — but it is not proof on its own,
// and a slow database or network inflates it too. Isolating the two would mean
// timing pool.Acquire inside the database layer.
//
// total_ms covers the whole CreateServer call, so any time not accounted for by
// the named phases is transaction commit plus overhead.
type publishTimings struct {
	validateMs      int64
	txBeginMs       int64
	lockMs          int64
	versionChecksMs int64
	unmarkMs        int64
	createMs        int64
	failedPhase     string
}

// run times fn into *ms. On failure it records which phase failed and returns
// the error so the caller can abort.
func (t *publishTimings) run(name string, ms *int64, fn func() error) error {
	started := time.Now()
	err := fn()
	*ms = time.Since(started).Milliseconds()
	if err != nil {
		t.failedPhase = name
	}
	return err
}

// log emits the one structured event for this publish.
func (t *publishTimings) log(ctx context.Context, serverJSON apiv0.ServerJSON, totalMs int64, err error) {
	attrs := []any{
		"server_name", serverJSON.Name,
		"version", serverJSON.Version,
		"api_version", apiVersionFromContext(ctx),
		"total_ms", totalMs,
		"validate_ms", t.validateMs,
		"tx_begin_ms", t.txBeginMs,
		"lock_ms", t.lockMs,
		// Retain the former URL uniqueness timing field for log consumers.
		"remotes_ms", int64(0),
		"version_checks_ms", t.versionChecksMs,
		"unmark_ms", t.unmarkMs,
		"create_ms", t.createMs,
	}
	if err != nil {
		attrs = append(attrs, "failed_phase", t.failedPhase, "error", err.Error())
		slog.WarnContext(ctx, "publish failed", attrs...)
	} else {
		slog.InfoContext(ctx, "publish complete", attrs...)
	}
}

// apiVersionKey carries the API version prefix a request arrived on. Both /v0 and
// /v0.1 are registered against the same service instance, so nothing below the
// handler can otherwise tell them apart — and the publish log's "version" field
// is the server's own semver, not the API version.
type apiVersionKey struct{}

// ContextWithAPIVersion tags ctx with the API version prefix the request arrived
// on, for attribution in the publish log.
func ContextWithAPIVersion(ctx context.Context, apiVersion string) context.Context {
	return context.WithValue(ctx, apiVersionKey{}, apiVersion)
}

// apiVersionFromContext returns the tagged API version. Callers that do not tag
// the context — the importer, tests — report "unknown" rather than an empty
// value that reads as missing data.
func apiVersionFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(apiVersionKey{}).(string); ok && v != "" {
		return v
	}
	return "unknown"
}

// registryServiceImpl implements the RegistryService interface using our Database
type registryServiceImpl struct {
	db          database.Database
	cfg         *config.Config
	bulkRestore sync.Mutex
}

// NewRegistryService creates a new registry service with the provided database
func NewRegistryService(db database.Database, cfg *config.Config) RegistryService {
	return &registryServiceImpl{
		db:  db,
		cfg: cfg,
	}
}

func (s *registryServiceImpl) GitHubServerOwnerID(ctx context.Context, serverName string) (int64, error) {
	return s.db.GitHubServerOwnerID(ctx, serverName)
}

// ListServers returns registry entries with cursor-based pagination and optional filtering
func (s *registryServiceImpl) ListServers(ctx context.Context, filter *database.ServerFilter, cursor string, limit int) ([]*apiv0.ServerResponse, string, error) {
	// If limit is not set or negative, use a default limit
	if limit <= 0 {
		limit = 30
	}

	// Use the database's ListServers method with pagination and filtering
	serverRecords, nextCursor, err := s.db.ListServers(ctx, nil, filter, cursor, limit)
	if err != nil {
		return nil, "", err
	}

	return serverRecords, nextCursor, nil
}

// ListServersJSON uses the database's normalized wire cache when available.
// Alternate database implementations retain the ordinary typed path.
func (s *registryServiceImpl) ListServersJSON(ctx context.Context, filter *database.ServerFilter, cursor string, limit int) (apiv0.ServerListResponse, error) {
	if limit <= 0 {
		limit = 30
	}
	if db, ok := s.db.(interface {
		ListServersJSON(context.Context, *database.ServerFilter, string, int) (apiv0.ServerListResponse, error)
	}); ok {
		return db.ListServersJSON(ctx, filter, cursor, limit)
	}
	servers, next, err := s.ListServers(ctx, filter, cursor, limit)
	if err != nil {
		return apiv0.ServerListResponse{}, err
	}
	values := make([]apiv0.ServerResponse, len(servers))
	for i, server := range servers {
		values[i] = *server
	}
	return apiv0.ServerListResponse{Servers: values, Metadata: apiv0.Metadata{Count: len(values), NextCursor: next}}, nil
}

// GetServerByName retrieves the latest version of a server by its server name
func (s *registryServiceImpl) GetServerByName(ctx context.Context, serverName string, includeDeleted bool) (*apiv0.ServerResponse, error) {
	serverRecord, err := s.db.GetServerByName(ctx, nil, serverName, includeDeleted)
	if err != nil {
		return nil, err
	}

	return serverRecord, nil
}

// GetServerByNameAndVersion retrieves a specific version of a server by server name and version
func (s *registryServiceImpl) GetServerByNameAndVersion(ctx context.Context, serverName string, version string, includeDeleted bool) (*apiv0.ServerResponse, error) {
	serverRecord, err := s.db.GetServerByNameAndVersion(ctx, nil, serverName, version, includeDeleted)
	if err != nil {
		return nil, err
	}

	return serverRecord, nil
}

func (s *registryServiceImpl) ListServerVersions(ctx context.Context, serverName string, includeDeleted bool, cursor string, limit int) ([]*apiv0.ServerResponse, string, error) {
	return s.db.ListServerVersions(ctx, nil, serverName, includeDeleted, cursor, limit)
}

// GetAllVersionsByServerName retrieves all versions of a server by server name
func (s *registryServiceImpl) GetAllVersionsByServerName(ctx context.Context, serverName string, includeDeleted bool) ([]*apiv0.ServerResponse, error) {
	serverRecords, err := s.db.GetAllVersionsByServerName(ctx, nil, serverName, includeDeleted)
	if err != nil {
		return nil, err
	}

	return serverRecords, nil
}

// PreviewPublication checks the same policy as CreateServer without writing a version.
func (s *registryServiceImpl) PreviewPublication(ctx context.Context, req apiv0.ServerJSON) (*validators.ValidationResult, error) {
	report, err := s.checkPublication(ctx, req, true)
	if report != nil && (err == nil || !report.Valid) {
		s.previewPublisherNotices(ctx, req.Name, report)
	}
	return report, err
}

// Online validation already authenticates the publisher for this exact server.
// Optional notices must never affect real publication or admission decisions.
func (s *registryServiceImpl) previewPublisherNotices(ctx context.Context, name string, report *validators.ValidationResult) {
	store, ok := s.db.(interface {
		PublisherNotices(context.Context, string) ([]database.PublisherNotice, error)
	})
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	notices, err := store.PublisherNotices(ctx, name)
	if err != nil {
		return
	}
	for _, n := range notices {
		if n.Server != name {
			continue
		}
		report.AddIssue(validators.NewValidationIssue(validators.ValidationIssueTypeOnline, "name",
			fmt.Sprintf("Sweep preview for version %q. %s", n.Version, n.Message),
			validators.ValidationIssueSeverityWarning, "sweep-"+n.Reason))
	}
}

func (s *registryServiceImpl) checkPublication(ctx context.Context, req apiv0.ServerJSON, preview bool) (*validators.ValidationResult, error) {
	cfg, err := s.writeConfig(ctx, req, false)
	if err != nil {
		return nil, err
	}
	if controls, ok := s.db.(interface {
		CheckPublicationEndpoints(context.Context, apiv0.ServerJSON) error
	}); ok && cfg.EnableRegistryValidation && len(req.Remotes) > 0 {
		if err := controls.CheckPublicationEndpoints(ctx, req); err != nil {
			if !errors.Is(err, database.ErrEndpointBlocked) {
				return nil, err
			}
			return &validators.ValidationResult{Online: true, Issues: []validators.ValidationIssue{
				validators.NewValidationIssueFromError(validators.ValidationIssueTypeOnline, "remotes", err, "endpoint-blocked"),
			}}, err
		}
	}
	budget, _ := s.db.(egress.Budget)
	return validators.ValidatePublication(ctx, req, cfg, preview, budget)
}

// PublicationHoldError carries the public status message separately from private
// audit reasons and from the error string used in operational logs.
type PublicationHoldError struct{ Notice string }

func (*PublicationHoldError) Error() string { return database.ErrModerationHold.Error() }
func (*PublicationHoldError) Unwrap() error { return database.ErrModerationHold }

// Resolve duplicate or unavailable releases after rejection, outside the
// transaction. Preserve security blocks and skip lookups on successful writes.
func (s *registryServiceImpl) publicationRejection(ctx context.Context, listing apiv0.ServerJSON, cause error) error {
	var failure *registries.ValidationError
	duplicate := errors.Is(cause, database.ErrInvalidVersion) || errors.Is(cause, database.ErrMaxServersReached)
	if errors.Is(cause, validators.ErrKnownMalware) || errors.Is(cause, database.ErrEndpointBlocked) ||
		(!duplicate && !errors.As(cause, &failure)) {
		return cause
	}
	store, ok := s.db.(interface {
		PublisherHoldNotice(context.Context, string, string) (string, error)
	})
	if !ok {
		return cause
	}
	lookup, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	notice, err := store.PublisherHoldNotice(lookup, listing.Name, listing.Version)
	if err != nil {
		return cause
	}
	return &PublicationHoldError{Notice: notice}
}

func (s *registryServiceImpl) CreateServer(ctx context.Context, req *apiv0.ServerJSON) (result *PublicationResult, err error) {
	result = &PublicationResult{}
	start := time.Now()
	serverJSON := *req
	timings := &publishTimings{}

	defer func() {
		timings.log(ctx, serverJSON, time.Since(start).Milliseconds(), err)
	}()

	// Registry-ownership validation fans out to npm/PyPI/NuGet/Cargo/OCI/MCPB with
	// a 10s timeout per host, alongside one OSV malware query bounded at 2s. It
	// runs before the transaction opens so those round-trips never hold a pgxpool
	// connection. Inside the transaction, a burst
	// of publishes each waiting on a third-party registry would occupy connections
	// while doing no database work, starving the pool and stalling unrelated
	// requests in pool.Begin. Read the publication policy once before validation. Its connection
	// is released before contacting upstreams. The per-server advisory lock
	// still follows validation.
	if err = timings.run(phaseValidate, &timings.validateMs, func() error {
		var checkErr error
		result.Validation, checkErr = s.checkPublication(ctx, serverJSON, false)
		return checkErr
	}); err != nil {
		return result, s.publicationRejection(ctx, serverJSON, err)
	}

	// Everything from here needs the database. InTransaction calls pool.Begin
	// before invoking this callback, so the gap between these two timestamps is
	// how long it took to get a transaction started — connection acquisition plus
	// the BEGIN round-trip. See the note on publishTimings.
	beforeBegin := time.Now()
	gotConnection := false
	resp, err := database.InTransactionT(ctx, s.db, func(ctx context.Context, tx pgx.Tx) (*apiv0.ServerResponse, error) {
		gotConnection = true
		timings.txBeginMs = time.Since(beforeBegin).Milliseconds()
		return s.createServerInTransaction(ctx, tx, req, timings)
	})
	switch {
	case !gotConnection:
		// Begin never handed us a transaction, so the callback above did not run and
		// no phase inside it was reached. This is the shape the worst starvation
		// takes — Begin blocking until the context deadline — so record the whole
		// elapsed time and name the phase, rather than reporting zero against an
		// empty phase for the exact case this instrumentation targets.
		timings.txBeginMs = time.Since(beforeBegin).Milliseconds()
		timings.failedPhase = phaseTxBegin
	case err != nil && timings.failedPhase == "":
		// Every timed phase succeeded but InTransaction still failed, which leaves
		// only the commit: it runs after the callback returns and is not one of the
		// phases. Without this the log would report a failure with no phase at all.
		timings.failedPhase = phaseCommit
	}
	if err != nil {
		return nil, s.publicationRejection(ctx, serverJSON, err)
	}
	if resp != nil {
		result.ServerResponse = *resp
	}
	if !result.Validation.Online {
		result.Validation = nil
	}
	return result, nil
}

// createServerInTransaction contains the actual CreateServer logic that needs the
// database. Registry-ownership validation deliberately happens in CreateServer,
// before the transaction opens — see the comment there.
//
// Each phase is timed into the shared publishTimings so CreateServer can emit one
// structured log event per publish. During the 2026-04-27 incident a validate-only
// timing hid pool-exhaustion stalls in acquire_lock / version_checks / db_create;
// with every phase reported the next slow publish says which step to blame.
func (s *registryServiceImpl) createServerInTransaction(ctx context.Context, tx pgx.Tx, req *apiv0.ServerJSON, t *publishTimings) (resp *apiv0.ServerResponse, err error) {
	serverJSON := *req
	publishTime := time.Now()

	// Acquire advisory lock to prevent concurrent publishes of the same server
	if err = t.run(phaseAcquireLock, &t.lockMs, func() error {
		return s.db.AcquirePublishLock(ctx, tx, serverJSON.Name)
	}); err != nil {
		return nil, err
	}

	// Version checks: count, exists, current-latest (small DB lookups, but on a
	// starved pool any of them stalls until a connection is free). Bundled under
	// one phase since they share a logical step.
	var currentLatest *apiv0.ServerResponse
	if err = t.run(phaseVersionChecks, &t.versionChecksMs, func() error {
		versionCount, e := s.db.CountServerVersions(ctx, tx, serverJSON.Name)
		if e != nil && !errors.Is(e, database.ErrNotFound) {
			return e
		}
		if versionCount >= maxServerVersionsPerServer {
			return database.ErrMaxServersReached
		}
		versionExists, e := s.db.CheckVersionExists(ctx, tx, serverJSON.Name, serverJSON.Version)
		if e != nil {
			return e
		}
		if versionExists {
			return fmt.Errorf("%w: %s@%s already exists", database.ErrInvalidVersion, serverJSON.Name, serverJSON.Version)
		}
		currentLatest, e = s.db.GetCurrentLatestVersion(ctx, tx, serverJSON.Name)
		if e != nil && !errors.Is(e, database.ErrNotFound) {
			return e
		}
		return nil
	}); err != nil {
		return nil, err
	}

	// Determine if this version should be marked as latest
	isNewLatest := true
	if currentLatest != nil && (currentLatest.Meta.Official == nil || currentLatest.Meta.Official.Status != model.StatusDeleted) {
		var existingPublishedAt time.Time
		if currentLatest.Meta.Official != nil {
			existingPublishedAt = currentLatest.Meta.Official.PublishedAt
		}
		isNewLatest = CompareVersions(
			serverJSON.Version,
			currentLatest.Server.Version,
			publishTime,
			existingPublishedAt,
		) > 0
	}

	// Unmark old latest version if needed
	if isNewLatest && currentLatest != nil {
		if err = t.run(phaseUnmarkLatest, &t.unmarkMs, func() error {
			return s.db.UnmarkAsLatest(ctx, tx, serverJSON.Name)
		}); err != nil {
			return nil, err
		}
	}

	// Create metadata for the new server
	officialMeta := &apiv0.RegistryExtensions{
		Status:          model.StatusActive, /* New versions are active by default */
		StatusChangedAt: publishTime,
		PublishedAt:     publishTime,
		UpdatedAt:       publishTime,
		IsLatest:        isNewLatest,
	}

	// Insert new server version
	if err = t.run(phaseDBCreate, &t.createMs, func() error {
		var e error
		resp, e = s.db.CreateServer(ctx, tx, &serverJSON, officialMeta)
		return e
	}); err != nil {
		return nil, err
	}
	return resp, nil
}

// recalculateLatest picks the highest non-deleted version of the given server and flags it
// as latest, clearing is_latest on every other row. If every version is deleted, the highest
// deleted version keeps the flag so admin lookups (GetServerByName with includeDeleted=true)
// still find the server. Caller must hold the per-server publish lock.
func (s *registryServiceImpl) recalculateLatest(ctx context.Context, tx pgx.Tx, serverName string) error {
	versions, err := s.db.ListVersionMetadata(ctx, tx, serverName)
	if err != nil {
		return fmt.Errorf("failed to load versions for latest recalculation: %w", err)
	}

	return s.db.SetLatestVersion(ctx, tx, serverName, LatestVersion(versions))
}

// LatestVersion ranks versions identically for manual and automated holds.
func LatestVersion(versions []database.VersionMetadata) string {
	winner := pickLatestVersion(versions, false)
	if winner == "" {
		winner = pickLatestVersion(versions, true)
	}
	return winner
}

func pickLatestVersion(versions []database.VersionMetadata, allowDeleted bool) string {
	var winner *database.VersionMetadata
	for i := range versions {
		v := &versions[i]
		if !allowDeleted && v.Status == model.StatusDeleted {
			continue
		}
		if winner == nil || CompareVersions(v.Version, winner.Version, v.PublishedAt, winner.PublishedAt) > 0 {
			winner = v
		}
	}
	if winner == nil {
		return ""
	}
	return winner.Version
}

// Evaluate the current admin switch for each publish, edit and restore. An explicit
// installation-wide off or enforce mode remains authoritative.
func (s *registryServiceImpl) validateWrite(ctx context.Context, req apiv0.ServerJSON, skip bool) error {
	cfg, err := s.writeConfig(ctx, req, skip)
	if err != nil {
		return err
	}
	return validators.ValidateWriteRequest(ctx, req, cfg, skip)
}

func (s *registryServiceImpl) writeConfig(ctx context.Context, req apiv0.ServerJSON, skip bool) (*config.Config, error) {
	cfg := s.cfg
	if controls, ok := s.db.(interface {
		AutomationPolicy(context.Context) (database.AutomationPolicy, error)
	}); ok && !skip && len(req.Packages) > 0 && cfg.EnableRegistryValidation && cfg.MalwareCheckMode == config.MalwareCheckReport {
		policy, err := controls.AutomationPolicy(ctx)
		if err != nil {
			return nil, fmt.Errorf("read publication policy: %w", err)
		}
		if policy.Enabled(database.RulePublish) {
			local := *cfg
			local.MalwareCheckMode = config.MalwareCheckEnforce
			cfg = &local
		}
	}
	return cfg, nil
}

// Status-only restores have no submission handler. Always check displayed
// links and keep the offline remote policy when outbound checks are off.
func (s *registryServiceImpl) validateRestore(ctx context.Context, req apiv0.ServerJSON) error {
	if err := validators.ValidateRestoreLinks(&req); err != nil {
		return err
	}
	if err := s.validateWrite(ctx, req, false); err != nil {
		return err
	}
	if !s.cfg.EnableRegistryValidation {
		return validators.ValidateRemoteURLsOffline(req.Remotes, s.cfg.AllowPrivateRemoteURLs)
	}
	return nil
}

// Check the entire batch for holds before starting any external validation.
// The database still enforces holds atomically at write time.
func (s *registryServiceImpl) restoreCandidates(ctx context.Context, name string, version *string, moderator, withContent bool) ([]database.RestoreCandidate, error) {
	rows, err := s.db.ListRestoreCandidates(ctx, nil, name, version, withContent)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if row.Held && !moderator {
			return nil, database.ErrModerationHold
		}
	}
	return rows, nil
}

// UpdateServer validates against the version read by the caller before opening a transaction.
func (s *registryServiceImpl) UpdateServer(ctx context.Context, previous *apiv0.ServerResponse, req *apiv0.ServerJSON, statusChange *StatusChangeRequest) (*apiv0.ServerResponse, error) {
	// An edit may also restore a withdrawn version. Validate the new contents
	// unless the version will remain hidden.
	status := previous.Meta.Official.Status
	if statusChange != nil {
		status = statusChange.NewStatus
	}
	if previous.Meta.Official.Status == model.StatusDeleted && status != model.StatusDeleted {
		if _, err := s.restoreCandidates(ctx, previous.Server.Name, &previous.Server.Version, statusChange.Moderator, false); err != nil {
			return nil, err
		}
		if err := s.validateRestore(ctx, *req); err != nil {
			return nil, err
		}
	} else if err := s.validateWrite(ctx, *req, status == model.StatusDeleted); err != nil {
		return nil, err
	}

	return database.InTransactionT(ctx, s.db, func(ctx context.Context, tx pgx.Tx) (*apiv0.ServerResponse, error) {
		return s.updateServerInTransaction(ctx, tx, previous, req, statusChange)
	})
}

func (s *registryServiceImpl) updateServerInTransaction(ctx context.Context, tx pgx.Tx, previous *apiv0.ServerResponse, req *apiv0.ServerJSON, statusChange *StatusChangeRequest) (*apiv0.ServerResponse, error) {
	serverName, version := previous.Server.Name, previous.Server.Version
	if err := s.db.AcquirePublishLock(ctx, tx, serverName); err != nil {
		return nil, err
	}

	// A restore, takedown or another edit may have committed during validation.
	current, err := s.db.GetServerByNameAndVersion(ctx, tx, serverName, version, true)
	if err != nil {
		return nil, err
	}
	before, after := previous.Meta.Official, current.Meta.Official
	if before.Status != after.Status || !before.UpdatedAt.Equal(after.UpdatedAt) {
		return nil, ErrEditConflict
	}

	updatedServerResponse, err := s.db.UpdateServer(ctx, tx, serverName, version, req)
	if err != nil {
		return nil, err
	}

	// Handle status change if provided
	if statusChange != nil {
		if _, err := s.db.SetServerStatus(ctx, tx, serverName, version, statusChange.NewStatus, statusChange.StatusMessage, statusChange.Moderator); err != nil {
			return nil, err
		}
		if err := s.recalculateLatest(ctx, tx, serverName); err != nil {
			return nil, err
		}
		// Re-read to pick up the possibly updated is_latest flag.
		return s.db.GetServerByNameAndVersion(ctx, tx, serverName, version, true)
	}

	return updatedServerResponse, nil
}

// UpdateServerStatus updates the status metadata of a single version.
func (s *registryServiceImpl) UpdateServerStatus(ctx context.Context, serverName, version string, change *StatusChangeRequest) (*apiv0.ServerResponse, error) {
	rows, err := s.changeStatus(ctx, serverName, &version, change)
	if err != nil {
		return nil, err
	}
	return rows[0], nil
}

// UpdateAllVersionsStatus changes all versions in one transaction.
func (s *registryServiceImpl) UpdateAllVersionsStatus(ctx context.Context, serverName string, change *StatusChangeRequest) ([]*apiv0.ServerResponse, error) {
	return s.changeStatus(ctx, serverName, nil, change)
}

func (s *registryServiceImpl) statusTargets(ctx context.Context, tx pgx.Tx, name string, version *string) ([]*apiv0.ServerResponse, error) {
	if version == nil {
		return s.db.GetAllVersionsByServerName(ctx, tx, name, true)
	}
	row, err := s.db.GetServerByNameAndVersion(ctx, tx, name, *version, true)
	if err != nil {
		return nil, err
	}
	return []*apiv0.ServerResponse{row}, nil
}

func (s *registryServiceImpl) checkRestores(ctx context.Context, rows []database.RestoreCandidate, checked map[string]time.Time) error {
	bulk := len(rows) > 1 && s.cfg.EnableRegistryValidation
	// Limit only the external validation phase. Do not hold a database lock
	// or make a normal publish, withdrawal or single restore wait for a batch.
	if bulk {
		if !s.bulkRestore.TryLock() {
			return ErrRestoreBusy
		}
		defer s.bulkRestore.Unlock()
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	var budget validators.RestoreBudget
	for _, row := range rows {
		if row.Server == nil {
			return fmt.Errorf("cannot restore version %s: missing server data", row.Version)
		}
		if bulk {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := budget.Add(row.Server, s.cfg); err != nil {
				return fmt.Errorf("cannot restore version %s: %w", row.Version, err)
			}
		}
	}
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.validateRestore(ctx, *row.Server); err != nil {
			return fmt.Errorf("cannot restore version %s: %w", row.Version, err)
		}
		checked[row.Version] = row.UpdatedAt
	}
	return ctx.Err()
}

// Run publication checks before taking the publish lock or holding a database
// connection. Only versions becoming visible again need to be revalidated.
func (s *registryServiceImpl) changeStatus(ctx context.Context, name string, version *string, change *StatusChangeRequest) ([]*apiv0.ServerResponse, error) {
	checked := make(map[string]time.Time)
	if change.NewStatus != model.StatusDeleted {
		rows, err := s.restoreCandidates(ctx, name, version, change.Moderator, true)
		if err != nil {
			return nil, err
		}
		if err := s.checkRestores(ctx, rows, checked); err != nil {
			return nil, err
		}
	}

	return database.InTransactionT(ctx, s.db, func(ctx context.Context, tx pgx.Tx) ([]*apiv0.ServerResponse, error) {
		if err := s.db.AcquirePublishLock(ctx, tx, name); err != nil {
			return nil, err
		}
		// A concurrent edit or withdrawal may have changed what this operation
		// would restore. Never make an unchecked version visible.
		if change.NewStatus != model.StatusDeleted {
			current, err := s.db.ListRestoreCandidates(ctx, tx, name, version, false)
			if err != nil {
				return nil, err
			}
			for _, row := range current {
				at, ok := checked[row.Version]
				if !ok || !at.Equal(row.UpdatedAt) {
					return nil, ErrEditConflict
				}
			}
		}

		var err error
		if version == nil {
			_, err = s.db.SetAllVersionsStatus(ctx, tx, name, change.NewStatus, change.StatusMessage, change.Moderator)
		} else {
			_, err = s.db.SetServerStatus(ctx, tx, name, *version, change.NewStatus, change.StatusMessage, change.Moderator)
		}
		if err != nil {
			return nil, err
		}
		if err := s.recalculateLatest(ctx, tx, name); err != nil {
			return nil, err
		}
		return s.statusTargets(ctx, tx, name, version)
	})
}
