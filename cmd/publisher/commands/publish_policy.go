package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"strings"
	"time"

	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

func publishClient() *http.Client {
	return &http.Client{Timeout: 60 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

var retrySchedule = [...]time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second, 60 * time.Second, 90 * time.Second}

func retryDelay(p apiv0.PublishFailure, attempt int) time.Duration {
	if !p.Retryable || p.Code != apiv0.PackageVersionNotFound ||
		p.RetryAfterSeconds < 0 || p.RetryAfterSeconds > 300 {
		return 0
	}
	// The timeout controls the retry window. Keep the final backoff for longer windows.
	delay := max(retrySchedule[min(attempt, len(retrySchedule)-1)], time.Duration(p.RetryAfterSeconds)*time.Second)
	return delay + rand.N(delay/20) //nolint:gosec // Scheduling jitter only.
}

// The authenticated POST must first establish that this version exists.
// Confirm the public record without forwarding credentials or following redirects.
func checkExisting(ctx context.Context, registry string, server apiv0.ServerJSON, submitted []byte) error {
	endpoint := strings.TrimRight(registry, "/") + "/v0/servers/" + url.PathEscape(server.Name) + "/versions/" + url.PathEscape(server.Version)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	resp, err := publishClient().Do(req)
	if err != nil {
		return fmt.Errorf("could not check existing version: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("could not confirm existing version (HTTP %d)", resp.StatusCode)
	}
	var stored struct {
		Server json.RawMessage    `json:"server"`
		Meta   apiv0.ResponseMeta `json:"_meta"`
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if json.Unmarshal(data, &stored) != nil || stored.Meta.Official == nil || stored.Meta.Official.Status != model.StatusActive {
		return fmt.Errorf("could not confirm an active version")
	}
	if !sameJSON(submitted, stored.Server) {
		return fmt.Errorf("version already exists with different content. Publish a new version")
	}
	_, _ = fmt.Fprintln(os.Stdout, "Already published with identical content. Skipping.")
	return nil
}

// Preserve numbers and unknown fields. Comparing only the typed struct can
// silently discard a new field or round a publisher's metadata.
func sameJSON(left, right []byte) bool {
	var a, b any
	l, r := json.NewDecoder(bytes.NewReader(left)), json.NewDecoder(bytes.NewReader(right))
	l.UseNumber()
	r.UseNumber()
	return l.Decode(&a) == nil && r.Decode(&b) == nil && reflect.DeepEqual(a, b)
}
