package database

import (
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/registry/internal/egress"
	"github.com/stretchr/testify/require"
)

func TestPublicationProbeAdmissionAcrossReplicas(t *testing.T) {
	db := NewTestDB(t).(*PostgreSQL)
	ctx := t.Context()
	var wg sync.WaitGroup
	var results [16]bool
	var errs [16]error
	for i := range results {
		wg.Go(func() {
			// Each reservation gets an independent transaction. Same URL even
			// across different publishers and changed DNS answers.
			p := egress.NewProbe(fmt.Sprint(i), "example.com", fmt.Sprint(i), "/mcp", http.MethodPost)
			results[i], errs[i] = db.ReserveProbe(ctx, p)
		})
	}
	wg.Wait()
	winners := 0
	for i, ok := range results {
		require.NoError(t, errs[i])
		if ok {
			winners++
		}
	}
	require.Equal(t, 1, winners)
	_, err := db.pool.Exec(ctx, "UPDATE publication_probes SET reserved_at=now()-interval '6 minutes'")
	require.NoError(t, err)
	ok, err := db.ReserveProbe(ctx, egress.NewProbe("example", "example.com", "ip", "/mcp", http.MethodPost))
	require.NoError(t, err)
	require.True(t, ok)
}

func TestPublicationProbeRollingQuotas(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit int
	}{{"host", 12}, {"ip", 24}, {"namespace", 30}, {"global", 120}} {
		t.Run(tc.name, func(t *testing.T) {
			db := NewTestDB(t).(*PostgreSQL)
			ctx := t.Context()
			for i := 0; i <= tc.limit; i += 3 {
				value := func(kind string) string {
					if kind == tc.name {
						return kind
					}
					return fmt.Sprint(i)
				}
				p := egress.NewProbe(value("namespace"), value("host"), value("ip"), fmt.Sprint(i), http.MethodPost)
				ok, err := db.ReserveProbe(ctx, p)
				require.NoError(t, err)
				require.Equal(t, i < tc.limit, ok)
			}
			_, err := db.pool.Exec(ctx, "UPDATE publication_probes SET reserved_at=now()-interval '61 seconds'")
			require.NoError(t, err)
			ok, err := db.ReserveProbe(ctx, egress.NewProbe("namespace", "host", "ip", "/new", http.MethodGet))
			require.NoError(t, err)
			require.True(t, ok)
		})
	}
}

func TestPublicationProbeCooldown(t *testing.T) {
	db := NewTestDB(t).(*PostgreSQL)
	ctx := t.Context()
	p := egress.NewProbe("publisher", "host", "ip", "/", http.MethodGet)
	ok, err := db.ReserveProbe(ctx, p)
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, db.CooldownProbe(ctx, p, time.Hour))
	require.NoError(t, db.CooldownProbe(ctx, p, time.Second))
	_, err = db.pool.Exec(ctx, "UPDATE publication_probes SET reserved_at=now()-interval '6 minutes', cooldown_until=cooldown_until-interval '6 minutes'")
	require.NoError(t, err)
	for _, other := range []egress.Probe{egress.NewProbe("other", "host", "another", "/x", http.MethodPost), egress.NewProbe("other", "alias", "ip", "/y", http.MethodPost)} {
		ok, err = db.ReserveProbe(ctx, other)
		require.NoError(t, err)
		require.False(t, ok)
	}
	ok, err = db.ReserveProbe(ctx, egress.NewProbe("publisher", "unrelated", "another", "/", http.MethodPost))
	require.NoError(t, err)
	require.True(t, ok)
	_, err = db.pool.Exec(ctx, "UPDATE publication_probes SET cooldown_until=cooldown_until-interval '5 minutes'")
	require.NoError(t, err)
	ok, err = db.ReserveProbe(ctx, p)
	require.NoError(t, err)
	require.True(t, ok)
}

func TestPublicationDeduplicatesWithinMethod(t *testing.T) {
	db := NewTestDB(t).(*PostgreSQL)
	for _, first := range []string{http.MethodGet, http.MethodPost} {
		second := http.MethodGet
		if first == http.MethodGet {
			second = http.MethodPost
		}
		for i, method := range []string{first, second, first, second} {
			p := egress.NewProbe("example", "example.com", "ip", "/"+first, method)
			ok, err := db.ReserveProbe(t.Context(), p)
			require.NoError(t, err)
			require.Equal(t, i < 2, ok)
		}
	}
	// Two GETs and two three-request handshakes counted against the same host.
	for i := range 5 {
		ok, err := db.ReserveProbe(t.Context(), egress.NewProbe("other", "example.com", "other", fmt.Sprint(i), http.MethodGet))
		require.NoError(t, err)
		require.Equal(t, i < 4, ok)
	}
}

func TestPublicationProbeIsolation(t *testing.T) {
	db := NewTestDB(t).(*PostgreSQL)
	ctx := t.Context()
	cfg := db.pool.Config()
	cfg.ConnConfig.RuntimeParams["default_transaction_isolation"] = "repeatable read"
	cfg.MaxConns = 8
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	defer pool.Close()
	worker := &PostgreSQL{pool: pool}
	lock, err := db.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = lock.Rollback(ctx) }()
	_, err = lock.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('registry.publication_probes', 0))")
	require.NoError(t, err)
	type result struct {
		ok  bool
		err error
	}
	done := make(chan result, 8)
	for i := range cap(done) {
		go func() {
			ok, e := worker.ReserveProbe(ctx, egress.NewProbe("example", "example.com", "ip", fmt.Sprint(i), http.MethodPost))
			done <- result{ok, e}
		}()
	}
	// All eight transactions must already be waiting before we release the lock.
	require.Eventually(t, func() bool {
		var n int
		e := lock.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype='advisory'
   AND database=(SELECT oid FROM pg_database WHERE datname=current_database()) AND NOT granted`).Scan(&n)
		return e == nil && n == cap(done)
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, lock.Commit(ctx))
	admitted := 0
	for range cap(done) {
		r := <-done
		require.NoError(t, r.err)
		if r.ok {
			admitted++
		}
	}
	require.Equal(t, 4, admitted)
}
