package validators

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/registry/pkg/model"
)

// HostedResult records only the HTTP outcome and the negotiated version of
// a completed handshake. Never persist session IDs, tool data or response text.
type HostedResult struct {
	Status   int
	Protocol string
}

// ProbeHosted sends JSON-RPC only to explicitly approved Streamable HTTP
// URLs. A hostname alone authorizes HEAD only. Never copy listing headers.
func ProbeHosted(ctx context.Context, raw, kind string, hosts, endpoints []string) HostedResult {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Hostname() == "" || (u.Port() != "" && u.Port() != "443") || strings.ContainsAny(raw, "?#{}") || !isValidRemoteURL(raw, false) {
		return HostedResult{}
	}
	handshake := kind == model.TransportTypeStreamableHTTP && slices.Contains(endpoints, raw)
	if !handshake && !slices.Contains(hosts, u.Hostname()) {
		return HostedResult{}
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", u.Hostname())
	if err != nil || len(ips) == 0 || slices.ContainsFunc(ips, isDisallowedRemoteIP) {
		return HostedResult{}
	}
	target := net.JoinHostPort(ips[0].String(), "443")
	transport := &http.Transport{DisableCompression: true, MaxResponseHeaderBytes: 32 << 10, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, target)
		}}
	defer transport.CloseIdleConnections()
	// RoundTrip never follows redirects or consults cookies or proxy settings.
	if handshake {
		return probeMCP(ctx, transport, raw)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, raw, nil)
	if err != nil {
		return HostedResult{}
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return HostedResult{}
	}
	defer resp.Body.Close()
	return HostedResult{Status: resp.StatusCode}
}

// HostedStatus checks HTTP reachability without performing a handshake.
func HostedStatus(ctx context.Context, raw string, trusted []string) int {
	return ProbeHosted(ctx, raw, "", trusted, nil).Status
}
