//nolint:testpackage
package service

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/validators"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

// errUnexpectedCall is returned by every countingDB method the test under test
// is not expected to reach. Returning an error rather than panicking keeps a
// surprise call visible as a test failure instead of a crash.
var errUnexpectedCall = errors.New("unexpected database call")

// countingDB is a database.Database that records how many transactions were
// opened. It exists to assert where work happens relative to the transaction
// boundary, which a real database cannot observe.
type countingDB struct {
	transactions int
}

func (d *countingDB) InTransaction(ctx context.Context, fn func(ctx context.Context, tx pgx.Tx) error) error {
	d.transactions++
	// A nil pgx.Tx is safe here: the code paths under test must fail before
	// touching it. Any use would panic and surface as a test failure.
	return fn(ctx, nil)
}

func (d *countingDB) CreateServer(context.Context, pgx.Tx, *apiv0.ServerJSON, *apiv0.RegistryExtensions) (*apiv0.ServerResponse, error) {
	return nil, errUnexpectedCall
}

func (d *countingDB) UpdateServer(context.Context, pgx.Tx, string, string, *apiv0.ServerJSON) (*apiv0.ServerResponse, error) {
	return nil, errUnexpectedCall
}

func (d *countingDB) SetServerStatus(context.Context, pgx.Tx, string, string, model.Status, *string, bool) (*apiv0.ServerResponse, error) {
	return nil, errUnexpectedCall
}

func (d *countingDB) SetAllVersionsStatus(context.Context, pgx.Tx, string, model.Status, *string, bool) ([]*apiv0.ServerResponse, error) {
	return nil, errUnexpectedCall
}

func (d *countingDB) ListServers(context.Context, pgx.Tx, *database.ServerFilter, string, int) ([]*apiv0.ServerResponse, string, error) {
	return nil, "", errUnexpectedCall
}

func (d *countingDB) GetServerByName(context.Context, pgx.Tx, string, bool) (*apiv0.ServerResponse, error) {
	return nil, errUnexpectedCall
}

func (d *countingDB) GetServerByNameAndVersion(context.Context, pgx.Tx, string, string, bool) (*apiv0.ServerResponse, error) {
	return nil, errUnexpectedCall
}

func (d *countingDB) ListServerVersions(context.Context, pgx.Tx, string, bool, string, int) ([]*apiv0.ServerResponse, string, error) {
	return nil, "", errUnexpectedCall
}

func (d *countingDB) GetAllVersionsByServerName(context.Context, pgx.Tx, string, bool) ([]*apiv0.ServerResponse, error) {
	return nil, errUnexpectedCall
}

func (d *countingDB) ListRestoreCandidates(context.Context, pgx.Tx, string, *string, bool) ([]database.RestoreCandidate, error) {
	return nil, errUnexpectedCall
}

func (d *countingDB) ListVersionMetadata(context.Context, pgx.Tx, string) ([]database.VersionMetadata, error) {
	return nil, errUnexpectedCall
}

func (d *countingDB) GetCurrentLatestVersion(context.Context, pgx.Tx, string) (*apiv0.ServerResponse, error) {
	return nil, errUnexpectedCall
}

func (d *countingDB) CountServerVersions(context.Context, pgx.Tx, string) (int, error) {
	return 0, errUnexpectedCall
}

func (d *countingDB) CheckVersionExists(context.Context, pgx.Tx, string, string) (bool, error) {
	return false, errUnexpectedCall
}

func (d *countingDB) UnmarkAsLatest(context.Context, pgx.Tx, string) error { return errUnexpectedCall }

func (d *countingDB) SetLatestVersion(context.Context, pgx.Tx, string, string) error {
	return errUnexpectedCall
}

func (d *countingDB) GitHubServerOwnerID(context.Context, string) (int64, error) {
	return 0, errUnexpectedCall
}

func (d *countingDB) AcquirePublishLock(context.Context, pgx.Tx, string) error {
	return errUnexpectedCall
}

func (d *countingDB) Close() error { return nil }

// serverWithUnvalidatablePackage returns a request whose registry-ownership
// check fails without any network access: ValidatePackage rejects an unknown
// registry type outright.
func serverWithUnvalidatablePackage() *apiv0.ServerJSON {
	return &apiv0.ServerJSON{
		Name:        "io.github.example/publish-transaction-test",
		Description: "server used to assert transaction boundaries",
		Version:     "1.0.0",
		Packages: []model.Package{
			{
				RegistryType: "not-a-real-registry",
				Identifier:   "example",
				Version:      "1.0.0",
			},
		},
	}
}

// capturePublishLogs redirects the default slog logger for the duration of the
// test and returns a function yielding everything written to it. The publish
// phase timings are only observable through that log line.
func capturePublishLogs(t *testing.T) func() string {
	t.Helper()
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return buf.String
}

// Registry-ownership validation reaches out to npm, PyPI, NuGet, Cargo, OCI and
// MCPB over the network. Doing that inside the transaction pins a pgxpool
// connection for the duration of those round-trips, so under a publish burst
// connections are held by requests that are only waiting on third parties and
// everything behind them blocks in pool.Begin. Validating before the
// transaction opens is what keeps a slow upstream from consuming a connection.
func TestCreateServerValidatesBeforeOpeningTransaction(t *testing.T) {
	db := &countingDB{}
	svc := NewRegistryService(db, &config.Config{EnableRegistryValidation: true})

	_, err := svc.CreateServer(context.Background(), serverWithUnvalidatablePackage())

	require.Error(t, err, "an unknown registry type must fail registry validation")
	assert.Equal(t, 0, db.transactions,
		"registry validation failed, so no transaction should have been opened: validation must run before the transaction to avoid holding a pool connection during external HTTP calls")
}

func TestUpdateServerValidatesBeforeOpeningTransaction(t *testing.T) {
	db := &countingDB{}
	svc := NewRegistryService(db, &config.Config{EnableRegistryValidation: true})
	req := serverWithUnvalidatablePackage()
	previous := &apiv0.ServerResponse{Server: *req, Meta: apiv0.ResponseMeta{Official: &apiv0.RegistryExtensions{Status: model.StatusActive}}}

	_, err := svc.UpdateServer(context.Background(), previous, req, nil)

	require.Error(t, err)
	assert.Zero(t, db.transactions)
}

// countingTransport counts outbound HTTP requests and answers none of them.
type countingTransport struct {
	requests atomic.Int32
}

func (c *countingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	c.requests.Add(1)
	return nil, errors.New("outbound request refused by test transport")
}

// stubDefaultTransport routes the npm, PyPI, NuGet, cargo, MCPB and OSV
// clients, which leave Transport unset and so use http.DefaultTransport,
// through a countingTransport for the duration of t. OCI lookups go through
// go-containerregistry's own transport and are not counted, so no case below
// uses an OCI package.
func stubDefaultTransport(t *testing.T) *countingTransport {
	t.Helper()
	transport := &countingTransport{}
	previous := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = previous })
	return transport
}

// The importer hands records from a /v0/servers source straight to
// CreateServer without running ValidateServerJSON, so the dot-segment check has
// to hold in ValidateWriteRequest itself, before any registry or OSV request.
// Edits go through the same check, including edits of a deleted version, which
// skip registry validation altogether.
func TestWritesRejectDotSegmentPackageBeforeOutboundRequests(t *testing.T) {
	packages := []struct {
		name string
		pkg  model.Package
	}{
		{"npm identifier", model.Package{RegistryType: model.RegistryTypeNPM, Identifier: "..", Version: "1.0.0"}},
		{"pypi version", model.Package{RegistryType: model.RegistryTypePyPI, Identifier: "example", Version: ".."}},
		{"nuget version with build metadata", model.Package{RegistryType: model.RegistryTypeNuGet, Identifier: "Example.Package", Version: "..+build"}},
	}
	writes := []struct {
		name  string
		write func(RegistryService, *apiv0.ServerJSON) error
	}{
		{"create", func(svc RegistryService, req *apiv0.ServerJSON) error {
			_, err := svc.CreateServer(context.Background(), req)
			return err
		}},
		{"update", func(svc RegistryService, req *apiv0.ServerJSON) error {
			previous := &apiv0.ServerResponse{Server: *req, Meta: apiv0.ResponseMeta{Official: &apiv0.RegistryExtensions{Status: model.StatusActive}}}
			_, err := svc.UpdateServer(context.Background(), previous, req, nil)
			return err
		}},
		{"update deleted version", func(svc RegistryService, req *apiv0.ServerJSON) error {
			previous := &apiv0.ServerResponse{Server: *req, Meta: apiv0.ResponseMeta{Official: &apiv0.RegistryExtensions{Status: model.StatusDeleted}}}
			_, err := svc.UpdateServer(context.Background(), previous, req, nil)
			return err
		}},
	}
	cfg := &config.Config{EnableRegistryValidation: true, MalwareCheckMode: config.MalwareCheckEnforce}

	for _, w := range writes {
		for _, p := range packages {
			t.Run(w.name+"/"+p.name, func(t *testing.T) {
				transport := stubDefaultTransport(t)
				db := &countingDB{}
				svc := NewRegistryService(db, cfg)

				err := w.write(svc, &apiv0.ServerJSON{
					Name:        "io.github.example/dot-segment",
					Description: "server used to assert dot segments are refused before outbound requests",
					Version:     "1.0.0",
					Packages:    []model.Package{p.pkg},
				})

				require.ErrorIs(t, err, validators.ErrPackageDotSegment)
				assert.Zero(t, transport.requests.Load(), "no registry or OSV request may be made for a dot-segment package")
				assert.Zero(t, db.transactions)
			})
		}
	}

	// Control: the same setup with an ordinary package does reach the
	// transport, so a zero count above means the request was never made.
	t.Run("ordinary package reaches the transport", func(t *testing.T) {
		transport := stubDefaultTransport(t)
		svc := NewRegistryService(&countingDB{}, cfg)

		_, err := svc.CreateServer(context.Background(), &apiv0.ServerJSON{
			Name:        "io.github.example/dot-segment",
			Description: "server used to assert dot segments are refused before outbound requests",
			Version:     "1.0.0",
			Packages:    []model.Package{{RegistryType: model.RegistryTypeNPM, Identifier: "example", Version: "1.0.0"}},
		})

		require.Error(t, err)
		assert.NotZero(t, transport.requests.Load())
	})
}

// slowBeginDB simulates a starved connection pool: pool.Begin blocks before the
// transaction body runs. Everything after that succeeds, so a publish against it
// spends nearly all its time waiting for a connection.
type slowBeginDB struct {
	countingDB
	beginDelay time.Duration
}

func (d *slowBeginDB) InTransaction(ctx context.Context, fn func(ctx context.Context, tx pgx.Tx) error) error {
	time.Sleep(d.beginDelay)
	d.transactions++
	return fn(ctx, nil)
}

func (d *slowBeginDB) AcquirePublishLock(context.Context, pgx.Tx, string) error { return nil }

func (d *slowBeginDB) CountServerVersions(context.Context, pgx.Tx, string) (int, error) {
	return 0, nil
}

func (d *slowBeginDB) CheckVersionExists(context.Context, pgx.Tx, string, string) (bool, error) {
	return false, nil
}

func (d *slowBeginDB) GetCurrentLatestVersion(context.Context, pgx.Tx, string) (*apiv0.ServerResponse, error) {
	return nil, database.ErrNotFound
}

func (d *slowBeginDB) CreateServer(_ context.Context, _ pgx.Tx, serverJSON *apiv0.ServerJSON, meta *apiv0.RegistryExtensions) (*apiv0.ServerResponse, error) {
	return &apiv0.ServerResponse{Server: *serverJSON, Meta: apiv0.ResponseMeta{Official: meta}}, nil
}

// Time spent waiting for a pool connection was invisible: InTransaction calls
// pool.Begin before invoking the transaction body, and the old timing started
// inside that body. A publish stalled 40s on a starved pool therefore logged
// total_ms=200 and looked healthy, which is why the HTTP metric and these logs
// disagreed. tx_begin_ms has to account for it.
func TestCreateServerReportsTransactionBeginLatency(t *testing.T) {
	logs := capturePublishLogs(t)
	const beginDelay = 150 * time.Millisecond
	db := &slowBeginDB{beginDelay: beginDelay}
	svc := NewRegistryService(db, &config.Config{EnableRegistryValidation: false})

	_, err := svc.CreateServer(context.Background(), &apiv0.ServerJSON{
		Name:        "io.github.example/pool-wait-test",
		Description: "server used to assert the pool wait is measured",
		Version:     "1.0.0",
	})
	require.NoError(t, err)

	txBeginMs, ok := phaseValueFromLog(t, logs(), "tx_begin_ms")
	require.True(t, ok, "the publish log must report tx_begin_ms")
	assert.GreaterOrEqual(t, txBeginMs, beginDelay.Milliseconds(),
		"tx_begin_ms must cover the time pool.Begin blocked, otherwise a starved pool is invisible in the logs")
}

// failingBeginDB never hands out a connection: InTransaction blocks and then
// fails without invoking the transaction body, the way pool.Begin behaves when a
// starved pool hits the context deadline.
type failingBeginDB struct {
	countingDB
	beginDelay time.Duration
	beginErr   error
}

func (d *failingBeginDB) InTransaction(context.Context, func(context.Context, pgx.Tx) error) error {
	time.Sleep(d.beginDelay)
	return d.beginErr
}

// The worst pool starvation ends with Begin failing on the context deadline, and
// then the transaction body never runs. Recording the wait only from inside that
// body would report tx_begin_ms=0 with no failing phase for precisely the case
// this instrumentation exists to catch.
func TestCreateServerReportsBeginLatencyWhenBeginNeverSucceeds(t *testing.T) {
	logs := capturePublishLogs(t)
	const beginDelay = 150 * time.Millisecond
	db := &failingBeginDB{beginDelay: beginDelay, beginErr: context.DeadlineExceeded}
	svc := NewRegistryService(db, &config.Config{EnableRegistryValidation: false})

	_, err := svc.CreateServer(context.Background(), &apiv0.ServerJSON{
		Name:        "io.github.example/begin-failure",
		Description: "server used to assert a failed Begin is still attributed",
		Version:     "1.0.0",
	})
	require.Error(t, err)

	out := logs()
	txBeginMs, ok := phaseValueFromLog(t, out, "tx_begin_ms")
	require.True(t, ok, "the publish log must report tx_begin_ms")
	assert.GreaterOrEqual(t, txBeginMs, beginDelay.Milliseconds(),
		"the wait before Begin failed must still be reported, otherwise the worst starvation logs as zero")
	assert.Contains(t, out, "failed_phase="+phaseTxBegin,
		"a publish that never got a connection must be attributed to acquiring one, not to an empty phase")
}

// The log event moved out of the transaction body, so the deferred logger has to
// observe errors raised inside it too — otherwise failures after the transaction
// opens would stop being reported. Guards that, rather than driving new code.
func TestCreateServerLogsFailureRaisedInsideTransaction(t *testing.T) {
	logs := capturePublishLogs(t)
	db := &countingDB{} // AcquirePublishLock returns errUnexpectedCall
	svc := NewRegistryService(db, &config.Config{EnableRegistryValidation: false})

	_, err := svc.CreateServer(context.Background(), &apiv0.ServerJSON{
		Name:        "io.github.example/in-transaction-failure",
		Description: "server used to assert in-transaction failures are logged",
		Version:     "1.0.0",
	})

	require.Error(t, err)
	require.Equal(t, 1, db.transactions, "the failure must occur after the transaction opened")
	out := logs()
	assert.Contains(t, out, "publish failed")
	assert.Contains(t, out, "failed_phase="+phaseAcquireLock,
		"a phase failing inside the transaction must still be named in the log event")
}

// phaseValueFromLog pulls a single integer phase field out of the captured
// "key=value" slog text output.
func phaseValueFromLog(t *testing.T, out, field string) (int64, bool) {
	t.Helper()
	m := regexp.MustCompile(field + `=(\d+)`).FindStringSubmatch(out)
	if m == nil {
		return 0, false
	}
	v, err := strconv.ParseInt(m[1], 10, 64)
	require.NoError(t, err)
	return v, true
}

// Moving validation out of the transaction must not cost us the diagnostic log
// line: a validation failure still has to report one "publish failed" event
// naming the phase that failed.
func TestCreateServerLogsValidationFailureWithPhase(t *testing.T) {
	logs := capturePublishLogs(t)
	svc := NewRegistryService(&countingDB{}, &config.Config{EnableRegistryValidation: true})

	_, err := svc.CreateServer(context.Background(), serverWithUnvalidatablePackage())
	require.Error(t, err)

	out := logs()
	assert.Contains(t, out, "publish failed", "a failed publish must emit its structured log event")
	assert.Contains(t, out, "failed_phase=validate", "the event must name validate as the failing phase")
	assert.Equal(t, 1, strings.Count(out, "publish failed"), "exactly one event per publish")
}

// Both /v0 and /v0.1 route to the same service methods, so without an explicit
// tag the publish log cannot say which API version a slow publish arrived on.
// The log's existing "version" field is the server's semver, not the API version.
func TestCreateServerLogsAPIVersionFromContext(t *testing.T) {
	logs := capturePublishLogs(t)
	svc := NewRegistryService(&slowBeginDB{}, &config.Config{EnableRegistryValidation: false})

	_, err := svc.CreateServer(ContextWithAPIVersion(context.Background(), "/v0.1"), &apiv0.ServerJSON{
		Name:        "io.github.example/api-version-test",
		Description: "server used to assert the API version is attributed",
		Version:     "1.0.0",
	})
	require.NoError(t, err)

	assert.Contains(t, logs(), "api_version=/v0.1",
		"the publish log must report which API version the request arrived on")
}

// Callers that do not tag the context (importer, tests, future callers) must not
// produce a blank field that reads as missing data.
func TestCreateServerLogsUnknownAPIVersionWhenUntagged(t *testing.T) {
	logs := capturePublishLogs(t)
	svc := NewRegistryService(&slowBeginDB{}, &config.Config{EnableRegistryValidation: false})

	_, err := svc.CreateServer(context.Background(), &apiv0.ServerJSON{
		Name:        "io.github.example/api-version-absent",
		Description: "server used to assert the untagged default",
		Version:     "1.0.0",
	})
	require.NoError(t, err)

	assert.Contains(t, logs(), "api_version=unknown",
		"an untagged context should report unknown rather than an empty value")
}

// commitFailureDB runs the transaction body successfully and then fails the
// commit, the way PostgreSQL.InTransaction behaves when tx.Commit errors after
// the callback returned nil.
type commitFailureDB struct {
	slowBeginDB
	commitErr error
}

func (d *commitFailureDB) InTransaction(ctx context.Context, fn func(ctx context.Context, tx pgx.Tx) error) error {
	d.transactions++
	if err := fn(ctx, nil); err != nil {
		return err
	}
	return d.commitErr
}

// Every timed phase can succeed and the publish still fail, because the commit
// happens after the transaction body returns and is not one of the phases. That
// left the outer logger reporting a failure with no phase attached — the same
// unattributed-failure gap as a failed Begin, at the other end of the transaction.
func TestCreateServerAttributesACommitFailure(t *testing.T) {
	logs := capturePublishLogs(t)
	db := &commitFailureDB{commitErr: errors.New("failed to commit transaction: connection reset by peer")}
	svc := NewRegistryService(db, &config.Config{EnableRegistryValidation: false})

	_, err := svc.CreateServer(context.Background(), &apiv0.ServerJSON{
		Name:        "io.github.example/commit-failure",
		Description: "server used to assert a commit failure is attributed",
		Version:     "1.0.0",
	})
	require.Error(t, err)

	out := logs()
	assert.Contains(t, out, "failed_phase="+phaseCommit,
		"a publish that failed only at commit must name the commit phase")
	assert.NotContains(t, out, `failed_phase=""`,
		"the log must never report a failure with no phase attached")
}
