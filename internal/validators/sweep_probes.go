package validators

import (
	"net/http"
)

// SweepProbes belongs to one serial comprehensive job. Keep its quota
// independent so a publisher cannot consume the sweep's verification budget.
// Count actual HTTP requests, including all MCP steps, across the three phases.
type SweepProbes struct {
	used map[string]int
}

const sweepDestinationRequests = 64

type sweepTransport struct {
	sweep    *SweepProbes
	host, ip string
	next     http.RoundTripper
}

func (s *SweepProbes) guard(tr *pinnedTransport) *sweepTransport {
	return &sweepTransport{s, tr.host, tr.ip, tr}
}

func (tr *sweepTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if tr.sweep.used == nil {
		tr.sweep.used = make(map[string]int)
	}
	used := tr.sweep.used
	if used[tr.host] >= sweepDestinationRequests || used[tr.ip] >= sweepDestinationRequests {
		return nil, errProbeDeferred
	}
	used[tr.host]++
	used[tr.ip]++
	resp, err := tr.next.RoundTrip(req)
	if err == nil && probeCooldown(resp) > 0 {
		used[tr.host], used[tr.ip] = sweepDestinationRequests, sweepDestinationRequests
		// Preserve explicit throttling for the outer per-host scheduler, but
		// never turn a masked throttle into a positive or negative observation.
		if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
			resp.Body.Close()
			return nil, errProbeDeferred
		}
	}
	return resp, err
}
