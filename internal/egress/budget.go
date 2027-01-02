// Package egress defines the shared budget for optional online publication checks.
package egress

import (
	"context"
	"crypto/sha256"
	"net/http"
	"strings"
	"time"
)

// Probe contains only fingerprints. A new version or server name under the
// same namespace cannot reset its allowance. URL identity is publisher independent.
type Probe struct {
	Namespace, Host, IP, Endpoint [32]byte
	Requests                      int
}

// Website GET and MCP POST perform distinct checks. They share every quota,
// but a reservation for one cannot suppress the other at the same URL.
func NewProbe(namespace, host, ip, path, method string) Probe {
	var requests int
	switch method {
	case http.MethodGet:
		requests = 1
	case http.MethodPost:
		requests = 3
	}
	return Probe{
		Namespace: sha256.Sum256([]byte(strings.ToLower(namespace))),
		Host:      sha256.Sum256([]byte(host)),
		IP:        sha256.Sum256([]byte(ip)),
		Endpoint:  sha256.Sum256([]byte(method + "\x00" + host + "\x00" + path)),
		Requests:  requests,
	}
}

const MaxCooldown = 10 * time.Minute

type Budget interface {
	ReserveProbe(context.Context, Probe) (bool, error)
	CooldownProbe(context.Context, Probe, time.Duration) error
}
