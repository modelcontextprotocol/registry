package validators

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/registry/internal/malware"
	"github.com/stretchr/testify/require"
)

func TestHostedProbeRejectsUnsafeTargets(t *testing.T) {
	for _, raw := range []string{"https://127.0.0.1/", "https://[::1]/", "https://10.0.0.1/", "https://8.8.8.8/", "https://user@example.com", "https://example.com/?token=x", "https://example.com/{id}", "http://example.com", "https://example.com:8443", "https://example.com:/", "https://example.com/path#", "https://example.com/%7Bid%7D", "https://example.com/../secret", "https://example.com./", "https://metadata.google.internal/mcp", "https://kubernetes.default.svc.cluster.local", "https://127.0.0.1.nip.io/", "https://0x7f000001/"} {
		require.Nil(t, hostedTransport(t.Context(), raw, nil, nil), raw)
	}
}

func TestHostedTransportPinsPublicAddress(t *testing.T) {
	const raw = "https://example.com/mcp"
	ips := []netip.Addr{netip.MustParseAddr("8.8.8.8")}
	calls := 0
	lookup := func(_ context.Context, network, host string) ([]netip.Addr, error) {
		require.Equal(t, "ip", network)
		require.Equal(t, "example.com.", host)
		calls++
		return ips, nil
	}
	dial := func(_ context.Context, _, addr string) (net.Conn, error) {
		require.Equal(t, "8.8.8.8:443", addr)
		return nil, errors.New("offline")
	}
	tr := hostedTransport(t.Context(), raw, lookup, dial)
	require.NotNil(t, tr)
	require.Nil(t, tr.Proxy)
	require.False(t, tr.TLSClientConfig.InsecureSkipVerify)
	ips[0] = netip.MustParseAddr("127.0.0.1")
	for range 3 {
		_, err := tr.DialContext(t.Context(), "tcp", "example.com:443")
		require.ErrorContains(t, err, "offline")
	}
	require.Equal(t, 1, calls)
	for _, ip := range []string{"127.0.0.1", "169.254.169.254", "168.63.129.16", "10.0.0.1", "::ffff:10.0.0.1", "fc00::1", "64:ff9b::a00:1", "34.118.224.1", "192.0.2.1", "2001:db8::1", "100.64.0.1"} {
		ips = []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr(ip)}
		require.Nil(t, hostedTransport(t.Context(), raw, lookup, nil), ip)
	}
}

// Exercise the real transport without looking up or contacting a public server.
// The test certificate covers example.com. Only the final dial goes to loopback.
func TestHostedDiscoveryOverTLS(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "example.com" || r.TLS.ServerName != "example.com" || r.Method != http.MethodPost || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.Header.Get(malware.SweepSignatureHeader) != "" {
			t.Error("unexpected host, method or credentials")
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Set-Cookie", "secret=value")
		switch calls.Add(1) {
		case 1:
			w.Header().Set("Mcp-Session-Id", "ephemeral")
			_, _ = io.WriteString(w, initReply)
		case 2:
			w.WriteHeader(http.StatusAccepted)
		case 3:
			if r.Header.Get("Mcp-Session-Id") != "ephemeral" {
				t.Error("missing session")
			}
			_, _ = io.WriteString(w, listReply)
		case 4:
			http.Redirect(w, r, "https://example.com/follow", http.StatusTemporaryRedirect)
		default:
			t.Error("unexpected request")
		}
	}))
	defer server.Close()
	lookup := func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	}
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != "8.8.8.8:443" {
			return nil, errors.New("unexpected address")
		}
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
	const raw = "https://example.com/mcp"
	tr := hostedTransport(t.Context(), raw, lookup, dial)
	require.NotNil(t, tr)
	defer tr.CloseIdleConnections()
	tr.TLSClientConfig.RootCAs = x509.NewCertPool()
	tr.TLSClientConfig.RootCAs.AddCert(server.Certificate())
	require.True(t, probeMCP(t.Context(), tr, raw).Verified())
	require.Equal(t, HostedResult{Status: http.StatusTemporaryRedirect}, probeMCP(t.Context(), tr, raw))
	require.EqualValues(t, 4, calls.Load())
}
