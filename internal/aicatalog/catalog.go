// Package aicatalog projects the public remote listing into an experimental
// AI Catalog v0.9 with inline MCP Server Cards.
package aicatalog

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/danielgtaylor/huma/v2/negotiation"

	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
)

const (
	refreshInterval = 15 * time.Minute
	retryInterval   = time.Minute
	maxAge          = time.Hour
	maxSize         = 128 << 20
)

// Source visits the latest active remote listings in stable name order.
type Source func(context.Context, func(apiv0.ServerJSON) error) error

type entry struct {
	Identifier string           `json:"identifier"`
	Type       string           `json:"type"`
	Version    string           `json:"version"`
	Data       apiv0.ServerJSON `json:"data"`
}

func project(server apiv0.ServerJSON) entry {
	// A card's optional repository requires both fields. Some older
	// listings carry an empty object or just a URL.
	repo := server.Repository
	if repo != nil && (repo.URL == "" || repo.Source == "") {
		repo = nil
	}

	// Preserve the source identifier. Namespace ownership does not grant
	// us permission to mint a publisher's urn:air or verify a remote URL.
	return entry{
		Identifier: server.Name,
		Type:       "application/mcp-server-card+json",
		Version:    server.Version,
		Data: apiv0.ServerJSON{
			Schema:      "https://static.modelcontextprotocol.io/schemas/v1/server-card.schema.json",
			Name:        server.Name,
			Version:     server.Version,
			Title:       server.Title,
			Description: server.Description,
			Repository:  repo,
			WebsiteURL:  server.WebsiteURL,
			Icons:       server.Icons,
			Remotes:     server.Remotes,
		},
	}
}

type representation struct {
	body []byte
	etag string
}

func encode(body []byte) representation {
	return representation{body: body, etag: fmt.Sprintf(`"%x"`, sha256.Sum256(body))}
}

type snapshot struct {
	builtAt    time.Time
	entries    int
	generation int64
	plain      representation
	gzipped    representation
}

// Catalog serves immutable snapshots. Requests never access the database.
type Catalog struct {
	current atomic.Pointer[snapshot]
	metrics *metrics
}

// Run refreshes immediately and then periodically until the process shuts down.
func (c *Catalog) Run(ctx context.Context, list Source) {
	c.run(ctx, refreshInterval, func(ctx context.Context) (*snapshot, error) {
		return build(ctx, list)
	})
}

type refreshFunc func(context.Context) (*snapshot, error)

func (c *Catalog) run(ctx context.Context, interval time.Duration, refresh refreshFunc) {
	for ctx.Err() == nil {
		delay := interval
		start := time.Now()
		attempt, cancel := context.WithTimeout(ctx, time.Minute)
		s, err := refresh(attempt)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if c.metrics != nil {
			c.metrics.observe(time.Since(start), err)
		}
		if err != nil {
			slog.WarnContext(ctx, "AI Catalog refresh failed", "error", err)
			delay = min(retryInterval, interval)
			if interval < retryInterval && c.current.Load() == nil {
				delay = 5 * time.Second
			}
		} else if s != c.current.Load() {
			c.current.Store(s)
			slog.InfoContext(ctx, "AI Catalog refreshed", "entries", s.entries, "generation", s.generation, "bytes", len(s.plain.body), "gzip_bytes", len(s.gzipped.body), "duration", time.Since(start))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

func build(ctx context.Context, list Source) (*snapshot, error) {
	// Encode one card at a time so each replica only needs the snapshot
	// bytes, not a second copy of the complete registry as Go objects.
	var buf bytes.Buffer
	buf.WriteString(`{"specVersion":"0.9","entries":[`)
	count := 0
	err := list(ctx, func(server apiv0.ServerJSON) error {
		card, err := json.Marshal(project(server))
		if err != nil {
			return err
		}
		if count > 0 {
			buf.WriteByte(',')
		}
		// Abort the refresh instead of publishing a partial document or
		// growing the buffer without bound on a 1 GiB registry pod.
		if buf.Len()+len(card)+2 > maxSize {
			return fmt.Errorf("AI Catalog exceeds 128 MiB at entry %d", count+1)
		}
		buf.Write(card)
		count++
		return nil
	})
	if err != nil {
		return nil, err
	}
	buf.WriteString(`]}`)
	body := buf.Bytes()
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if _, err := writer.Write(body); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return &snapshot{builtAt: time.Now(), entries: count, plain: encode(body), gzipped: encode(compressed.Bytes())}, nil
}

// Available reports whether a recent complete snapshot has been installed.
func (c *Catalog) Available() bool {
	s := c.current.Load()
	return s != nil && time.Since(s.builtAt) < maxAge
}

func (c *Catalog) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s := c.current.Load()
	// Bound how long a failed refresh can keep removed servers discoverable.
	if s == nil || time.Since(s.builtAt) >= maxAge {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Retry-After", "60")
		http.Error(w, "AI Catalog unavailable", http.StatusServiceUnavailable)
		return
	}
	rep := s.plain
	accept := strings.ToLower(strings.Join(r.Header.Values("Accept-Encoding"), ","))
	if negotiation.SelectQValue(accept, []string{"identity", "gzip"}) == "gzip" {
		rep = s.gzipped
		w.Header().Set("Content-Encoding", "gzip")
	}
	w.Header().Add("Vary", "Accept-Encoding")
	w.Header().Set("Content-Type", "application/ai-catalog+json")
	w.Header().Set("Cache-Control", "public, max-age=60, must-revalidate")
	w.Header().Set("ETag", rep.etag)
	http.ServeContent(w, r, "ai-catalog.json", time.Time{}, bytes.NewReader(rep.body))
}
