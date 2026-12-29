package database

import (
	"testing"
	"time"

	"github.com/modelcontextprotocol/registry/internal/malware"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/require"
)

func imageChecks(at time.Time) *malware.Coverage {
	return &malware.Coverage{ImagesRechecked: true, Ecosystems: map[string]*malware.Counts{"oci": {Total: 100, Verified: 99, Awaiting: 1}},
		Issues: []malware.Observation{{Server: "org.example/worker", Version: "1.0", UpdatedAt: at, RegistryType: "oci", Identifier: "ghcr.io/acme/app:1.0", OnlyOption: true, ImageControl: "ghcr.io/acme/app:2.0", Reason: malware.ReasonMissingRelease, Recommendation: wait}}}
}

func TestImageHoldSafeguards(t *testing.T) {
	for _, condition := range []string{"switch-off", "manual", "limit", "pause", "policy-changed", "stale", "new-latest", "restored", "no-control", "omitted", "partial", "early", "expired", "other-finding", "undo"} {
		t.Run(condition, func(t *testing.T) {
			db := NewTestDB(t).(*PostgreSQL)
			ctx := t.Context()
			rule := RuleImageHold
			if condition == "switch-off" {
				rule = RuleImageRemove
			}
			policy, err := db.SetAutomationRule(ctx, 1, rule, true, "admin", "image test")
			require.NoError(t, err)
			if condition == "pause" {
				_, err = db.SetAutomationRule(ctx, policy.Revision, RulePause, true, "admin", "pause test")
				require.NoError(t, err)
			}
			now := time.Now().UTC().Truncate(time.Microsecond)
			at := now.Add(-48 * time.Hour)
			o := imageChecks(at).Issues[0]
			listing := apiv0.ServerJSON{Name: o.Server, Version: o.Version, Packages: []model.Package{{RegistryType: "oci", Identifier: o.Identifier}}}
			for _, latest := range []bool{false, true} {
				l := listing
				if latest {
					l.Version = "2.0"
				}
				_, err = db.CreateServer(ctx, nil, &l, &apiv0.RegistryExtensions{Status: model.StatusActive, UpdatedAt: at, PublishedAt: at, StatusChangedAt: at, IsLatest: latest})
				require.NoError(t, err)
			}
			previous := now.Add(-8 * time.Hour)
			if age, ok := map[string]time.Duration{"early": time.Hour, "expired": 37 * time.Hour}[condition]; ok {
				previous = now.Add(-age)
			}
			for _, observed := range []time.Time{previous, now} {
				s := malware.Submission{ObservedAt: observed, CheckedPackages: true, Report: malware.Report{Complete: true, Versions: 2, Packages: 1}, Coverage: imageChecks(at)}
				if observed.Equal(previous) {
					switch condition {
					case "no-control":
						s.Coverage.Issues[0].ImageControl = ""
					case "omitted":
						s.Coverage.Omitted = 1
					case "partial":
						s.Complete = false
					}
				}
				require.NoError(t, db.RecordSweep(ctx, s))
			}
			v := &SweepVerification{ObservedAt: now, Policy: SweepPolicy{MaxHolds: 20, MaxEdits: 100},
				CoverageChecks: []CoverageCheck{{Issue: 0, ImageIssues: []int{0}, Recommendation: wouldHold, Reason: "Missing tag"}}}
			switch condition {
			case "manual":
				v.Policy.Manual = []string{RuleImageHold}
			case "limit":
				v.Policy.MaxHolds = 0
			case "policy-changed":
				_, err = db.SetAutomationRule(ctx, policy.Revision, RuleDismiss, true, "admin", "stale policy")
			case "stale":
				listing.Description = "changed"
				_, err = db.UpdateServer(ctx, nil, o.Server, o.Version, &listing)
			case "new-latest":
				err = db.SetLatestVersion(ctx, nil, o.Server, o.Version)
			case "restored":
				_, err = db.pool.Exec(ctx, `INSERT INTO moderation_history(actor,action,target,version,reason) VALUES ('admin','restore',$1,$2,'test')`, o.Server, o.Version)
			case "other-finding":
				p, e := db.LatestSweepPreview(ctx)
				require.NoError(t, e)
				p.Decisions = []SweepDecision{{Evidence: malware.Finding{Server: o.Server, Version: o.Version}}}
				require.Empty(t, p.imageRule(v.CoverageChecks[0]))
				return
			}
			require.NoError(t, err)
			newest := func([]VersionMetadata) string { return "2.0" }
			require.NoError(t, db.SaveSweepVerification(ctx, v, newest))
			if condition == "undo" {
				require.Equal(t, 1, v.Applied)
				tasks, e := recoveryTargets(ctx, db.pool)
				require.NoError(t, e)
				require.Equal(t, []malware.RecoveryTarget{{ActionID: v.CoverageChecks[0].ActionID, Kind: "oci", Images: []string{o.Identifier}}}, tasks)
				require.NoError(t, db.UndoAutomation(ctx, v.CoverageChecks[0].ActionID, "admin", "disputed", newest))
			} else {
				require.Zero(t, v.Applied)
				require.Zero(t, v.CoverageChecks[0].ActionID)
			}
			entry, err := db.GetServerByNameAndVersion(ctx, nil, o.Server, o.Version, false)
			require.NoError(t, err)
			require.Equal(t, listing, entry.Server)
		})
	}
}

func TestImageRemovalBindsAlternativeToListing(t *testing.T) {
	now := time.Now().UTC()
	p := &SweepPreview{ObservedAt: now, Coverage: imageChecks(now)}
	o := &p.Coverage.Issues[0]
	o.OnlyOption = false
	o.Recommendation = "review-alternatives"
	remote := model.Transport{Type: model.TransportTypeStreamableHTTP, URL: "https://tools.example.org/mcp"}
	entry := &apiv0.ServerResponse{Server: apiv0.ServerJSON{Name: o.Server, Version: o.Version, Packages: []model.Package{{RegistryType: "oci", Identifier: o.Identifier}}, Remotes: []model.Transport{remote}}, Meta: apiv0.ResponseMeta{Official: &apiv0.RegistryExtensions{UpdatedAt: now, Status: model.StatusActive}}}
	check := CoverageCheck{ImageIssues: []int{0}, Recommendation: wouldRemove, Rule: RuleImageRemove, HostedProtocols: []string{malware.ProbeProtocol}}
	p.Coverage.ImagesRechecked = false
	require.Empty(t, p.imageRule(check))
	p.Coverage.ImagesRechecked = true
	p.Safety = &malware.SweepSafety{Blocked: map[string]string{"docker": "control failed"}}
	require.Equal(t, RuleImageRemove, p.imageRule(check), "a Docker Hub outage should not affect a GHCR-only decision")
	p.Safety.Blocked["ghcr"] = "control failed"
	require.Empty(t, p.imageRule(check))
	p.Safety = nil
	_, ok := p.imageChange(entry, &check)
	require.False(t, ok)
	p.Hosted = malware.HostedEvidence{malware.HostedKey(o.Server, o.Version, now, 0, remote): {Status: 200, Protocol: malware.ProbeProtocol}}
	changed, ok := p.imageChange(entry, &check)
	require.True(t, ok)
	require.Empty(t, changed.Packages)
	require.Equal(t, entry.Server.Remotes, changed.Remotes)
	entry.Server.Remotes[0].URL += "2"
	_, ok = p.imageChange(entry, &check)
	require.False(t, ok)
	p.Coverage.Issues = append(p.Coverage.Issues, *o)
	require.Empty(t, p.imageRule(check), "do not silently remove part of a group")
}
