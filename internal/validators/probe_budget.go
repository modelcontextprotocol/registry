package validators

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/modelcontextprotocol/registry/internal/egress"
	"github.com/modelcontextprotocol/registry/internal/malware"
	"github.com/modelcontextprotocol/registry/internal/validators/registries"
)

var errProbeDeferred = errors.New("optional request deferred")

type publicationAccess struct {
	namespace string
	budget    egress.Budget
}

func (a publicationAccess) website(ctx context.Context, raw string) malware.WebsiteResult {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	tr := a.open(ctx, raw, http.MethodGet)
	if tr == nil {
		return malware.WebsiteResult{Check: malware.WebsiteUnchecked}
	}
	defer tr.CloseIdleConnections()
	return checkWebsite(ctx, tr, raw)
}

func (a publicationAccess) hosted(ctx context.Context, raw string) HostedResult {
	tr := a.open(ctx, raw, http.MethodPost)
	if tr == nil {
		return HostedResult{}
	}
	defer tr.CloseIdleConnections()
	return probeMCP(ctx, tr, raw)
}

func (a publicationAccess) open(ctx context.Context, raw, method string) *publicationTransport {
	if a.budget == nil || a.namespace == "" || ctx.Err() != nil {
		return nil
	}
	tr := hostedTransport(ctx, raw, net.DefaultResolver.LookupNetIP, (&net.Dialer{}).DialContext)
	if tr == nil {
		return nil
	}
	return a.reserve(ctx, raw, method, tr)
}

// Charge the maximum number of requests up front. Bind the IP quota to the
// very address the transport will dial, without another DNS lookup.
func (a publicationAccess) reserve(ctx context.Context, raw, method string, tr *pinnedTransport) *publicationTransport {
	u, err := url.Parse(raw)
	if err != nil || a.budget == nil || a.namespace == "" {
		return nil
	}
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	p := egress.NewProbe(a.namespace, tr.host, tr.ip, path, method)
	bounded, cancel := context.WithTimeout(ctx, 75*time.Millisecond)
	defer cancel()
	ok, err := a.budget.ReserveProbe(bounded, p)
	if err != nil || !ok || bounded.Err() != nil {
		slog.InfoContext(ctx, "publication probe deferred", "budget_error", err != nil)
		return nil
	}
	return &publicationTransport{pinnedTransport: tr, budget: a.budget, probe: p, remaining: p.Requests, raw: raw, method: method}
}

type publicationTransport struct {
	*pinnedTransport
	budget      egress.Budget
	probe       egress.Probe
	remaining   int
	raw, method string
}

func (t *publicationTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.remaining <= 0 || req.Method != t.method || req.URL.String() != t.raw {
		return nil, errProbeDeferred
	}
	t.remaining--
	resp, err := t.pinnedTransport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if delay := probeCooldown(resp); delay > 0 {
		t.remaining = 0
		resp.Body.Close()
		// The publish deadline may expire immediately after receiving a throttle.
		// Keep this write bounded and independent of the listing transaction.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(req.Context()), 100*time.Millisecond)
		defer cancel()
		if err := t.budget.CooldownProbe(ctx, t.probe, delay); err != nil {
			slog.WarnContext(ctx, "publication probe cooldown unavailable")
		}
		return nil, errProbeDeferred
	}
	return resp, nil
}

// Treat even a successful response with Retry-After as inconclusive. Bound
// server-supplied delays so a tenant cannot silence a shared host indefinitely.
func probeCooldown(resp *http.Response) time.Duration {
	hint := resp.Header.Get("Retry-After")
	if hint == "" && !registries.Throttled(resp) && resp.StatusCode < 500 {
		return 0
	}
	delay := time.Minute
	if secs, err := strconv.ParseUint(hint, 10, 32); err == nil {
		delay = max(delay, time.Duration(secs)*time.Second)
	} else if date, err := http.ParseTime(hint); err == nil {
		delay = max(delay, time.Until(date))
	}
	return min(delay, egress.MaxCooldown)
}
