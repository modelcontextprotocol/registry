package v0

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/modelcontextprotocol/registry/internal/malware"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/require"
)

// Reproduce the inventory and contention of sweep 43 without contacting
// providers. Stream pages rather than retaining 407,521 server documents.
// The six targets start in the recent cohort, with no cached hints. Other
// packages reuse fixture pins so the load falls on sampling and verification.
const replayVersions = 407521

func productionReplayPages(targets []*apiv0.ServerResponse) http.HandlerFunc {
	// Subtract packages in the six real fixtures. The two transports for
	// Obsidian's npm pin share a single coverage observation.
	const (
		imageEnd  = 18922 - 7
		bundleEnd = imageEnd + 26931
		npmEnd    = bundleEnd + 116251 - 2
		pypiEnd   = npmEnd + 46184 - 1 - 117
	)
	now := time.Now().UTC()
	old, recent := now.Add(-30*24*time.Hour), now.Add(-18*time.Hour)
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte("ok")))
	return func(w http.ResponseWriter, r *http.Request) {
		start, _ := strconv.Atoi(r.URL.Query().Get("cursor"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		end := min(start+limit, replayVersions)
		rows := make([]*apiv0.ServerResponse, 0, end-start)
		for index := start; index < end; index++ {
			if index < len(targets) {
				rows = append(rows, targets[index])
				continue
			}
			n := index - len(targets)
			version := fmt.Sprintf("1.0.%d", n)
			s := apiv0.ServerJSON{Name: "org.example/fixture", Version: version}
			updated := old
			switch {
			case n < imageEnd:
				s.Packages = []model.Package{{RegistryType: "oci", Identifier: "docker.io/fixture/bulk:" + version}}
			case n < bundleEnd:
				tag := version
				if n < imageEnd+1242 {
					tag = "missing"
					updated = recent
				}
				s.Packages = []model.Package{{RegistryType: "mcpb", Identifier: "https://gitlab.com/fixture/bulk/-/releases/" + tag + "/downloads/app.mcpb", FileSHA256: hash}}
			case n < npmEnd:
				pin := "1.0.2"
				if n < bundleEnd+117 {
					pin = version
					s.Packages = []model.Package{{RegistryType: "pypi", Identifier: replayPython, Version: "0.10.0"}}
				}
				s.Packages = append(s.Packages, model.Package{RegistryType: "npm", Identifier: "@neverinfamous/postgres-mcp", Version: pin})
			case n < pypiEnd:
				s.Packages = []model.Package{{RegistryType: "pypi", Identifier: replayPython, Version: "0.10.0"}}
			}
			rows = append(rows, &apiv0.ServerResponse{Server: s, Meta: apiv0.ResponseMeta{Official: &apiv0.RegistryExtensions{Status: model.StatusActive, UpdatedAt: updated}}})
		}
		next := ""
		if end < replayVersions {
			next = strconv.Itoa(end)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"servers": rows, "metadata": map[string]string{"nextCursor": next}})
	}
}

func checkReplayScale(t *testing.T, s malware.Submission) {
	t.Helper()
	require.Equal(t, replayVersions, s.Versions)
	require.Zero(t, s.Coverage.Omitted)
	require.False(t, s.Coverage.DigestsOmitted)
	for kind, want := range map[string]int{"oci": 18922, "npm": 116251, "mcpb": 26931, "pypi": 46184} {
		row := s.Coverage.Ecosystems[kind]
		t.Logf("%s total=%d sampled=%d awaiting=%d", kind, row.Total, row.Total-row.Skipped, row.Awaiting)
		require.Equal(t, want, row.Total)
	}
	require.Equal(t, 117, s.Coverage.Ecosystems["npm"].Awaiting)
	require.Equal(t, 1242, s.Coverage.Ecosystems["mcpb"].Awaiting)
	require.Equal(t, 6, s.Coverage.Ecosystems["oci"].Awaiting)
}
