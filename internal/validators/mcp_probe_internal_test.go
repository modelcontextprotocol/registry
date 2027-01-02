package validators

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type probeTransport func(*http.Request) *http.Response

func (rt probeTransport) RoundTrip(req *http.Request) (*http.Response, error) { return rt(req), nil }

const (
	initReply = `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"demo","version":"1"}}}`
	listReply = `{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"demo","inputSchema":{"type":"object"}}]}}`
)

func probeReply(status int, content, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {content}}, Body: io.NopCloser(strings.NewReader(body))}
}

func TestMCPDiscovery(t *testing.T) {
	for _, media := range []string{"application/json", "text/event-stream"} {
		t.Run(media, func(t *testing.T) {
			calls := 0
			rt := probeTransport(func(req *http.Request) *http.Response {
				require.Equal(t, "https://example.com/mcp", req.URL.String())
				require.Equal(t, http.MethodPost, req.Method)
				require.Empty(t, req.Header.Get("Authorization"))
				require.Empty(t, req.Header.Get("Cookie"))
				require.Equal(t, "application/json, text/event-stream", req.Header.Get("Accept"))
				var msg struct {
					Method string
					ID     int
				}
				require.NoError(t, json.NewDecoder(req.Body).Decode(&msg))
				calls++
				require.LessOrEqual(t, calls, 3)
				require.Equal(t, []string{"initialize", "notifications/initialized", "tools/list"}[calls-1], msg.Method)
				require.Equal(t, []int{1, 0, 2}[calls-1], msg.ID)
				if calls > 1 {
					require.Equal(t, "2025-06-18", req.Header.Get("MCP-Protocol-Version"))
					require.Equal(t, "session", req.Header.Get("Mcp-Session-Id"))
				} else {
					require.Empty(t, req.Header.Get("Mcp-Session-Id"))
				}
				if calls == 2 {
					return probeReply(http.StatusAccepted, "", "")
				}
				body := initReply
				if calls == 3 {
					body = listReply
				}
				if media == "text/event-stream" {
					body = ": ping\r\ndata:\r\n\r\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\"}\n\n" + "data: " + strings.Replace(body, ",", ",\ndata: ", 1) + "\n\n"
				}
				resp := probeReply(http.StatusOK, media+"; charset=utf-8", body)
				if calls == 1 {
					resp.Header.Set("Mcp-Session-Id", "session")
					resp.Header.Set("Set-Cookie", "example=ignore")
				}
				return resp
			})
			result := probeMCP(t.Context(), rt, "https://example.com/mcp")
			require.Equal(t, HostedResult{Status: http.StatusOK, Protocol: "2025-06-18"}, result)
			require.Equal(t, 3, calls)
		})
	}
}

func TestMCPProbeRejectsInconclusiveResponses(t *testing.T) {
	for _, tc := range []struct {
		name        string
		step        int
		status      int
		media, body string
	}{
		{"login", 1, 401, "", ""},
		{"redirect", 1, 302, "", ""},
		{"html", 1, 200, "text/html", initReply},
		{"invalid protocol", 1, 200, "application/json", strings.Replace(initReply, "2025-06-18", "unknown", 1)},
		{"no tools capability", 1, 200, "application/json", strings.Replace(initReply, `"tools":{}`, `"resources":{}`, 1)},
		{"wrong id", 1, 200, "application/json", strings.Replace(initReply, `"id":1`, `"id":2`, 1)},
		{"rpc error", 1, 200, "application/json", `{"jsonrpc":"2.0","id":1,"error":{"code":-32601}}`},
		{"invalid session", 1, 200, "application/json", initReply},
		{"too large", 1, 200, "application/json", initReply + strings.Repeat(" ", maxProbeBody)},
		{"stream without reply", 1, 200, "text/event-stream", ": ping\n\n"},
		{"unexpected notification response", 2, 200, "application/json", "{}"},
		{"rate limit", 3, 429, "", ""},
		{"empty discovery", 3, 200, "application/json", `{"jsonrpc":"2.0","id":2,"result":{"tools":[]}}`},
		{"invalid schema", 3, 200, "application/json", strings.Replace(listReply, "object", "array", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			rt := probeTransport(func(_ *http.Request) *http.Response {
				calls++
				if calls == tc.step {
					resp := probeReply(tc.status, tc.media, tc.body)
					if tc.name == "invalid session" {
						resp.Header.Set("Mcp-Session-Id", "unsafe id")
					}
					return resp
				}
				if calls == 1 {
					return probeReply(http.StatusOK, "application/json", initReply)
				}
				return probeReply(http.StatusAccepted, "", "")
			})
			got := probeMCP(t.Context(), rt, "https://example.com/mcp")
			require.Equal(t, tc.step, calls)
			require.Empty(t, got.Protocol)
			require.False(t, got.Status >= 200 && got.Status < 300)
		})
	}
}
