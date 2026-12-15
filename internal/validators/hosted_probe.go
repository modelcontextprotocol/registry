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
)

// HostedStatus returns zero for an ineligible or unreachable endpoint.
// Pin the validated address for the connection but keep the hostname for TLS.
func HostedStatus(ctx context.Context, raw string, trusted []string) int {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Hostname() == "" || !slices.Contains(trusted, u.Hostname()) ||
		(u.Port() != "" && u.Port() != "443") || strings.ContainsAny(raw, "?#{}") || !isValidRemoteURL(raw, false) {
		return 0
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", u.Hostname())
	if err != nil || len(ips) == 0 || slices.ContainsFunc(ips, isDisallowedRemoteIP) {
		return 0
	}
	target := net.JoinHostPort(ips[0].String(), "443")
	transport := &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, target)
		}}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, raw, nil)
	if err != nil {
		return 0
	}
	// RoundTrip sends just this request, without redirects, cookies or proxy settings.
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	return resp.StatusCode
}
