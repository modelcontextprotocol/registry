package validators

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

func TestPreflightStopsAtFirstIssueOnlyForWrites(t *testing.T) {
	var req apiv0.ServerJSON
	for i := range maxPackageOwnershipChecks + 1 {
		req.Packages = append(req.Packages, model.Package{Identifier: fmt.Sprintf("pkg-%d", i)})
	}
	for i := range maxRemoteHostLookupsPerRequest + 1 {
		req.Remotes = append(req.Remotes, model.Transport{URL: fmt.Sprintf("https://host-%d.example.org", i)})
	}
	req.Packages[0].RunTimeHint = strings.Repeat("x", maxNestedStringBytes+1)
	opts := ValidationOptions{EnableRegistryValidation: true}

	_, write := validateWritePreflight(&req, opts, stopAtFirstIssue)
	require.Len(t, write.Issues, 1)
	require.Equal(t, "submission-size", write.Issues[0].Reference)

	_, offline := validateWritePreflight(&req, opts, collectAllIssues)
	require.Len(t, offline.Issues, 3)
	require.Equal(t, "submission-size", offline.Issues[0].Reference)
	require.Equal(t, "package-ownership-limit", offline.Issues[1].Reference)
	require.Equal(t, "remote-host-lookup-limit", offline.Issues[2].Reference)

	req.Packages[0].RunTimeHint = ""
	_, write = validateWritePreflight(&req, opts, stopAtFirstIssue)
	require.Len(t, write.Issues, 1)
	require.Equal(t, "package-ownership-limit", write.Issues[0].Reference)
}

func validPublicRemote(obj *model.Transport) bool {
	var budget templateBudget
	_, ok := checkRemoteTransportURL(obj, false, &budget)
	return ok
}

func TestAuthorityCombinationsBounded(t *testing.T) {
	choices := func(n int) model.Input {
		var in model.Input
		for i := range n {
			in.Choices = append(in.Choices, fmt.Sprintf("a%d", i))
		}
		return in
	}
	remote := model.Transport{
		URL: "https://{region}-{region}.{tenant}.example/{path}",
		Variables: map[string]model.Input{
			"region": {Choices: []string{"east", "west", "east"}, Default: "east"},
			"tenant": choices(maxAuthorityCombinations / 2),
			"path":   choices(12),
		},
	}
	// Repeated variables, duplicate options and paths do not multiply host work.
	require.True(t, validPublicRemote(&remote))
	_, _, err := collectRemoteDNSLookupTargets([]model.Transport{remote}, false)
	require.ErrorContains(t, err, "unique remote hostnames")

	remote.Variables["tenant"] = choices(maxAuthorityCombinations/2 + 1)
	require.False(t, validPublicRemote(&remote))
}

func TestAuthorityCombinationsIncludeDefaultsOutsideChoices(t *testing.T) {
	remote := model.Transport{
		URL: "https://{region}.{tenant}.example:{port}/mcp",
		Variables: map[string]model.Input{
			"region": {Value: "a", Default: "b"},
			"tenant": {Choices: []string{"one", "two"}, Default: "three"},
		},
	}
	targets, _, err := collectRemoteDNSLookupTargets([]model.Transport{remote}, false)
	require.NoError(t, err)
	var hosts []string
	for _, target := range targets {
		hosts = append(hosts, target.host)
	}
	require.ElementsMatch(t, []string{
		"a.one.example", "a.two.example", "a.three.example",
		"b.one.example", "b.two.example", "b.three.example",
	}, hosts)
}

func TestNumericPortsDoNotMultiplyHosts(t *testing.T) {
	var regions, ports model.Input
	for i := range 16 {
		regions.Choices = append(regions.Choices, fmt.Sprintf("zone%d", i))
	}
	for i := range 9 {
		ports.Choices = append(ports.Choices, fmt.Sprintf("%d", 8000+i))
	}
	remote := model.Transport{
		Type: model.TransportTypeStreamableHTTP, URL: "https://{region}.example.com:{p}/mcp",
		Variables: map[string]model.Input{"region": regions, "p": ports},
	}
	require.True(t, validPublicRemote(&remote))
	targets, _, err := collectRemoteDNSLookupTargets([]model.Transport{remote}, false)
	require.NoError(t, err)
	require.Len(t, targets, 16)

	// A token also used in the host must still participate in host expansion.
	remote.URL = "https://{region}-{p}.example.com:{p}/mcp"
	require.False(t, validPublicRemote(&remote))
	remote.URL = "https://{region}.example.com:{p}/mcp"
	remote.Variables["p"] = model.Input{Choices: []string{"443", "bad-port"}}
	require.False(t, validPublicRemote(&remote))
}

func TestOptionalHostInput(t *testing.T) {
	remote := model.Transport{
		Type: model.TransportTypeStreamableHTTP, URL: "https://{region}.{prefix}example.org/mcp",
		Variables: map[string]model.Input{"region": {Default: "west", Choices: []string{"east", "west"}}, "prefix": {}},
	}
	targets, _, err := collectRemoteDNSLookupTargets([]model.Transport{remote}, false)
	require.NoError(t, err)
	var hosts []string
	for _, target := range targets {
		hosts = append(hosts, target.host)
	}
	require.ElementsMatch(t, []string{"east.example.org", "west.example.org"}, hosts)
	remote.Variables["prefix"] = model.Input{IsRequired: true}
	targets, _, err = collectRemoteDNSLookupTargets([]model.Transport{remote}, false)
	require.NoError(t, err)
	require.Empty(t, targets)
}

func TestTemplateBudgetAcrossRemotes(t *testing.T) {
	remote := model.Transport{Type: model.TransportTypeStreamableHTTP, URL: "https://service.example/{path}", Variables: map[string]model.Input{}}
	var paths model.Input
	for i := range maxTemplateURLs + 1 {
		paths.Choices = append(paths.Choices, fmt.Sprint(i))
	}
	remote.Variables["path"] = paths
	require.ErrorIs(t, ValidateRemoteURLsOffline([]model.Transport{remote}, false), ErrInvalidRemoteURL)
	remote.Variables["path"] = model.Input{Choices: paths.Choices[:maxTemplateURLs/2]}
	pair := []model.Transport{remote, remote}
	require.NoError(t, ValidateRemoteURLsOffline(pair, false))
	_, i, err := collectRemoteDNSLookupTargets(append(pair, remote), false)
	require.ErrorContains(t, err, "expansions")
	require.Equal(t, 2, i)
}
