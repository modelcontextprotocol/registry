package registries_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/modelcontextprotocol/registry/internal/validators/registries"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/require"
)

type registryResponse int

func (status registryResponse) RoundTrip(r *http.Request) (*http.Response, error) {
	// OCI checks the registry endpoint before requesting a manifest.
	if r.URL.Path == "/v2/" {
		status = http.StatusOK
	}
	return &http.Response{Request: r, StatusCode: int(status), Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
}

func TestPackageRejection(t *testing.T) {
	originalHTTP, originalOCI := http.DefaultTransport, remote.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport, remote.DefaultTransport = originalHTTP, originalOCI })
	for _, tc := range []struct {
		status int
		code   string
	}{
		{http.StatusNotFound, apiv0.PackageInvalid},
		{http.StatusForbidden, apiv0.PackageInvalid},
		{http.StatusTooManyRequests, apiv0.PackageRegistryUnavailable},
		{http.StatusInternalServerError, apiv0.PackageRegistryUnavailable},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			http.DefaultTransport, remote.DefaultTransport = registryResponse(tc.status), registryResponse(tc.status)
			mcpb := model.Package{Identifier: "https://github.com/example/server/releases/download/v1/server.mcpb", FileSHA256: strings.Repeat("a", 64)}
			oci := model.Package{Identifier: "ghcr.io/example/server:1"}
			for registry, err := range map[string]error{
				model.RegistryTypeMCPB: registries.ValidateMCPB(t.Context(), mcpb, "com.example/test"),
				model.RegistryTypeOCI:  registries.ValidateOCI(t.Context(), oci, "com.example/test"),
			} {
				var failure *registries.ValidationError
				require.ErrorAs(t, err, &failure)
				require.Equal(t, registry, failure.RegistryType)
				require.Equal(t, tc.code, failure.Code, err.Error())
			}
		})
	}
}

func TestPackageRejectionInvalidInput(t *testing.T) {
	err := registries.ValidateMCPB(t.Context(), model.Package{}, "")
	require.ErrorIs(t, err, registries.ErrMissingFileSHA256ForMCPB)
	err = registries.ValidateOCI(t.Context(), model.Package{Identifier: "example.org/test/image:latest"}, "")
	require.ErrorIs(t, err, registries.ErrUnsupportedRegistry)
	err = registries.ValidateMCPB(t.Context(), model.Package{RegistryBaseURL: "https://example.org", Identifier: "test", FileSHA256: strings.Repeat("a", 64)}, "")
	var failure *registries.ValidationError
	require.ErrorAs(t, err, &failure)
	require.Equal(t, apiv0.PackageInvalid, failure.Code)
	require.Equal(t, model.RegistryTypeMCPB, failure.RegistryType)
	require.ErrorContains(t, err, "registryBaseUrl")
}
