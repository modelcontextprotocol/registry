package v0_test

import (
	"strings"
	"testing"

	v0 "github.com/modelcontextprotocol/registry/internal/api/handlers/v0"
	"github.com/stretchr/testify/require"
)

func TestUIHTML_SearchPrecedesRecentlyUpdated(t *testing.T) {
	html := v0.GetUIHTML()

	searchPos := strings.Index(html, `id="search"`)
	latestOnlyPos := strings.Index(html, `id="latest-only"`)
	recentPos := strings.Index(html, `id="recently-updated"`)

	require.NotEqual(t, -1, searchPos, "id=\"search\" must be present in UI HTML")
	require.NotEqual(t, -1, latestOnlyPos, "id=\"latest-only\" must be present in UI HTML")
	require.NotEqual(t, -1, recentPos, "id=\"recently-updated\" must be present in UI HTML")
	require.Less(t, searchPos, recentPos, "search control must appear before recently-updated section")
	require.Less(t, latestOnlyPos, recentPos, "filter control must appear before recently-updated section")
}

func TestUIHTML_RecentlyUpdatedIsCollapsibleAndHiddenDuringSearch(t *testing.T) {
	html := v0.GetUIHTML()

	require.Contains(t, html, `id="recent-toggle"`, "recently updated section must have a show all/less toggle")
	require.Contains(t, html, "RECENT_PREVIEW_COUNT", "recently updated section must be capped to a preview count")
	require.Contains(t, html, "function updateRecentlyUpdatedVisibility(", "recently updated visibility must depend on search state")
}

func TestUIHTML_PackageDetails(t *testing.T) {
	html := v0.GetUIHTML()

	require.Contains(t, html, "escapeHtml(pkg.version)", "package rows must show their own version when available")
	require.Contains(t, html, "packageArgumentSummary(pkg.packageArguments)", "package rows must distinguish flags from configurable arguments")
	require.Contains(t, html, "See package arguments in server.json", "other arguments should point to the full record")
}
