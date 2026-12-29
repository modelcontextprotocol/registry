package registries

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
