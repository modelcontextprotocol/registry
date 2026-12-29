package v0_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	v0 "github.com/modelcontextprotocol/registry/internal/api/handlers/v0"
	"github.com/modelcontextprotocol/registry/internal/auth"
	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/service"
	"github.com/modelcontextprotocol/registry/internal/telemetry"
	"github.com/modelcontextprotocol/registry/internal/validators/registries"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
)

type rejectedPublish struct {
	service.RegistryService
	err error
}

func (s *rejectedPublish) CreateServer(context.Context, *apiv0.ServerJSON) (*service.PublicationResult, error) {
	return nil, s.err
}

func TestPublishProblems(t *testing.T) {
	cfg := &config.Config{JWTPrivateKey: strings.Repeat("ab", 32)}
	manager := auth.NewJWTManager(cfg)
	serviceStub := &rejectedPublish{}
	mux := http.NewServeMux()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
	metrics, err := telemetry.NewMetrics(provider.Meter("test"))
	require.NoError(t, err)
	hc := huma.DefaultConfig("test", "1")
	hc.CreateHooks = nil
	hc.Transformers = []huma.Transformer{v0.PublishDiagnostics(metrics)}
	api := humago.New(mux, hc)
	v0.RegisterPublishEndpoint(api, "/v0", serviceStub, cfg, manager)
	v0.RegisterPublishEndpoint(api, "/v0.1", serviceStub, cfg, manager)
	claims := auth.JWTClaims{Permissions: []auth.Permission{{Action: auth.PermissionActionPublish, ResourcePattern: "*"}}}
	good, err := generateTestJWTToken(cfg, claims)
	require.NoError(t, err)
	claims.ExpiresAt = jwt.NewNumericDate(time.Unix(1, 0))
	expired, err := generateTestJWTToken(cfg, claims)
	require.NoError(t, err)
	const body = `{"$schema":"https://static.modelcontextprotocol.io/schemas/2025-12-11/server.schema.json","name":"com.example/test","description":"Example server","version":"1.0.0","remotes":[{"type":"streamable-http","url":"https://example.com/mcp"}]}`
	for _, tc := range []struct {
		name, token, input string
		failure            error
		status             int
		code               string
	}{
		{"framework", good, "{}", nil, 422, apiv0.InvalidSchema},
		{"semantic", good, strings.Replace(body, "1.0.0", "latest", 1), nil, 422, apiv0.InvalidSchema},
		{"invalid", "invalid", body, nil, 401, apiv0.TokenInvalid},
		{"expired", expired, body, nil, 401, apiv0.TokenExpired},
		{"duplicate", good, body, database.ErrInvalidVersion, 400, apiv0.VersionAlreadyExists},
		{"untyped", good, body, fmt.Errorf("package_version_not_found"), 400, "publish_failed"},
		{"mcpb", good, body, &registries.ValidationError{RegistryType: "mcpb", Code: apiv0.PackageInvalid, Err: fmt.Errorf("asset not found")}, 400, apiv0.PackageInvalid},
		{"oci", good, body, &registries.ValidationError{RegistryType: "oci", Code: apiv0.PackageRegistryUnavailable, Err: fmt.Errorf("rate limited")}, 400, apiv0.PackageRegistryUnavailable},
		{"missing", good, body, fmt.Errorf("wrapped: %w", &registries.ValidationError{RegistryType: "npm", Code: apiv0.PackageVersionNotFound, Err: fmt.Errorf("release absent")}), 400, apiv0.PackageVersionNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serviceStub.err = tc.failure
			for _, path := range []string{"/v0/publish", "/v0.1/publish"} {
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(tc.input))
				req.Header.Set("Authorization", "Bearer "+tc.token)
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, req)
				require.Equal(t, tc.status, w.Code, w.Body.String())
				var got struct {
					apiv0.PublishFailure
					Issues []json.RawMessage `json:"issues"`
				}
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
				require.Equal(t, tc.code, got.Code)
				require.Equal(t, tc.name == "missing", got.Retryable)
				if tc.name == "oci" || tc.name == "mcpb" {
					require.Equal(t, tc.name, got.RegistryType)
					require.Zero(t, got.RetryAfterSeconds)
				}
				if tc.name == "semantic" {
					require.NotEmpty(t, got.Issues)
				}
				require.NotContains(t, w.Body.String(), expired)
			}
		})
	}
	var data metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &data))
	var total int64
	for _, scope := range data.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name == "mcp_registry.publish.rejections" {
				for _, point := range m.Data.(metricdata.Sum[int64]).DataPoints {
					total += point.Value
					require.Equal(t, 2, point.Attributes.Len())
				}
			}
		}
	}
	require.EqualValues(t, 18, total)
}
