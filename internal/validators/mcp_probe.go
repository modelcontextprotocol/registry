package validators

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/registry/internal/malware"
)

const maxProbeBody = 1 << 20

type mcpProbe struct {
	oauthMetadata               string
	transport                   http.RoundTripper
	endpoint, protocol, session string
}

func probeMCP(ctx context.Context, transport http.RoundTripper, endpoint string) HostedResult {
	p := mcpProbe{transport: transport, endpoint: endpoint}
	var init struct {
		ProtocolVersion string
		ServerInfo      struct{ Name, Version string }
		Capabilities    struct{ Tools map[string]json.RawMessage }
	}
	const initialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"` + malware.ProbeProtocol + `","capabilities":{},"clientInfo":{"name":"mcp-registry","version":"1"}}}`
	if code := p.send(ctx, initialize, 1, &init); code != http.StatusOK {
		return HostedResult{Status: code, OAuthMetadata: p.oauthMetadata}
	}
	result := HostedResult{Status: http.StatusOK, Protocol: init.ProtocolVersion}
	if !result.Verified() {
		return HostedResult{}
	}
	p.protocol = init.ProtocolVersion
	if init.ServerInfo.Name == "" || init.ServerInfo.Version == "" || init.Capabilities.Tools == nil {
		return HostedResult{}
	}
	const ready = `{"jsonrpc":"2.0","method":"notifications/initialized"}`
	if code := p.send(ctx, ready, 0, nil); code != http.StatusAccepted {
		return HostedResult{Status: code}
	}
	var list struct {
		Tools []struct {
			Name        string
			InputSchema struct{ Type string }
		}
	}
	const discover = `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`
	if code := p.send(ctx, discover, 2, &list); code != http.StatusOK {
		return HostedResult{Status: code}
	}
	if len(list.Tools) == 0 {
		return HostedResult{}
	}
	for _, tool := range list.Tools {
		if strings.TrimSpace(tool.Name) == "" || tool.InputSchema.Type != "object" {
			return HostedResult{}
		}
	}
	return result
}

// Return zero for ambiguous responses, including an unexpected HTTP success.
// A non-2xx status is useful evidence but can never permit an edit.
func (p *mcpProbe) send(ctx context.Context, payload string, id int, result any) int {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint, strings.NewReader(payload))
	if err != nil {
		return 0
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	if p.protocol != "" {
		req.Header.Set("MCP-Protocol-Version", p.protocol)
	}
	if p.session != "" {
		req.Header.Set("Mcp-Session-Id", p.session)
	}
	resp, err := p.transport.RoundTrip(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	p.recordChallenge(id, resp)
	if (resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone) && !malware.UnambiguousNotFound(resp) {
		return 0
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode
	}
	if id == 0 {
		if resp.StatusCode != http.StatusAccepted {
			return 0
		}
		if b, err := io.ReadAll(io.LimitReader(resp.Body, 1)); err != nil || len(b) > 0 {
			return 0
		}
		return http.StatusAccepted
	}
	if resp.StatusCode != http.StatusOK {
		return 0
	}
	if id == 1 && resp.Header.Values("Mcp-Session-Id") != nil {
		p.session = resp.Header.Get("Mcp-Session-Id")
		if len(resp.Header.Values("Mcp-Session-Id")) != 1 || !validSessionID(p.session) {
			return 0
		}
	}
	if !probeResponse(resp, id, result) {
		return 0
	}
	return http.StatusOK
}

func validSessionID(id string) bool {
	if len(id) == 0 || len(id) > 2048 {
		return false
	}
	for _, c := range id {
		if c < 0x21 || c > 0x7e {
			return false
		}
	}
	return true
}

type probeEnvelope struct {
	JSONRPC       string
	ID            *int
	Method        string
	Result, Error json.RawMessage
}

func (msg probeEnvelope) decode(id int, result any) bool {
	return msg.JSONRPC == "2.0" && msg.ID != nil && *msg.ID == id && msg.Method == "" && msg.Error == nil && json.Unmarshal(msg.Result, result) == nil
}

func probeResponse(resp *http.Response, id int, result any) bool {
	content, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		return false
	}
	body := &io.LimitedReader{R: resp.Body, N: maxProbeBody + 1}
	switch content {
	case "application/json":
		data, err := io.ReadAll(body)
		var msg probeEnvelope
		return err == nil && body.N > 0 && json.Unmarshal(data, &msg) == nil && msg.decode(id, result)
	case "text/event-stream":
		return probeEvents(body, id, result)
	default:
		return false
	}
}

// Read only through the matching response. A stream can remain open after
// the reply, and may contain priming events, comments or notifications.
func probeEvents(body *io.LimitedReader, id int, result any) bool {
	r := bufio.NewReader(body)
	var data bytes.Buffer
	for {
		line, err := r.ReadString('\n')
		if err != nil || body.N == 0 {
			return false
		}
		line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		if value, ok := strings.CutPrefix(line, "data:"); ok {
			data.WriteString(strings.TrimPrefix(value, " "))
			data.WriteByte('\n')
		}
		if line != "" {
			continue
		}
		payload := bytes.TrimSpace(data.Bytes())
		if len(payload) == 0 {
			data.Reset()
			continue
		}
		var msg probeEnvelope
		if json.Unmarshal(payload, &msg) != nil {
			return false
		}
		if msg.ID == nil && msg.JSONRPC == "2.0" && strings.HasPrefix(msg.Method, "notifications/") && msg.Error == nil && msg.Result == nil {
			data.Reset()
			continue
		}
		return msg.decode(id, result)
	}
}
