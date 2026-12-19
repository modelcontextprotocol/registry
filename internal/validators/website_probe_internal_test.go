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
		{404, "text/html", "MCP setup", malware.WebsiteUnavailable},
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
		got, status := checkWebsite(t.Context(), tr, raw)
		require.Equal(t, tc.want, got)
		require.Equal(t, tc.status, status)
		require.Equal(t, 1, calls)
	}
	for _, raw := range []string{"http://example.org", "https://127.0.0.1/", "https://example.org/?token=test", "https://user@example.com", "https://metadata.google.internal"} {
		got, status := ProbeWebsite(t.Context(), raw)
		require.Equal(t, malware.WebsiteUnchecked, got)
		require.Zero(t, status)
	}
}
