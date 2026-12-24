package v0

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/malware"
	"github.com/modelcontextprotocol/registry/internal/service"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/require"
)

type npmFixture int

func (status npmFixture) RoundTrip(req *http.Request) (*http.Response, error) {
	code, body := http.StatusBadRequest, "{}"
	switch req.URL.Path {
	case "/@org/demo":
		code, body = http.StatusOK, `{"name":"@org/demo","versions":{"2.0.0":{"version":"2.0.0","dist":{"tarball":"https://example.org/a"}}}}`
	case "/@org/demo/1.0.0":
		code = int(status)
	}
	return &http.Response{Request: req, StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// Exercise both signed-sweep stages, including the live npm recheck, the
// database transaction, repeat delivery, audit and undo. No external traffic.
func TestConfirmedMissingReleaseLifecycle(t *testing.T) {
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	for _, tc := range []struct {
		name    string
		enabled bool
		status  int
		want    string
		applied int
	}{
		{"preview", false, 404, previewHold, 0},
		{"restored", true, 200, previewReview, 0},
		{"throttled", true, 429, previewReview, 0},
		{"hold", true, 404, previewHold, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			http.DefaultTransport = npmFixture(tc.status)
			ctx := t.Context()
			db := database.NewTestDB(t).(*database.PostgreSQL)
			cfg := &config.Config{SweepMaxHolds: 20, SweepMaxEdits: 100}
			registry := service.NewRegistryService(db, cfg)
			if tc.enabled {
				_, err := db.SetAutomationRule(ctx, 1, database.RuleBroken, true, "operator", "test")
				require.NoError(t, err)
			}
			now := time.Now().UTC().Truncate(time.Microsecond)
			updated := now.Add(-24 * time.Hour)
			pkg := model.Package{RegistryType: "npm", Identifier: "@org/demo", Version: "1.0.0"}
			listing := apiv0.ServerJSON{Name: "org.example/demo", Version: "3.0.0", Packages: []model.Package{pkg}}
			_, err := db.CreateServer(ctx, nil, &listing, &apiv0.RegistryExtensions{Status: model.StatusActive, IsLatest: true, UpdatedAt: updated, PublishedAt: updated, StatusChangedAt: updated})
			require.NoError(t, err)
			deliver := func(at time.Time) *database.SweepPreview {
				t.Helper()
				counts := map[string]*malware.Counts{"npm": {Total: 1, Awaiting: 1, OSVChecked: 1}, "pypi": {}, "cargo": {}, "nuget": {}, "oci": {}, "mcpb": {}}
				observation := malware.Observation{
					Server: listing.Name, Version: listing.Version, UpdatedAt: updated, OnlyOption: true,
					RegistryType: "npm", Identifier: pkg.Identifier, Pin: pkg.Version,
					Reason: malware.ReasonMissingRelease, Recommendation: previewWait,
				}
				s := malware.Submission{
					ObservedAt: at, CheckedPackages: true,
					Report:   malware.Report{Event: malware.ReportMarker, Complete: true, Versions: 1, Packages: 1},
					Coverage: &malware.Coverage{Ecosystems: counts, Issues: []malware.Observation{observation}},
				}
				require.True(t, s.Valid(at))
				require.NoError(t, db.RecordSweep(ctx, s))
				if at.Equal(now) {
					require.NoError(t, verifySweep(ctx, db, registry, cfg, at))
				}
				plan, err := db.LatestSweepPreview(ctx)
				require.NoError(t, err)
				return plan
			}
			require.Empty(t, deliver(now.Add(-8*time.Hour)).Decisions)
			plan := deliver(now)
			require.Len(t, plan.Decisions, 1)
			require.True(t, plan.Decisions[0].Observed)
			require.Equal(t, malware.ReasonMissingRelease, plan.Decisions[0].Evidence.Reason)
			v := plan.Verification
			require.Empty(t, v.Paused)
			require.Equal(t, tc.want, v.Decisions[0].Recommendation)
			require.Equal(t, tc.applied, v.Applied)
			require.Equal(t, v.RunID, deliver(now).Verification.RunID)
			_, err = registry.GetServerByNameAndVersion(ctx, listing.Name, listing.Version, false)
			if tc.applied == 0 {
				require.NoError(t, err)
				require.Zero(t, v.Decisions[0].ActionID)
				return
			}
			require.ErrorIs(t, err, database.ErrNotFound)
			require.Equal(t, database.RuleBroken, v.Decisions[0].Rule)
			require.Positive(t, v.Decisions[0].ActionID)
			history, err := db.ModerationHistory(ctx, 0, plan.Decisions[0].ID, 10)
			require.NoError(t, err)
			require.Len(t, history, 1)
			require.Equal(t, "registry:signed-sweep", history[0].Actor)
			require.NoError(t, db.UndoAutomation(ctx, v.Decisions[0].ActionID, "operator", "test restore", service.LatestVersion))
			restored, err := registry.GetServerByNameAndVersion(ctx, listing.Name, listing.Version, false)
			require.NoError(t, err)
			require.Equal(t, listing, restored.Server)
		})
	}
}
