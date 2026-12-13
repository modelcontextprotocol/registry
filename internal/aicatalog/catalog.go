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
	builtAt time.Time
	plain   representation
	gzipped representation
}

// Catalog serves immutable snapshots. Requests never access the database.
type Catalog struct {
	current atomic.Pointer[snapshot]
}

// Run refreshes immediately and then periodically until the process shuts down.
func (c *Catalog) Run(ctx context.Context, list Source) {
	for ctx.Err() == nil {
		delay := refreshInterval
		if err := c.refresh(ctx, list); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "AI Catalog refresh failed", "error", err)
			delay = retryInterval
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

func (c *Catalog) refresh(ctx context.Context, list Source) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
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
		if buf.Len()+len(card)+2 > 128<<20 {
			return fmt.Errorf("AI Catalog exceeds 128 MiB at entry %d", count+1)
		}
		buf.Write(card)
		count++
		return nil
	})
	if err != nil {
		return err
	}
	buf.WriteString(`]}`)
	body := buf.Bytes()
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if _, err := writer.Write(body); err != nil {
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	c.current.Store(&snapshot{builtAt: time.Now(), plain: encode(body), gzipped: encode(compressed.Bytes())})
	slog.InfoContext(ctx, "AI Catalog refreshed", "entries", count, "bytes", len(body), "gzip_bytes", compressed.Len())
	return nil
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
