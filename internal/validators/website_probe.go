package validators

import (
	"context"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/modelcontextprotocol/registry/internal/malware"
	"golang.org/x/net/html"
)

// ProbeWebsite uses the same pinned public HTTPS transport as MCP discovery.
// RoundTrip sends a single anonymous GET, with no redirects or linked requests.
func (s *SweepProbes) ProbeWebsite(ctx context.Context, raw string) malware.WebsiteResult {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	tr := hostedTransport(ctx, raw, net.DefaultResolver.LookupNetIP, (&net.Dialer{}).DialContext)
	if tr == nil {
		return malware.WebsiteResult{Check: malware.WebsiteUnchecked, Status: 0}
	}
	defer tr.CloseIdleConnections()
	return checkWebsite(ctx, s.guard(tr), raw)
}

func checkWebsite(ctx context.Context, tr http.RoundTripper, raw string) malware.WebsiteResult {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return malware.WebsiteResult{Check: malware.WebsiteUnchecked, Status: 0}
	}
	req.Header.Set("Accept", "text/html, text/plain, text/markdown")
	resp, err := tr.RoundTrip(req)
	if err != nil {
		return malware.WebsiteResult{Check: malware.WebsiteUnavailable, Status: 0}
	}
	defer resp.Body.Close()
	status := resp.StatusCode
	if malware.UnambiguousNotFound(resp) {
		return malware.WebsiteResult{Check: malware.WebsiteNotFound, Status: status}
	}
	if status == http.StatusUnauthorized {
		return malware.WebsiteResult{Check: malware.WebsiteAuth, Status: status}
	}
	if status != http.StatusOK {
		return malware.WebsiteResult{Check: malware.WebsiteUnavailable, Status: status}
	}
	const maxPage = 256 << 10
	reader := &io.LimitedReader{R: resp.Body, N: maxPage + 1}
	media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	var text string
	switch media {
	case "text/html":
		text, err = pageText(reader)
		if err != nil {
			return malware.WebsiteResult{Check: malware.WebsiteUnavailable, Status: status}
		}
	case "text/plain", "text/markdown":
		body, err := io.ReadAll(reader)
		if err != nil {
			return malware.WebsiteResult{Check: malware.WebsiteUnavailable, Status: status}
		}
		text = string(body)
	default:
		return malware.WebsiteResult{Check: malware.WebsiteUnavailable, Status: status}
	}
	result := malware.WebsiteResult{Check: malware.WebsiteNoHints, Status: status, Packages: malware.WebsitePackages(text)}
	if mcpMention.MatchString(text) && setupHint.MatchString(text) {
		result.Check = malware.WebsiteSetup
		if reader.N > 0 && malware.UsableSetupResponse(resp) {
			result.Setup = malware.ParseSetup(text)
		}
	}
	return result
}

var (
	mcpMention = regexp.MustCompile(`(?i)\bmcp\b|model context protocol|\bmcpServers\b`)
	setupHint  = regexp.MustCompile(`(?i)\b(?:npx|uvx|install|setup|configure|connect|endpoint|command)\b|https://[^\s]+/mcp\b`)
)

func pageText(reader io.Reader) (string, error) {
	z := html.NewTokenizer(reader)
	var b strings.Builder
	skip := false
	for {
		switch token := z.Next(); token {
		case html.ErrorToken:
			if !errors.Is(z.Err(), io.EOF) {
				return "", z.Err()
			}
			return b.String(), nil
		case html.CommentToken, html.DoctypeToken:
			continue
		case html.StartTagToken, html.EndTagToken, html.SelfClosingTagToken:
			tag, _ := z.TagName()
			switch string(tag) {
			case "script", "style":
				skip = token == html.StartTagToken
			case "code", "pre", "kbd", "samp", "br", "p", "div", "li", "td", "th", "h1", "h2", "h3", "h4", "h5", "h6":
				// Keep examples separate from adjacent prose and table cells.
				// Inline highlighting spans can still form a single command.
				b.WriteByte('\n')
			}
		case html.TextToken:
			if !skip {
				b.Write(z.Text())
				b.WriteByte(' ')
			}
		}
	}
}
