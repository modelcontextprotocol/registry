package validators

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"time"

	"github.com/modelcontextprotocol/registry/internal/malware"
)

type HostedResult = malware.HostedResult

// ProbeHosted performs discovery only. It never uses the sweep's signing
// client, ambient proxy configuration, listing headers, cookies or redirects.
func (s *SweepProbes) ProbeHosted(ctx context.Context, raw string) HostedResult {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	transport := hostedTransport(ctx, raw, net.DefaultResolver.LookupNetIP, (&net.Dialer{}).DialContext)
	if transport == nil {
		return HostedResult{}
	}
	defer transport.CloseIdleConnections()
	return probeMCP(ctx, s.guard(transport), raw)
}

var hostedIPv6Unicast = netip.MustParsePrefix("2000::/3")

var hostedReserved = []netip.Prefix{
	netip.MustParsePrefix("168.63.129.16/32"), // Azure platform virtual address
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("3fff::/20"),
}

func unsafeHostedIP(ip netip.Addr) bool {
	if isDisallowedRemoteIP(ip) {
		return true
	}
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.Is6() && !hostedIPv6Unicast.Contains(ip) {
		return true
	}
	return slices.ContainsFunc(hostedReserved, func(p netip.Prefix) bool { return p.Contains(ip) })
}

type pinnedTransport struct {
	*http.Transport
	host, ip string
}

func hostedTransport(ctx context.Context, raw string, lookup func(context.Context, string, string) ([]netip.Addr, error), dial func(context.Context, string, string) (net.Conn, error)) *pinnedTransport {
	host := malware.HostedHost(raw)
	if host == "" || !isValidRemoteURL(raw, false) {
		return nil
	}
	// Avoid cluster search domains. Reject mixed answers and pin every RPC
	// to the same IP, retaining the original hostname for TLS verification.
	ips, err := lookup(ctx, "ip", host+".")
	if err != nil || len(ips) == 0 || slices.ContainsFunc(ips, unsafeHostedIP) {
		return nil
	}
	target := net.JoinHostPort(ips[0].Unmap().String(), "443")
	return &pinnedTransport{host: host, ip: ips[0].Unmap().String(), Transport: &http.Transport{
		DisableCompression:     true,
		MaxResponseHeaderBytes: 32 << 10,
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dial(ctx, network, target)
		},
	}}
}
