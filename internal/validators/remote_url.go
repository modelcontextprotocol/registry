package validators

import (
	"context"
	"encoding/hex"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

const (
	// remoteDNSLookupTimeout bounds a single per-hostname DNS lookup during
	// publish and update validation.
	remoteDNSLookupTimeout = 3 * time.Second

	// remoteDNSOverallTimeout bounds total wall-clock time spent resolving all
	// remote hostnames within one publish or update validation call.
	remoteDNSOverallTimeout = 8 * time.Second

	// maxRemoteHostLookupsPerRequest caps unique concrete remote DNS hostnames
	// resolved in a single publish/update request to prevent DNS amplification
	// and handler tarpits on large payloads.
	maxRemoteHostLookupsPerRequest = 32

	remoteDNSLookupConcurrency = 4

	// Bound expansion before rendering URLs. The separate DNS budget still
	// applies to unique hosts across the whole submission.
	maxAuthorityCombinations = 128
	// Include linear choices, independent ports and paths across all remotes.
	maxTemplateURLs = 512
)

// HostResolver resolves a DNS hostname to IP addresses during publish/update validation.
type HostResolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
}

var defaultHostResolver HostResolver = net.DefaultResolver

var templateVarTokenRe = regexp.MustCompile(`\{([^}]+)\}`)

var (
	// blockedRemoteIPv4Prefixes covers special-purpose and cluster-internal IPv4
	// blocks not classified by netip.Addr's built-in Is* helpers:
	//   0.0.0.0/8        RFC 1122 "this host on this network"
	//   100.64.0.0/10    RFC 6598 Carrier-Grade NAT
	//   192.0.0.0/24     RFC 6890 IETF protocol assignments
	//   198.18.0.0/15    RFC 2544 benchmarking (commonly used by service meshes/VPCs)
	//   240.0.0.0/4      RFC 1112 Class E reserved + 255.255.255.255 limited broadcast
	//   34.118.224.0/20  GKE default privately-used public IP Service CIDR
	blockedRemoteIPv4Prefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("192.0.0.0/24"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("240.0.0.0/4"),
		netip.MustParsePrefix("34.118.224.0/20"),
	}

	// blockedRemoteIPv6Prefixes covers IPv6 transition mechanisms that embed or
	// tunnel arbitrary IPv4 addresses, discard-only space, and deprecated
	// site-local ranges not covered by netip.Addr's built-in Is* classifiers:
	//   2002::/16         RFC 3056 6to4 (bits 16-47 embed IPv4)
	//   2001::/32         RFC 4380 Teredo (low 32 bits embed obfuscated IPv4)
	//   64:ff9b::/96      RFC 6052 NAT64 well-known prefix (low 32 bits embed IPv4)
	//   64:ff9b:1::/48    RFC 8215 NAT64 local-use prefix
	//   ::/96             RFC 4291 deprecated IPv4-compatible prefix (low 32 bits embed IPv4)
	//   ::ffff:0:0:0/96   RFC 2765 SIIT IPv4-translated prefix (low 32 bits embed IPv4)
	//   100::/64          RFC 6666 discard-only address block
	//   fec0::/10         RFC 3879 deprecated site-local prefix
	blockedRemoteIPv6Prefixes = []netip.Prefix{
		netip.MustParsePrefix("2002::/16"),
		netip.MustParsePrefix("2001::/32"),
		netip.MustParsePrefix("64:ff9b::/96"),
		netip.MustParsePrefix("64:ff9b:1::/48"),
		netip.MustParsePrefix("::/96"),
		netip.MustParsePrefix("::ffff:0:0:0/96"),
		netip.MustParsePrefix("100::/64"),
		netip.MustParsePrefix("fec0::/10"),
	}

	// blockedRemoteDomainSuffixes lists special-use / private TLDs (RFC 6761,
	// RFC 6762 mDNS / K8s cluster.local, RFC 8375 home.arpa, ICANN .internal)
	// and well-known public wildcard domains that unconditionally resolve to
	// loopback or internal endpoints.
	blockedRemoteDomainSuffixes = []string{
		"localhost",
		"internal",
		"local",
		"home.arpa",
		"localtest.me",
		"lvh.me",
		"vcap.me",
	}

	// wildcardIPDomains lists public wildcard DNS services that reflect an IP
	// address encoded in a subdomain label back as an A/AAAA answer. Public VPS
	// addresses on these domains remain valid; embedded non-global IPs are rejected.
	wildcardIPDomains = []string{
		"nip.io",
		"sslip.io",
		"xip.io",
		"traefik.me",
	}
)

// isValidRemoteURL validates rawURL as a remote MCP server endpoint. When
// allowPrivate is true (for self-hosted intranet registries), private/loopback/
// internal host restrictions are relaxed while structural HTTPS and authority
// safety rules remain enforced.
func isValidRemoteURL(rawURL string, allowPrivate bool) bool {
	if !IsValidURL(rawURL) {
		return false
	}

	testURL := replaceTemplateVariables(rawURL)
	u, err := url.Parse(testURL)
	if err != nil || u.Scheme != schemeHTTPS {
		return false
	}

	hostname := u.Hostname()
	if u.User != nil || strings.Contains(u.Host, "\\") || hostname == "" {
		return false
	}

	if allowPrivate {
		if strings.Contains(hostname, ":") {
			_, err := netip.ParseAddr(hostname)
			return err == nil
		}
		return true
	}

	_, isPureHost := pureAuthorityHostVariable(rawURL)
	if isDisallowedRemoteHost(hostname, isPureHost) {
		return false
	}

	// If the authority mixes literal text with {variable} tokens (e.g.
	// "https://127.0.0.1{p}", "https://{p}127-0-0-1.sslip.io/mcp", or
	// "https://YOUR_DOMAIN{p}"), also check the static host left behind when
	// template tokens are empty or begin with a path delimiter "/".
	if stripped, ok := strippedStaticAuthorityHost(rawURL, isPureHost); ok {
		if isDisallowedRemoteHost(stripped, false) {
			return false
		}
	}

	return true
}

// isDisallowedRemoteIP reports whether addr is non-global, host-scoped, or in a
// private/loopback/link-local/CGNAT/special-purpose/cluster-internal/transition
// range unsuitable for a public MCP remote server. IPv4-mapped IPv6 addresses
// (::ffff:0:0/96) are unmapped so all IPv4 checks apply consistently.
func isDisallowedRemoteIP(addr netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return true
	}
	if addr.Is6() && !addr.Is4In6() {
		for _, p := range blockedRemoteIPv6Prefixes {
			if p.Contains(addr) {
				return true
			}
		}
	}
	unmapped := addr.Unmap()
	if unmapped.IsLoopback() || unmapped.IsUnspecified() || unmapped.IsPrivate() ||
		unmapped.IsLinkLocalUnicast() || unmapped.IsLinkLocalMulticast() || unmapped.IsMulticast() {
		return true
	}
	if unmapped.Is4() {
		for _, p := range blockedRemoteIPv4Prefixes {
			if p.Contains(unmapped) {
				return true
			}
		}
	}
	if k8sHost := os.Getenv("KUBERNETES_SERVICE_HOST"); k8sHost != "" {
		if k8sAddr, err := netip.ParseAddr(k8sHost); err == nil && unmapped == k8sAddr.Unmap() {
			return true
		}
	}
	return false
}

// rawAuthorityHost extracts the raw host substring from rawURL prior to
// template replacement.
func rawAuthorityHost(rawURL string) (string, bool) {
	schemeSep := strings.Index(rawURL, "://")
	if schemeSep < 0 {
		return "", false
	}
	authority := rawURL[schemeSep+3:]
	if end := strings.IndexAny(authority, "/?#"); end >= 0 {
		authority = authority[:end]
	}
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		authority = authority[at+1:]
	}
	host := authority
	if strings.HasPrefix(host, "[") {
		if closeBracket := strings.IndexByte(host, ']'); closeBracket >= 0 {
			host = host[:closeBracket+1]
		}
	} else if colon := strings.IndexByte(host, ':'); colon >= 0 {
		host = host[:colon]
	}
	return host, true
}

// pureAuthorityHostVariable reports whether rawURL's host component is a single
// standalone {variable} token (e.g. "https://{custom_host}/mcp" or
// "https://{host}:{port}/mcp"), returning that variable's name.
func pureAuthorityHostVariable(rawURL string) (string, bool) {
	host, ok := rawAuthorityHost(rawURL)
	if !ok || !strings.HasPrefix(host, "{") || !strings.HasSuffix(host, "}") {
		return "", false
	}
	inner := host[1 : len(host)-1]
	if inner == "" || strings.ContainsAny(inner, "{}") {
		return "", false
	}
	return inner, true
}

// strippedStaticAuthorityHost removes {variable} tokens from rawURL's host and
// returns the remaining literal string when it forms a standalone candidate
// hostname (catching boundary cases like "https://attacker.example{p}" where p
// starts with "/" or "https://{p}127-0-0-1.sslip.io/mcp" where p is "").
func strippedStaticAuthorityHost(rawURL string, isPureHost bool) (string, bool) {
	if isPureHost {
		return "", false
	}
	rawHost, ok := rawAuthorityHost(rawURL)
	if !ok || !strings.Contains(rawHost, "{") {
		return "", false
	}
	stripped := templateVarTokenRe.ReplaceAllString(rawHost, "")
	if strings.Count(stripped, ".") > 1 {
		stripped = strings.TrimSuffix(stripped, ".")
	}
	if !isCompleteHostCandidate(stripped) {
		return "", false
	}
	return stripped, true
}

func isCompleteHostCandidate(h string) bool {
	if h == "" || strings.HasPrefix(h, ".") || strings.HasSuffix(h, ".") || strings.Contains(h, "..") {
		return false
	}
	if strings.HasPrefix(h, "-") || strings.HasSuffix(h, "-") || strings.Contains(h, "-.") || strings.Contains(h, ".-") {
		return false
	}
	return true
}

func schemeAndAuthority(rawURL string) string {
	schemeSep := strings.Index(rawURL, "://")
	if schemeSep < 0 {
		return rawURL
	}
	rest := rawURL[schemeSep+3:]
	prefix := rawURL
	if end := strings.IndexAny(rest, "/?#"); end >= 0 {
		prefix = rawURL[:schemeSep+3+end]
	}
	return prefix
}

// A numeric port can be checked independently unless the same token also
// occurs elsewhere in the authority (for example, in the hostname).
func independentPort(authority, name string, values []string) bool {
	token := "{" + name + "}"
	prefix, ok := strings.CutSuffix(authority, ":"+token)
	if !ok || strings.Contains(prefix, token) {
		return false
	}
	for _, value := range values {
		if _, err := strconv.ParseUint(value, 10, 16); err != nil {
			return false
		}
	}
	return true
}

type templateBudget struct{ used int }

func (b *templateBudget) reserve(n int) bool {
	b.used += n
	return b.used <= maxTemplateURLs
}

// checkRemoteTransportURL validates both obj.URL and any concrete URL
// instantiations produced by obj.Variables (Value, Choices, and Default).
func checkRemoteTransportURL(obj *model.Transport, allowPrivate bool, budget *templateBudget) ([]string, bool) {
	if !isValidRemoteURL(obj.URL, allowPrivate) {
		return nil, false
	}
	if hasUnsafeAuthorityVariableValues(obj) {
		return nil, false
	}
	strictURLs, structuralOnlyURLs, ok := instantiateRemoteVariableURLs(obj, budget)
	if !ok {
		return nil, false
	}
	for _, u := range strictURLs {
		if !isValidRemoteURL(u, allowPrivate) {
			return nil, false
		}
	}
	for _, u := range structuralOnlyURLs {
		if !isValidRemoteURL(u, true) {
			return nil, false
		}
	}
	return strictURLs, true
}

// hasUnsafeAuthorityVariableValues rejects scheme/authority/userinfo/backslash
// delimiter smuggling in any variable positioned before the path delimiter.
func hasUnsafeAuthorityVariableValues(obj *model.Transport) bool {
	if len(obj.Variables) == 0 {
		return false
	}
	for _, v := range extractTemplateVariables(schemeAndAuthority(obj.URL)) {
		in, ok := obj.Variables[v]
		if !ok {
			continue
		}
		if containsAuthorityInjectionChars(in.Value) || containsAuthorityInjectionChars(in.Default) {
			return true
		}
		for _, choice := range in.Choices {
			if containsAuthorityInjectionChars(choice) {
				return true
			}
		}
	}
	return false
}

func containsAuthorityInjectionChars(s string) bool {
	return strings.Contains(s, "://") || strings.ContainsAny(s, "@\\")
}

// instantiateRemoteVariableURLs substitutes concrete variable definitions from
// obj.Variables into obj.URL.
//
// Policy on Default vs Value/Choices:
//   - Value (fixed/non-editable) and Choices (enumerated allowed options) are
//     always strictly validated against remote host rules.
//   - Default is strictly validated whenever the variable is NOT a standalone
//     pure {host} template (catching partial-host or path-boundary defaults such
//     as "169.254.{oct}.254.sslip.io" or "attacker.example{p}"). On a pure
//     standalone {host} template (e.g. "https://{host}/mcp"), Default is checked
//     for structural HTTPS/no-userinfo validity so user-overridable self-hosted
//     templates defaulting to "localhost" or "127.0.0.1:9090" remain valid.
func instantiateRemoteVariableURLs(obj *model.Transport, budget *templateBudget) (strictURLs, structuralOnlyURLs []string, ok bool) {
	if len(obj.Variables) == 0 {
		return nil, nil, true
	}

	vars := extractTemplateVariables(obj.URL)
	pureHostVar, isPureHost := pureAuthorityHostVariable(obj.URL)
	base, hasStrict := buildBaseTemplateValues(obj, vars, pureHostVar, isPureHost)
	authority := schemeAndAuthority(obj.URL)

	// Only variables before the path can combine to change the destination.
	// Use a single choice per name even if a token appears multiple times.
	type variable struct {
		name   string
		values []string
	}
	var varying []variable
	combinations := 1
	seen := make(map[string]bool)
	for _, name := range vars {
		if seen[name] {
			continue
		}
		seen[name] = true
		in := obj.Variables[name]
		values := slices.Clone(in.Choices)
		if in.Value != "" {
			values = append(values, in.Value)
		}
		if in.Default != "" {
			if isPureHostVarName(isPureHost, pureHostVar, name) {
				if !budget.reserve(1) {
					return nil, nil, false
				}
				structuralOnlyURLs = append(structuralOnlyURLs, substituteTemplateOverride(obj.URL, base, name, in.Default))
			} else {
				values = append(values, in.Default)
			}
		}
		slices.Sort(values)
		values = slices.Compact(values)
		if len(values) < 2 {
			continue // The only strict value, if any, is already in base.
		}
		if !strings.Contains(authority, "{"+name+"}") || independentPort(authority, name, values) {
			// The base already supplies one of these values.
			if !budget.reserve(len(values) - 1) {
				return nil, nil, false
			}
			for _, value := range values {
				if value != base[name] {
					strictURLs = append(strictURLs, substituteTemplateOverride(obj.URL, base, name, value))
				}
			}
			continue
		}
		// The product limit applies to interacting variables. The submission limit also covers a single variable.
		if len(varying) > 0 && len(values) > maxAuthorityCombinations/combinations {
			return nil, nil, false
		}
		combinations *= len(values)
		varying = append(varying, variable{name, values})
	}

	// Expand all combinations, including defaults and non-default choices.
	// Each level has at least two values, so the budget also bounds depth.
	var expand func([]variable)
	expand = func(rest []variable) {
		if len(rest) == 0 {
			strictURLs = append(strictURLs, substituteTemplateMap(obj.URL, base))
			return
		}
		for _, value := range rest[0].values {
			base[rest[0].name] = value
			expand(rest[1:])
		}
	}
	if hasStrict {
		if !budget.reserve(combinations) {
			return nil, nil, false
		}
		expand(varying)
	}
	return strictURLs, structuralOnlyURLs, true
}

func isPureHostVarName(isPureHost bool, pureHostVar, varName string) bool {
	return isPureHost && varName == pureHostVar
}

func buildBaseTemplateValues(obj *model.Transport, vars []string, pureHostVar string, isPureHost bool) (map[string]string, bool) {
	baseVals := make(map[string]string, len(vars))
	hasStrictConcrete := false
	rawHost, _ := rawAuthorityHost(obj.URL)

	for _, v := range vars {
		in, ok := obj.Variables[v]
		pureVar := isPureHostVarName(isPureHost, pureHostVar, v)
		switch {
		case ok && in.Value != "":
			baseVals[v] = in.Value
			hasStrictConcrete = true
		case ok && len(in.Choices) > 0:
			baseVals[v] = in.Choices[0]
			hasStrictConcrete = true
		case ok && in.Default != "" && !pureVar:
			baseVals[v] = in.Default
			hasStrictConcrete = true
		case ok && !in.IsRequired && !pureVar && strings.Contains(rawHost, "{"+v+"}"):
			// Keep optional host tokens until the other values have been substituted.
			// The same stripped host is then checked locally and used for DNS.
			baseVals[v] = "{" + v + "}"
		default:
			baseVals[v] = fallbackPlaceholderForVar(obj.URL, v, pureVar)
		}
	}

	return baseVals, hasStrictConcrete
}

func fallbackPlaceholderForVar(rawURL, varName string, isPureHostVar bool) string {
	if isPureHostVar || varName == "host" {
		return "example.com"
	}
	if varName == "port" || strings.Contains(rawURL, ":{"+varName+"}") {
		return "8080"
	}
	if varName == "path" {
		return "api"
	}
	if varName == "protocol" || varName == "scheme" {
		return schemeHTTP
	}
	return genericTemplatePlaceholder
}

func substituteTemplateOverride(rawURL string, base map[string]string, key, val string) string {
	return templateVarTokenRe.ReplaceAllStringFunc(rawURL, func(token string) string {
		name := token[1 : len(token)-1]
		if name == key {
			return val
		}
		if b, ok := base[name]; ok {
			return b
		}
		return genericTemplatePlaceholder
	})
}

func substituteTemplateMap(rawURL string, vals map[string]string) string {
	return templateVarTokenRe.ReplaceAllStringFunc(rawURL, func(token string) string {
		name := token[1 : len(token)-1]
		if v, ok := vals[name]; ok {
			return v
		}
		return genericTemplatePlaceholder
	})
}

// isDisallowedRemoteHost reports whether hostname is disallowed for a remote MCP
// endpoint using offline structural, IP-range, and domain checks.
func isDisallowedRemoteHost(hostname string, templatedHost bool) bool {
	if hostname == "" {
		return true
	}
	hostname = strings.ToLower(strings.TrimSuffix(hostname, "."))
	if hostname == "" || strings.HasSuffix(hostname, ".") {
		return true
	}

	if strings.Contains(hostname, ":") {
		addr, err := netip.ParseAddr(hostname)
		if err != nil {
			return true
		}
		return isDisallowedRemoteIP(addr)
	}

	if addr, err := netip.ParseAddr(hostname); err == nil {
		return isDisallowedRemoteIP(addr)
	}

	labels := strings.Split(hostname, ".")
	if hasEmptyLabel(labels) || matchesDomainSuffixList(hostname, blockedRemoteDomainSuffixes) {
		return true
	}

	if len(labels) == 1 {
		return !templatedHost
	}

	if isLegacyIPv4Labels(labels) || !isValidTLDRootLabel(labels[len(labels)-1]) {
		return true
	}

	if sub, ok := cutWildcardIPDomain(hostname); ok {
		return hasDisallowedWildcardIP(sub)
	}

	return false
}

func hasEmptyLabel(labels []string) bool {
	for _, l := range labels {
		if l == "" {
			return true
		}
	}
	return false
}

func matchesDomainSuffixList(hostname string, suffixes []string) bool {
	for _, s := range suffixes {
		if hostname == s || strings.HasSuffix(hostname, "."+s) {
			return true
		}
	}
	return false
}

func isLegacyIPv4Labels(labels []string) bool {
	if len(labels) == 0 || len(labels) > 4 {
		return false
	}
	for _, l := range labels {
		if !isNumericOrHexPart(l) {
			return false
		}
	}
	return true
}

func isNumericOrHexPart(s string) bool {
	if s == "" {
		return false
	}
	if strings.HasPrefix(s, "0x") {
		if len(s) == 2 {
			return false
		}
		for i := 2; i < len(s); i++ {
			c := s[i]
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				return false
			}
		}
		return true
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isValidTLDRootLabel(tld string) bool {
	if tld == "" || strings.HasSuffix(tld, "-") {
		return false
	}
	return tld[0] >= 'a' && tld[0] <= 'z'
}

func cutWildcardIPDomain(hostname string) (string, bool) {
	for _, domain := range wildcardIPDomains {
		suffix := "." + domain
		if strings.HasSuffix(hostname, suffix) {
			return strings.TrimSuffix(hostname, suffix), true
		}
	}
	return "", false
}

func hasDisallowedWildcardIP(sub string) bool {
	labels := strings.Split(sub, ".")
	if hasDisallowedDottedIPv4(labels) {
		return true
	}
	for _, label := range labels {
		if hasDisallowedDashedIPv4(label) || hasDisallowedHexIPv4(label) || hasDisallowedDashedIPv6(label) {
			return true
		}
	}
	return false
}

func hasDisallowedDottedIPv4(labels []string) bool {
	for i := 0; i+4 <= len(labels); i++ {
		if addr, ok := parseFourDecimalOctets(labels[i : i+4]); ok && isDisallowedRemoteIP(addr) {
			return true
		}
	}
	return false
}

func hasDisallowedDashedIPv4(label string) bool {
	parts := strings.Split(label, "-")
	for i := 0; i+4 <= len(parts); i++ {
		if addr, ok := parseFourDecimalOctets(parts[i : i+4]); ok && isDisallowedRemoteIP(addr) {
			return true
		}
	}
	return false
}

func parseFourDecimalOctets(parts []string) (netip.Addr, bool) {
	var octets [4]byte
	for i := range 4 {
		p := parts[i]
		if p == "" || len(p) > 3 {
			return netip.Addr{}, false
		}
		v, err := strconv.ParseUint(p, 10, 8)
		if err != nil {
			return netip.Addr{}, false
		}
		octets[i] = byte(v)
	}
	return netip.AddrFrom4(octets), true
}

// hasDisallowedHexIPv4 inspects both the full label and every '-'-delimited
// 8-hex-character token (catching e.g. "0a000001.nip.io", "app-7f000001.nip.io",
// and "7f000001-app.nip.io").
func hasDisallowedHexIPv4(label string) bool {
	for _, token := range strings.Split(label, "-") {
		if len(token) != 8 {
			continue
		}
		b, err := hex.DecodeString(token)
		if err != nil || len(b) != 4 {
			continue
		}
		if isDisallowedRemoteIP(netip.AddrFrom4([4]byte{b[0], b[1], b[2], b[3]})) {
			return true
		}
	}
	return false
}

func hasDisallowedDashedIPv6(label string) bool {
	if !strings.Contains(label, "-") {
		return false
	}
	if addr, ok := parseDashedIPv6(label); ok && isDisallowedRemoteIP(addr) {
		return true
	}
	if strings.HasPrefix(label, "xn--") {
		return false
	}
	for i := 0; i < len(label); i++ {
		if label[i] == '-' {
			if addr, ok := parseDashedIPv6(label[i+1:]); ok && isDisallowedRemoteIP(addr) {
				return true
			}
		}
	}
	return false
}

func parseDashedIPv6(s string) (netip.Addr, bool) {
	if !strings.Contains(s, "-") {
		return netip.Addr{}, false
	}
	addr, err := netip.ParseAddr(strings.ReplaceAll(s, "-", ":"))
	if err != nil || !addr.Is6() {
		return netip.Addr{}, false
	}
	return addr, true
}

type remoteHostLookupTarget struct {
	rawURL string
	host   string
}

// collectRemoteDNSLookupTargets gathers unique concrete remote DNS hostnames in
// submission order without performing network I/O, returning the offending remote
// index if maxRemoteHostLookupsPerRequest is exceeded.
func collectRemoteDNSLookupTargets(remotes []model.Transport, allowPrivate bool) ([]remoteHostLookupTarget, int, error) {
	if allowPrivate || len(remotes) == 0 {
		return nil, -1, nil
	}

	seenHosts := make(map[string]struct{}, len(remotes))
	var targets []remoteHostLookupTarget
	var budget templateBudget

	for i := range remotes {
		remote := &remotes[i]
		if remote.URL == "" {
			continue
		}
		urls, valid := checkRemoteTransportURL(remote, false, &budget)
		if budget.used > maxTemplateURLs {
			return nil, i, fmt.Errorf("%w: more than %d remote URL expansions", ErrInvalidRemoteURL, maxTemplateURLs)
		}
		if !valid {
			continue
		}
		for _, host := range collectConcreteRemoteDNSLookupHosts(remote, urls) {
			if _, exists := seenHosts[host]; exists {
				continue
			}
			if len(targets) == maxRemoteHostLookupsPerRequest {
				return nil, i, fmt.Errorf("%w: server specifies more than %d unique remote hostnames",
					ErrInvalidRemoteURL, maxRemoteHostLookupsPerRequest)
			}
			seenHosts[host] = struct{}{}
			targets = append(targets, remoteHostLookupTarget{rawURL: remote.URL, host: host})
		}
	}

	return targets, -1, nil
}

// ValidateRemoteURLsOffline checks stored remote URLs without resolving DNS.
func ValidateRemoteURLsOffline(remotes []model.Transport, allowPrivate bool) error {
	var budget templateBudget
	for i := range remotes {
		remote := &remotes[i]
		if remote.URL == "" {
			continue
		}
		if _, ok := checkRemoteTransportURL(remote, allowPrivate, &budget); !ok {
			return fmt.Errorf("remote %d (%s): %w", i, remote.URL, ErrInvalidRemoteURL)
		}
	}
	return nil
}

// validateRemoteURLs performs write-time validation on req.Remotes.
// When allowPrivate is false, pre-collected concrete remote hostnames are
// resolved with a trailing root dot under bounded concurrency and an overall deadline.
func validateRemoteURLs(ctx context.Context, req apiv0.ServerJSON, allowPrivate bool, targets []remoteHostLookupTarget) error {
	if err := ValidateRemoteURLsOffline(req.Remotes, allowPrivate); err != nil {
		return err
	}

	if allowPrivate || len(targets) == 0 {
		return nil
	}

	return resolveRemoteHostTargets(ctx, targets)
}

func collectConcreteRemoteDNSLookupHosts(remote *model.Transport, strictURLs []string) []string {
	var hosts []string
	addHost := func(h string) {
		h = strings.ToLower(strings.TrimSuffix(h, "."))
		if h == "" {
			return
		}
		if _, err := netip.ParseAddr(h); err == nil {
			return
		}
		hosts = append(hosts, h)
	}

	rawHost, ok := rawAuthorityHost(remote.URL)
	pureHostVar, isPureHost := pureAuthorityHostVariable(remote.URL)
	if ok && !strings.Contains(rawHost, "{") {
		if u, err := url.Parse(replaceTemplateVariables(remote.URL)); err == nil {
			addHost(u.Hostname())
		}
	} else if stripped, ok := strippedStaticAuthorityHost(remote.URL, isPureHost); ok {
		addHost(stripped)
	}

	// An editable port does not make a concrete hostname unknown.
	if !hostCanBeResolved(remote, rawHost, pureHostVar, isPureHost) {
		return hosts
	}

	for _, uStr := range strictURLs {
		if stripped, ok := strippedStaticAuthorityHost(uStr, isPureHost); ok {
			addHost(stripped)
		} else if u, err := url.Parse(uStr); err == nil {
			addHost(u.Hostname())
		}
	}

	return hosts
}

func hostCanBeResolved(remote *model.Transport, rawHost, pureHostVar string, isPureHost bool) bool {
	hostVars := extractTemplateVariables(rawHost)
	if len(hostVars) == 0 {
		return false
	}
	for _, v := range hostVars {
		in, ok := remote.Variables[v]
		if !ok {
			return false
		}
		hasStrict := in.Value != "" || len(in.Choices) > 0 || (in.Default != "" && !isPureHostVarName(isPureHost, pureHostVar, v))
		if !hasStrict && (in.IsRequired || isPureHost) {
			return false
		}
	}
	return true
}

func resolveRemoteHostTargets(ctx context.Context, targets []remoteHostLookupTarget) error {
	overallCtx, cancel := context.WithTimeout(ctx, remoteDNSOverallTimeout)
	defer cancel()

	sem := make(chan struct{}, remoteDNSLookupConcurrency)
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
	)

	for _, target := range targets {
		if overallCtx.Err() != nil {
			break
		}
		mu.Lock()
		failed := firstErr != nil
		mu.Unlock()
		if failed {
			break
		}

		select {
		case sem <- struct{}{}:
		case <-overallCtx.Done():
			break
		}
		if overallCtx.Err() != nil {
			break
		}

		wg.Add(1)
		go func(t remoteHostLookupTarget) {
			defer wg.Done()
			defer func() { <-sem }()

			if err := checkRemoteHostResolution(overallCtx, t.rawURL, t.host); err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
					cancel()
				}
				mu.Unlock()
			}
		}(target)
	}

	wg.Wait()
	return firstErr
}

func checkRemoteHostResolution(ctx context.Context, rawURL, host string) error {
	lookupCtx, cancel := context.WithTimeout(ctx, remoteDNSLookupTimeout)
	defer cancel()

	// Append a trailing root dot so Go's resolver sends a single rooted query
	// rather than expanding Kubernetes ndots:5 search domains (.svc.cluster.local,
	// .google.internal).
	fqdn := strings.TrimSuffix(host, ".") + "."
	ips, err := defaultHostResolver.LookupIPAddr(lookupCtx, fqdn)
	if err != nil {
		return nil
	}
	for _, ipAddr := range ips {
		addr, ok := netip.AddrFromSlice(ipAddr.IP)
		if !ok || isDisallowedRemoteIP(addr) {
			// Do not echo the resolved IP address back to the caller, as that
			// would act as an internal DNS / Pod-IP disclosure oracle.
			return fmt.Errorf("%w: remote URL %s resolves to a disallowed non-public IP address",
				ErrInvalidRemoteURL, rawURL)
		}
	}
	return nil
}
