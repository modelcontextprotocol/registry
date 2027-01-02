// Package domainproof defines the shared DNS and HTTP login message.
package domainproof

import (
	"errors"
	"net/url"
	"strings"
)

// Marker distinguishes bound signatures from the original hex-only field.
const Marker = "v2:"

// Prefix is followed by the exact RFC3339 timestamp produced by the signer.
// Preserve the deployment path and the domain spelling used for permissions.
func Prefix(registryURL, method, domain string) (string, error) {
	base, err := BaseURL(registryURL)
	if err != nil {
		return "", err
	}
	if (method != "dns" && method != "http") || domain == "" || strings.ContainsAny(domain, "\r\n") {
		return "", errors.New("invalid domain authentication context")
	}
	return "mcp-registry-domain-v2\n" + base + "\n" + method + "\n" + domain + "\n", nil
}

// BaseURL uses the configured public URL, never request headers.
func BaseURL(raw string) (string, error) {
	const httpScheme = "http"
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != httpScheme) ||
		u.Hostname() == "" || u.User != nil || strings.ContainsAny(raw, "?#") || strings.HasSuffix(u.Host, ":") {
		return "", errors.New("domain authentication requires an HTTP(S) registry base URL without credentials, query or fragment")
	}
	host := strings.ToLower(u.Host)
	if (u.Scheme == "https" && u.Port() == "443") || (u.Scheme == httpScheme && u.Port() == "80") {
		host = strings.TrimSuffix(host, ":"+u.Port())
	}
	return u.Scheme + "://" + host + strings.TrimRight(u.EscapedPath(), "/"), nil
}
