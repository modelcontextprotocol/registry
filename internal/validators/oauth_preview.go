package validators

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/registry/internal/malware"
	"golang.org/x/net/publicsuffix"
	"golang.org/x/time/rate"
)

const resourcePath = "/.well-known/oauth-protected-resource"

// Accept a single unambiguous Bearer challenge with quoted parameters.
// Never use a challenge as a general-purpose URL to fetch.
var authParam = regexp.MustCompile(`^([a-zA-Z0-9_-]+)="([^"\\]*)"\s*(,|$)`)

func (p *mcpProbe) recordChallenge(id int, resp *http.Response) {
	if id == 1 && resp.StatusCode == http.StatusUnauthorized && resp.Header.Get("Retry-After") == "" {
		p.oauthMetadata = resourceChallenge(p.endpoint, resp.Header.Values("WWW-Authenticate"))
	}
}

func resourceChallenge(endpoint string, fields []string) string {
	if len(fields) != 1 || malware.HostedHost(endpoint) == "" {
		return ""
	}
	scheme, rest, ok := strings.Cut(fields[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	seen := map[string]bool{}
	var metadata string
	for rest != "" {
		rest = strings.TrimSpace(rest)
		parts := authParam.FindStringSubmatch(rest)
		if parts == nil || (parts[3] == "," && len(parts[0]) == len(rest)) {
			return ""
		}
		name := strings.ToLower(parts[1])
		if seen[name] {
			return ""
		}
		seen[name] = true
		if name == "resource_metadata" {
			metadata = parts[2]
		}
		rest = rest[len(parts[0]):]
	}
	ep, _ := url.Parse(endpoint)
	root := "https://" + ep.Host + resourcePath
	if metadata == root || metadata == root+ep.Path {
		return metadata
	}
	return ""
}

// Each optional operator grant attests to one publisher, endpoint and issuer.
// Only a short-lived, resource-bound discovery token may be provisioned.
// No token is obtained from the network, registry, CLI or listing.
type oauthGrant struct {
	Server    string    `json:"server"`
	Endpoint  string    `json:"endpoint"`
	Issuer    string    `json:"issuer"`
	ExpiresAt time.Time `json:"expiresAt"`
	Token     string    `json:"token,omitempty"`
}

func loadGrants(path string) []oauthGrant {
	if path == "" {
		return nil
	}
	f, err := os.Open(path)
	if err == nil {
		defer f.Close()
		const limit = 64 << 10
		raw, readErr := io.ReadAll(io.LimitReader(f, limit+1))
		var grants []oauthGrant
		if readErr == nil && len(raw) <= limit && json.Unmarshal(raw, &grants) == nil && len(grants) <= 32 {
			return grants
		}
	}
	slog.Warn("OAuth preview grants unavailable, skipping authenticated checks")
	return nil
}

// NewOAuthPreview creates one serial, bounded request budget per comprehensive sweep.
// It is never installed on the API's publication or online validation path.
func (s *SweepProbes) NewOAuthPreview(path string) malware.OAuthProbe {
	b := &oauthBudget{sweep: s, grants: loadGrants(path), remaining: 16, limiter: rate.NewLimiter(2, 1), used: make(map[string]int)}
	return malware.OAuthProbe{Check: b.check, HasGrant: b.hasGrant}
}

type oauthBudget struct {
	sweep     *SweepProbes
	grants    []oauthGrant
	remaining int
	used      map[string]int
	limiter   *rate.Limiter
}

type oauthTransport struct {
	budget   *oauthBudget
	host, ip string
	next     http.RoundTripper
	grant    *oauthGrant
}

var errPreview = errors.New("OAuth preview unavailable")

func (t *oauthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	b := t.budget
	if req.URL.Hostname() != t.host || b.remaining <= 0 || b.used[t.host] >= 6 || b.used[t.ip] >= 6 || b.limiter.Wait(req.Context()) != nil {
		return nil, errPreview
	}
	if t.grant != nil {
		if req.Method != http.MethodPost || req.URL.String() != t.grant.Endpoint || !t.grant.ExpiresAt.After(time.Now()) {
			return nil, errPreview
		}
		req = req.Clone(req.Context())
		req.Header.Set("Authorization", "Bearer "+t.grant.Token)
	} else if req.Method != http.MethodGet {
		return nil, errPreview
	}
	b.remaining--
	b.used[t.host]++
	b.used[t.ip]++
	resp, err := t.next.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if probeCooldown(resp) > 0 {
		b.used[t.host], b.used[t.ip] = 6, 6
		resp.Body.Close()
		return nil, errPreview
	}
	return resp, nil
}

func (b *oauthBudget) transport(ctx context.Context, raw string) (*oauthTransport, func()) {
	tr := hostedTransport(ctx, raw, net.DefaultResolver.LookupNetIP, (&net.Dialer{}).DialContext)
	if tr == nil {
		return nil, func() {}
	}
	return &oauthTransport{budget: b, host: tr.host, ip: tr.ip, next: b.sweep.guard(tr)}, tr.CloseIdleConnections
}

func metadataJSON(ctx context.Context, tr http.RoundTripper, raw string, dest any) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil || malware.HostedHost(raw) == "" {
		return false
	}
	req.Header.Set("Accept", "application/json")
	resp, err := tr.RoundTrip(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	content, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if resp.StatusCode != http.StatusOK || err != nil || content != "application/json" {
		return false
	}
	const limit = 64 << 10
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	return err == nil && len(data) <= limit && json.Unmarshal(data, dest) == nil
}

type issuerMetadata struct {
	Issuer    string   `json:"issuer"`
	Authorize string   `json:"authorization_endpoint"`
	Token     string   `json:"token_endpoint"`
	Methods   []string `json:"code_challenge_methods_supported"`
}

func (b *oauthBudget) check(ctx context.Context, server, endpoint, metadata string) malware.OAuthEvidence {
	if b.remaining < 2 {
		return malware.OAuthEvidence{}
	}
	bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	target, closeTarget := b.transport(bounded, endpoint)
	defer closeTarget()
	if target == nil {
		return malware.OAuthEvidence{}
	}
	return b.discover(bounded, server, endpoint, metadata, target, b.transport)
}

func sameSite(a, b string) bool {
	first, err := publicsuffix.EffectiveTLDPlusOne(a)
	second, otherErr := publicsuffix.EffectiveTLDPlusOne(b)
	return err == nil && otherErr == nil && first == second
}

func (b *oauthBudget) discover(ctx context.Context, server, endpoint, metadata string, target *oauthTransport, connect func(context.Context, string) (*oauthTransport, func())) malware.OAuthEvidence {
	var empty malware.OAuthEvidence
	var resource struct {
		Resource string   `json:"resource"`
		Issuers  []string `json:"authorization_servers"`
		Methods  []string `json:"bearer_methods_supported"`
	}
	if !metadataJSON(ctx, target, metadata, &resource) || resource.Resource != endpoint || len(resource.Issuers) != 1 ||
		(resource.Methods != nil && !slices.Contains(resource.Methods, "header")) {
		return empty
	}
	issuer := resource.Issuers[0]
	if malware.HostedHost(issuer) == "" {
		return empty
	}
	grant := b.match(server, endpoint, issuer)
	// An arbitrary issuer must not redirect a probe to an unrelated service.
	if grant == nil && !sameSite(target.host, malware.HostedHost(issuer)) {
		return empty
	}
	authority, _ := url.Parse(issuer)
	provider := target
	if authority.Hostname() != target.host {
		var closeProvider func()
		provider, closeProvider = connect(ctx, issuer)
		defer closeProvider()
		if provider == nil {
			return empty
		}
	}
	var info issuerMetadata
	path := "https://" + authority.Host + "/.well-known/oauth-authorization-server" + authority.Path
	if !metadataJSON(ctx, provider, path, &info) || info.Issuer != issuer || !slices.Contains(info.Methods, "S256") ||
		malware.HostedHost(info.Authorize) != provider.host || malware.HostedHost(info.Token) != provider.host {
		return empty
	}
	hash := sha256.Sum256([]byte(strings.Join([]string{endpoint, metadata, issuer, info.Authorize, info.Token}, "\x00")))
	result := malware.OAuthEvidence{Discovery: hex.EncodeToString(hash[:]), Publisher: grant != nil || publisherDomain(server, target.host)}
	if grant != nil && grant.Token != "" {
		authenticated := *target
		authenticated.grant = grant
		result.Authenticated = probeMCP(ctx, &authenticated, endpoint).Verified()
	}
	return result
}

func (g oauthGrant) eligible(server, endpoint string, now time.Time) bool {
	return g.Server == server && g.Endpoint == endpoint && g.ExpiresAt.After(now) &&
		(g.Token == "" || (g.ExpiresAt.Sub(now) <= time.Hour && len(g.Token) <= 8192 && !strings.ContainsAny(g.Token, " \n\r\t")))
}

func (b *oauthBudget) hasGrant(server, endpoint string) bool {
	now := time.Now()
	return slices.ContainsFunc(b.grants, func(g oauthGrant) bool {
		return g.eligible(server, endpoint, now) && malware.HostedHost(g.Issuer) != ""
	})
}

func (b *oauthBudget) match(server, endpoint, issuer string) *oauthGrant {
	now := time.Now()
	for i, g := range b.grants {
		if g.Issuer == issuer && g.eligible(server, endpoint, now) {
			return &b.grants[i]
		}
	}
	return nil
}

func publisherDomain(server, host string) bool {
	namespace, _, ok := strings.Cut(server, "/")
	if !ok || strings.HasPrefix(namespace, "io.github.") {
		return false
	}
	parts := strings.Split(namespace, ".")
	slices.Reverse(parts)
	domain := strings.Join(parts, ".")
	_, err := publicsuffix.EffectiveTLDPlusOne(domain)
	return err == nil && (host == domain || strings.HasSuffix(host, "."+domain))
}
