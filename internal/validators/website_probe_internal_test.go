package validators

import (
	"net/http"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/registry/internal/malware"
	"github.com/stretchr/testify/require"
)

func TestWebsiteSetupHints(t *testing.T) {
	const raw = "https://example.com/setup"
	for _, tc := range []struct {
		status      int
		media, body string
		want        malware.WebsiteCheck
	}{
		{200, "text/html; charset=utf-8", `<p>MCP-Server</p><code>https://example.com/api/v1/mcp</code>`, malware.WebsiteSetup},
		{200, "text/markdown", "Install the Model Context Protocol server with npx", malware.WebsiteSetup},
		{200, "text/plain", `{"mcpServers":{"demo":{"command":"uvx"}}}`, malware.WebsiteSetup},
		{200, "text/html", `<!-- MCP install --><script>connect MCP</script><style>mcp setup</style><a href="https://example.com/mcp">Install</a>`, malware.WebsiteNoHints},
		{200, "text/html", "MCP home", malware.WebsiteNoHints},
		{200, "text/html", strings.Repeat("x", 256<<10) + " install MCP", malware.WebsiteNoHints},
		{200, "application/octet-stream", "MCP setup", malware.WebsiteUnavailable},
		{302, "text/html", "MCP setup", malware.WebsiteUnavailable},
		{401, "text/html", "MCP setup", malware.WebsiteAuth},
		{404, "text/html", "MCP setup", malware.WebsiteNotFound},
		{429, "text/html", "MCP setup", malware.WebsiteUnavailable},
	} {
		calls := 0
		tr := probeTransport(func(req *http.Request) *http.Response {
			calls++
			require.Equal(t, http.MethodGet, req.Method)
			require.Equal(t, raw, req.URL.String())
			require.Equal(t, 1, len(req.Header))
			require.NotEmpty(t, req.Header.Get("Accept"))
			resp := probeReply(tc.status, tc.media, tc.body)
			resp.Header.Set("Location", "https://elsewhere.example.org/")
			return resp
		})
		result := checkWebsite(t.Context(), tr, raw)
		require.Equal(t, tc.want, result.Check)
		require.Equal(t, tc.status, result.Status)
		require.Equal(t, 1, calls)
	}
	for _, raw := range []string{"http://example.org", "https://127.0.0.1/", "https://example.org/?token=test", "https://user@example.com", "https://metadata.google.internal"} {
		result := new(SweepProbes).ProbeWebsite(t.Context(), raw)
		require.Equal(t, malware.WebsiteUnchecked, result.Check)
		require.Zero(t, result.Status)
	}
}

func TestWebsiteSetupPackagesOnlyFromPageText(t *testing.T) {
	tr := probeTransport(func(*http.Request) *http.Response {
		return probeReply(200, "text/html", `<script>uvx script-package</script><style>uvx style-package</style><!-- uvx comment --><h2>MCP</h2><code>pip install demo==1.2.3</code><a href="https://example.org/next">More</a>`)
	})
	result := checkWebsite(t.Context(), tr, "https://example.org/setup")
	require.Equal(t, malware.WebsiteSetup, result.Check)
	require.Equal(t, []malware.Package{{RegistryType: "pypi", Identifier: "demo", Version: "1.2.3"}}, result.Packages)
}

func TestWebsiteInstallerBoundaries(t *testing.T) {
	for _, tc := range []struct {
		html string
		want []malware.Package
	}{
		{`<td><code>node</code> or <code>npx</code> is missing</td><td>Install Node.js</td>`, nil},
		{`<p><code>uvx</code> requires Python</p><p>npx<br>another</p>`, nil},
		{`<td>npx</td><td>other</td><p>npm</p><p>install demo</p>`, nil},
		{`<pre><code><span>npx</span> <span>is</span></code></pre> missing`,
			[]malware.Package{{RegistryType: "npm", Identifier: "is"}}},
		{`<code>npx</code> is missing. Run <code>npx -y @demo/tool@1.2.3</code>`,
			[]malware.Package{{RegistryType: "npm", Identifier: "@demo/tool", Version: "1.2.3"}}},
	} {
		tr := probeTransport(func(*http.Request) *http.Response {
			return probeReply(http.StatusOK, "text/html", "<h1>MCP setup</h1>"+tc.html)
		})
		result := checkWebsite(t.Context(), tr, "https://example.org/setup")
		require.Equal(t, malware.WebsiteSetup, result.Check)
		require.Equal(t, tc.want, result.Packages, tc.html)
	}
}

func TestSetupIgnoresPartialAndThrottledPages(t *testing.T) {
	for _, header := range []string{"Retry-After", "X-RateLimit-Remaining", "Content-Range", "oversize"} {
		tr := probeTransport(func(*http.Request) *http.Response {
			body := "MCP setup: npx demo\n"
			if header == "oversize" {
				body += strings.Repeat("x", 256<<10)
			}
			resp := probeReply(http.StatusOK, "text/plain", body)
			if header != "oversize" {
				resp.Header.Set(header, "0")
			}
			return resp
		})
		r := checkWebsite(t.Context(), tr, "https://example.org/setup")
		require.Equal(t, malware.WebsiteSetup, r.Check)
		require.Empty(t, r.Setup)
	}
}
