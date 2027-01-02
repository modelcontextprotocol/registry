package registries

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/require"
)

func TestPackageResponseBoundary(t *testing.T) {
	// Even a complete JSON value at the start cannot excuse an oversized body.
	body := "{}" + strings.Repeat(" ", maxPackageResponseBytes-2)
	var dst struct{}
	require.NoError(t, decodePackageResponse(strings.NewReader(body), &dst))
	reader := strings.NewReader(body + "  ")
	require.ErrorContains(t, decodePackageResponse(reader, &dst), "exceeds")
	require.Equal(t, 1, reader.Len())
}

func TestPackageResponseLimits(t *testing.T) {
	// Stream without Content-Length so the limit must be enforced while reading.
	body := strings.Repeat(" ", maxPackageResponseBytes+1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, body)
	}))
	defer server.Close()
	pkg := model.Package{RegistryBaseURL: server.URL, Identifier: "demo", Version: "1.0.0"}
	const name = "com.example/demo"
	ctx := t.Context()
	require.ErrorContains(t, validateNPMPackage(ctx, pkg, name), "exceeds")
	require.ErrorContains(t, validatePyPIPackage(ctx, pkg, name, true), "exceeds")
	require.ErrorContains(t, validateCargoREADME(ctx, pkg, name), "exceeds")

	// An oversized Cargo README cut right after the server name must not pass ownership.
	token := "mcp-name: " + name
	var cargoServer *httptest.Server
	cargoServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/readme") {
			_, _ = io.WriteString(w, `{"url":"`+cargoServer.URL+`/static-readme"}`)
			return
		}
		_, _ = io.WriteString(w, strings.Repeat(" ", maxPackageResponseBytes-len(token))+token+"-other")
	}))
	defer cargoServer.Close()
	cargoErr := validateCargoREADME(ctx, model.Package{RegistryBaseURL: cargoServer.URL, Identifier: "demo", Version: "1.0.0"}, name)
	require.ErrorContains(t, cargoErr, "exceeds")
	var failure *ValidationError
	require.ErrorAs(t, cargoErr, &failure)
	require.Equal(t, apiv0.PackageRegistryUnavailable, failure.Code)

	client := server.Client()
	_, err := fetchAndCacheServiceIndex(ctx, client, server.URL)
	require.ErrorContains(t, err, "exceeds")
	index := &serviceIndex{Resources: []serviceIndexResource{
		{Type: "ReadmeUriTemplate/6.13.0", ID: server.URL},
		{Type: "PackageBaseAddress/3.0.0", ID: server.URL},
	}}
	_, err = validateReadme(ctx, name, pkg.Identifier, pkg.Version, client, index)
	require.ErrorContains(t, err, "exceeds")
	_, err = validatePackageExists(ctx, pkg.Identifier, pkg.Version, client, index)
	require.ErrorContains(t, err, "exceeds")
}
