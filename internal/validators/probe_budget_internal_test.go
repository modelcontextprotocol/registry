package validators

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/registry/internal/egress"
	"github.com/modelcontextprotocol/registry/internal/malware"
	"github.com/stretchr/testify/require"
)

type testProbeBudget struct {
	allowed          bool
	err              error
	reserved, cooled egress.Probe
	delay            time.Duration
}

func (b *testProbeBudget) ReserveProbe(_ context.Context, p egress.Probe) (bool, error) {
	b.reserved = p
	return b.allowed, b.err
}

func (b *testProbeBudget) CooldownProbe(_ context.Context, p egress.Probe, delay time.Duration) error {
	b.cooled = p
	b.delay = delay
	return nil
}

func TestPublicationProbePinnedAndFailClosed(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "180")
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()
	const raw = "https://example.com:443/mcp"
	lookup := func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("::ffff:8.8.8.8")}, nil
	}
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != "8.8.8.8:443" {
			return nil, errors.New("wrong address")
		}
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
	pinned := hostedTransport(t.Context(), raw, lookup, dial)
	require.NotNil(t, pinned)
	defer pinned.CloseIdleConnections()
	pinned.TLSClientConfig.RootCAs = x509.NewCertPool()
	pinned.TLSClientConfig.RootCAs.AddCert(server.Certificate())
	access := publicationAccess{namespace: "io.github.Example"}
	require.Nil(t, access.reserve(t.Context(), raw, http.MethodPost, pinned))
	b := &testProbeBudget{}
	access.budget = b
	require.Nil(t, access.reserve(t.Context(), raw, http.MethodPost, pinned))
	b.allowed = true
	b.err = errors.New("budget unavailable")
	require.Nil(t, access.reserve(t.Context(), raw, http.MethodPost, pinned))
	require.Zero(t, calls.Load())
	b.err = nil
	tr := access.reserve(t.Context(), raw, http.MethodPost, pinned)
	require.NotNil(t, tr)
	require.Equal(t, egress.NewProbe("io.github.example", "example.com", "8.8.8.8", "/mcp", http.MethodPost), b.reserved)
	require.Zero(t, probeMCP(t.Context(), tr, raw+"/other").Status)
	require.Equal(t, malware.WebsiteUnavailable, checkWebsite(t.Context(), tr, raw).Check)
	require.Zero(t, calls.Load())
	require.Zero(t, probeMCP(t.Context(), tr, raw).Status)
	require.Equal(t, b.reserved, b.cooled)
	require.Equal(t, 3*time.Minute, b.delay)
	require.Equal(t, malware.WebsiteUnavailable, checkWebsite(t.Context(), tr, raw).Check)
	require.EqualValues(t, 1, calls.Load())
}

func TestProbeRetryDelays(t *testing.T) {
	for _, tc := range []struct {
		status int
		hint   string
		delay  time.Duration
	}{
		{200, "", 0}, {404, "", 0}, {429, "", time.Minute}, {503, "", time.Minute},
		{404, "bogus", time.Minute}, {200, "120", 2 * time.Minute}, {429, "86400", egress.MaxCooldown},
		{503, time.Now().Add(time.Hour).UTC().Format(http.TimeFormat), egress.MaxCooldown},
	} {
		r := previewResponse(tc.status, "")
		r.Header.Set("Retry-After", tc.hint)
		require.Equal(t, tc.delay, probeCooldown(r))
		r.Body.Close()
	}
}

func TestSweepProbeSharedLimits(t *testing.T) {
	for _, sameIP := range []bool{false, true} {
		var s SweepProbes
		calls := 0
		next := probeTransport(func(*http.Request) *http.Response {
			calls++
			return previewResponse(200, resourceDocument)
		})
		for i := range 3000 {
			host, ip := "example.com", fmt.Sprint(i)
			if sameIP {
				host, ip = fmt.Sprint(i)+".example.com", "8.8.8.8"
			}
			tr := &sweepTransport{&s, host, ip, next}
			ok := metadataJSON(t.Context(), tr, "https://"+host+resourcePath, &struct{}{})
			require.Equal(t, i < sweepDestinationRequests, ok)
		}
		require.Equal(t, sweepDestinationRequests, calls)
	}
}

func TestSweepProbeThrottleAcrossPhases(t *testing.T) {
	for _, status := range []int{404, 429, 503} {
		var s SweepProbes
		next := probeTransport(func(*http.Request) *http.Response {
			r := previewResponse(status, "")
			if status == 404 {
				r.Header.Set("Retry-After", "60")
			}
			return r
		})
		tr := &sweepTransport{&s, "example.com", "8.8.8.8", next}
		result := probeMCP(t.Context(), tr, "https://example.com/mcp")
		require.False(t, result.Verified())
		require.NotEqual(t, 404, result.Status)
		tr.next = probeTransport(func(*http.Request) *http.Response { t.Fatal("request after throttle"); return nil })
		tr.host = "alias.example.com"
		require.Equal(t, malware.WebsiteUnavailable, checkWebsite(t.Context(), tr, "https://alias.example.com/").Check)
		tr.host, tr.ip = "example.com", "1.1.1.1"
		require.False(t, metadataJSON(t.Context(), tr, "https://example.com"+resourcePath, &struct{}{}))
	}
}

func TestMaskedQuotaStopsSharedProbes(t *testing.T) {
	for _, code := range []int{403, 404, 410} {
		for _, header := range []string{"RateLimit-Remaining", "X-RateLimit-Remaining"} {
			r := &http.Response{StatusCode: code, Header: make(http.Header), Body: http.NoBody}
			require.Zero(t, probeCooldown(r))
			r.Header.Set(header, "0;w=60")
			require.Equal(t, time.Minute, probeCooldown(r))
			calls := 0
			tr := &sweepTransport{&SweepProbes{}, "example.com", "8.8.8.8", probeTransport(func(*http.Request) *http.Response { calls++; return r })}
			require.Zero(t, probeMCP(t.Context(), tr, "https://example.com/mcp").Status)
			tr.host = "alias.example.com"
			require.Equal(t, malware.WebsiteUnavailable, checkWebsite(t.Context(), tr, "https://alias.example.com/").Check)
			require.Equal(t, 1, calls)
		}
	}
}
