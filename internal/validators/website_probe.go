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
func ProbeWebsite(ctx context.Context, raw string) (malware.WebsiteCheck, int) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	tr := hostedTransport(ctx, raw, net.DefaultResolver.LookupNetIP, (&net.Dialer{}).DialContext)
	if tr == nil {
		return malware.WebsiteUnchecked, 0
	}
	defer tr.CloseIdleConnections()
	return checkWebsite(ctx, tr, raw)
}

func checkWebsite(ctx context.Context, tr http.RoundTripper, raw string) (malware.WebsiteCheck, int) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return malware.WebsiteUnchecked, 0
	}
	req.Header.Set("Accept", "text/html, text/plain, text/markdown")
	resp, err := tr.RoundTrip(req)
	if err != nil {
		return malware.WebsiteUnavailable, 0
	}
	defer resp.Body.Close()
	status := resp.StatusCode
	if status == http.StatusUnauthorized {
		return malware.WebsiteAuth, status
	}
	if status != http.StatusOK {
		return malware.WebsiteUnavailable, status
	}
	const maxPage = 256 << 10
	reader := io.LimitReader(resp.Body, maxPage)
	media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	var text string
	switch media {
	case "text/html":
		text, err = pageText(reader)
		if err != nil {
			return malware.WebsiteUnavailable, status
		}
	case "text/plain", "text/markdown":
		body, err := io.ReadAll(reader)
		if err != nil {
			return malware.WebsiteUnavailable, status
		}
		text = string(body)
	default:
		return malware.WebsiteUnavailable, status
	}
	if mcpMention.MatchString(text) && setupHint.MatchString(text) {
		return malware.WebsiteSetup, status
	}
	return malware.WebsiteNoHints, status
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
		switch z.Next() {
		case html.ErrorToken:
			if !errors.Is(z.Err(), io.EOF) {
				return "", z.Err()
			}
			return b.String(), nil
		case html.SelfClosingTagToken, html.CommentToken, html.DoctypeToken:
			continue
		case html.StartTagToken:
			tag, _ := z.TagName()
			switch string(tag) {
			case "script", "style":
				skip = true
			}
		case html.EndTagToken:
			skip = false
		case html.TextToken:
			if !skip {
				b.Write(z.Text())
				b.WriteByte(' ')
			}
		}
	}
}
