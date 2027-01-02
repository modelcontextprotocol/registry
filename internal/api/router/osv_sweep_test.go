package router_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/malware"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/require"
)

// Replay an exact scoped npm pin with a website, including the independent
// delivery-time advisory lookup. No artifact or publisher code is fetched.
func TestScheduledOSVSweep(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		enforce, throttle, withdraw bool
		applied                     int
	}{
		{"confirmed", true, false, false, 1},
		{"preview", false, false, false, 0},
		{"throttled", true, true, false, 0},
		{"withdrawn before verification", true, false, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var records atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/querybatch":
					data, _ := io.ReadAll(r.Body)
					if !strings.Contains(string(data), "@ironwallet/mcp-server") || !strings.Contains(string(data), "1.3.2") {
						t.Errorf("wrong inquiry %s", data)
					}
					if tc.throttle {
						w.Header().Set("Retry-After", "600")
						w.WriteHeader(http.StatusTooManyRequests)
						return
					}
					_, _ = io.WriteString(w, `{"results":[{"vulns":[{"id":"MAL-2026-22491"}]}]}`)
				case "/v1/vulns/MAL-2026-22491":
					if records.Add(1) > 1 && tc.withdraw {
						_, _ = io.WriteString(w, `{"id":"MAL-2026-22491","withdrawn":"2026-12-30T05:30:00Z"}`)
						return
					}
					_, _ = io.WriteString(w, `{"id":"MAL-2026-22491","affected":[{"package":{"ecosystem":"npm","name":"@ironwallet/mcp-server"},"versions":["1.3.2","1.3.1"]}]}`)
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					w.WriteHeader(http.StatusInternalServerError)
				}
			}))
			defer upstream.Close()
			key := strings.Repeat("x", 32)
			mux, admin := parityWithSigningKey(t, false, key, upstream.URL)
			server := httptest.NewServer(mux)
			defer server.Close()
			get := func(path string) string {
				t.Helper()
				r := sendJSON(t, mux, http.MethodGet, "/v0.1/admin/"+path, admin, nil)
				require.Equal(t, 200, r.Code, r.Body.String())
				return r.Body.String()
			}
			entry := apiv0.ServerJSON{Name: "io.ironwallet/mcp-server", Version: "1.3.2", Schema: model.CurrentSchemaURL, WebsiteURL: "https://example.com/ai", Description: "Example listing", Packages: []model.Package{{RegistryType: "npm", Identifier: "@ironwallet/mcp-server", Version: "1.3.2", Transport: model.Transport{Type: model.TransportTypeStdio}}}}
			resp := sendJSON(t, mux, http.MethodPost, "/v0/publish", admin, entry)
			require.Equal(t, 200, resp.Code, resp.Body.String())
			if tc.enforce {
				require.Equal(t, 200, sendJSON(t, mux, http.MethodPost, "/v0.1/admin/automation-policy", admin, map[string]any{"revision": 1, "rule": "malware", "enabled": true, "reason": "local test"}).Code)
			}
			policy := get("automation-policy")
			// Leave an unrelated maintenance finding in the full sweep.
			f := malware.Finding{Reason: malware.ReasonMissingPackage, Server: entry.Name, Version: entry.Version, Status: "active", RegistryType: "npm", Package: "@ironwallet/mcp-server", PackageVersion: "1.3.2"}
			full := malware.Submission{ObservedAt: time.Now().UTC(), CheckedPackages: true, Report: malware.Report{Registry: server.URL, Event: malware.ReportMarker, Complete: true, Versions: 1, Packages: 1, Missing: 1, ToReview: 1, Entries: []malware.Finding{f}}}
			require.NoError(t, full.Send(t.Context(), key))
			before := get("sweep-preview")
			cfg := malware.SweepConfig{RegistryURL: server.URL, OSVOnly: true, CheckPackagesExist: true, CoveragePreview: true, OSV: malware.NewClient(upstream.URL, 3*time.Second, 0), SigningKey: key}
			var out bytes.Buffer
			result, err := malware.ScheduledSweep(t.Context(), cfg, &out)
			if tc.throttle {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, 1, result.Hits)
				require.EqualValues(t, 2, records.Load())
			}
			require.Contains(t, out.String(), malware.OSVReportMarker)
			require.JSONEq(t, before, get("sweep-preview"))
			require.JSONEq(t, policy, get("automation-policy"))
			var runs []database.SweepPreview
			require.NoError(t, json.Unmarshal([]byte(get("automation-runs?limit=2")), &runs))
			require.Len(t, runs, 2)
			require.True(t, runs[0].OSVOnly)
			require.False(t, runs[1].OSVOnly)
			v := runs[0].Verification
			require.NotNil(t, v)
			require.Equal(t, tc.applied, v.Applied, "%+v", v)
			if tc.throttle {
				require.False(t, runs[0].CoverageComplete)
				require.NotEmpty(t, runs[0].Safety.Blocked["osv"])
				require.Empty(t, v.Decisions)
			} else {
				require.Len(t, v.Decisions, 1)
				require.Empty(t, v.Paused)
			}
			want := 200
			if tc.applied > 0 {
				want = 404
				require.Positive(t, v.Decisions[0].ActionID)
				require.Equal(t, "malware", v.Decisions[0].Rule)
			}
			require.Equal(t, want, sendJSON(t, mux, http.MethodGet, "/v0.1/servers/io.ironwallet%2Fmcp-server/versions/1.3.2", admin, nil).Code)
			require.Contains(t, get("sweep-findings"), malware.ReasonMissingPackage)
		})
	}
}
