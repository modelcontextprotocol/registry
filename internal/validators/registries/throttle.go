package registries

import (
	"net/http"
	"strings"
)

// QuotaExhausted checks standard and provider-specific quota headers.
func QuotaExhausted(h http.Header) bool {
	for _, key := range []string{"RateLimit-Remaining", "X-RateLimit-Remaining"} {
		value, _, _ := strings.Cut(h.Get(key), ";")
		if strings.TrimSpace(value) == "0" {
			return true
		}
	}
	return false
}

// Throttled also recognizes errors masked as a missing or forbidden resource.
func Throttled(resp *http.Response) bool {
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		return true
	case http.StatusForbidden, http.StatusNotFound, http.StatusGone:
		return QuotaExhausted(resp.Header) || resp.Header.Get("Retry-After") != ""
	case http.StatusServiceUnavailable:
		return resp.Header.Get("Retry-After") != ""
	}
	return false
}
