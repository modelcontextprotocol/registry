package registries_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/registry/internal/validators/registries"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateNuGet_RealPackages(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name         string
		packageName  string
		version      string
		serverName   string
		expectError  bool
		errorMessage string
	}{
		{
			name:         "empty package identifier should fail",
			packageName:  "",
			version:      "1.0.0",
			serverName:   "com.example/test",
			expectError:  true,
			errorMessage: "package identifier is required for NuGet packages",
		},
		{
			name:         "empty package version should fail",
			packageName:  "test-package",
			version:      "",
			serverName:   "com.example/test",
			expectError:  true,
			errorMessage: "package version is required for NuGet packages",
		},
		{
			name:         "both empty identifier and version should fail with identifier error first",
			packageName:  "",
			version:      "",
			serverName:   "com.example/test",
			expectError:  true,
			errorMessage: "package identifier is required for NuGet packages",
		},
		{
			name:         "non-existent package should fail",
			packageName:  "will--never--exist",
			version:      "1.0.0",
			serverName:   "com.example/test",
			expectError:  true,
			errorMessage: "NuGet package 'will--never--exist' does not exist in the registry",
		},
		{
			name:         "real package without version should fail",
			packageName:  "Newtonsoft.Json",
			version:      "", // No version provided
			serverName:   "com.example/test",
			expectError:  true,
			errorMessage: "package version is required for NuGet packages",
		},
		{
			name:         "real package with non-existent version should fail",
			packageName:  "Newtonsoft.Json",
			version:      "999.999.999", // Version that doesn't exist
			serverName:   "com.example/test",
			expectError:  true,
			errorMessage: "exists but version 999.999.999 does not exist in the registry",
		},
		{
			name:         "real package with non-existent version should fail",
			packageName:  "Newtonsoft.Json",
			version:      "6.0.1", // README doesn't exist
			serverName:   "com.example/test",
			expectError:  true,
			errorMessage: "because it does not have an embedded README",
		},
		{
			name:         "real package without server name in README should fail",
			packageName:  "Newtonsoft.Json",
			version:      "13.0.3", // Popular version
			serverName:   "com.example/test",
			expectError:  true,
			errorMessage: "The server name 'com.example/test' must appear as 'mcp-name: com.example/test' in the package README.",
		},
		{
			name:         "real package without server name in README should fail",
			packageName:  "TimeMcpServer",
			version:      "1.0.0",
			serverName:   "io.github.domdomegg/time-mcp-server",
			expectError:  true,
			errorMessage: "ownership validation for version",
		},
		{
			name:        "real package with server name in README should pass",
			packageName: "TimeMcpServer",
			version:     "1.0.2",
			serverName:  "io.github.domdomegg/time-mcp-server",
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pkg := model.Package{
				RegistryType: model.RegistryTypeNuGet,
				Identifier:   tt.packageName,
				Version:      tt.version,
			}

			err := registries.ValidateNuGet(ctx, pkg, tt.serverName)

			if tt.expectError {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tt.errorMessage)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

const nugetTestServiceIndex = `{"resources":[
	{"@id":"https://nuget.test/{lower_id}/{lower_version}/readme","@type":"ReadmeUriTemplate/6.13.0"},
	{"@id":"https://nuget.test/content/","@type":"PackageBaseAddress/3.0.0"}
]}`

// nugetFailure answers like NuGet up to the named endpoint, which fails with
// status, or with a network error when status is 0.
type nugetFailure struct {
	endpoint string
	status   int
}

func (f nugetFailure) RoundTrip(r *http.Request) (*http.Response, error) {
	endpoint, status, body := "service index", http.StatusOK, nugetTestServiceIndex
	switch {
	case strings.HasSuffix(r.URL.Path, "/readme"):
		endpoint, status, body = "README", http.StatusNotFound, ""
	case strings.HasPrefix(r.URL.Path, "/content/"):
		endpoint, body = "package index", `{"versions":["1.0.0"]}`
	}
	if endpoint == f.endpoint {
		if f.status == 0 {
			return nil, errors.New("connection refused")
		}
		status, body = f.status, ""
	}
	return &http.Response{Request: r, StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestValidateNuGet_UpstreamFailures(t *testing.T) {
	originalTransport := http.DefaultTransport
	t.Cleanup(func() {
		http.DefaultTransport = originalTransport
		registries.ResetNuGetServiceIndexCache()
	})

	pkg := model.Package{RegistryType: model.RegistryTypeNuGet, Identifier: "Example.Server", Version: "1.0.0"}
	for _, endpoint := range []string{"service index", "README", "package index"} {
		for name, status := range map[string]int{
			"network error": 0,
			"429":           http.StatusTooManyRequests,
			"503":           http.StatusServiceUnavailable,
		} {
			t.Run(endpoint+" "+name, func(t *testing.T) {
				registries.ResetNuGetServiceIndexCache()
				http.DefaultTransport = nugetFailure{endpoint, status}

				err := registries.ValidateNuGet(t.Context(), pkg, "com.example/test")

				var failure *registries.ValidationError
				require.ErrorAs(t, err, &failure)
				assert.Equal(t, apiv0.PackageRegistryUnavailable, failure.Code)
				assert.Equal(t, model.RegistryTypeNuGet, failure.RegistryType)
				assert.ErrorContains(t, err, endpoint)
			})
		}

		// A status we can't call transient keeps its plain error.
		t.Run(endpoint+" 403", func(t *testing.T) {
			registries.ResetNuGetServiceIndexCache()
			http.DefaultTransport = nugetFailure{endpoint, http.StatusForbidden}

			err := registries.ValidateNuGet(t.Context(), pkg, "com.example/test")

			var failure *registries.ValidationError
			require.ErrorContains(t, err, "returned status 403")
			assert.False(t, errors.As(err, &failure))
		})
	}
}
