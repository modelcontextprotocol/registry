package v0_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	v0 "github.com/modelcontextprotocol/registry/internal/api/handlers/v0"
	"github.com/modelcontextprotocol/registry/internal/auth"
	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/service"
	"github.com/modelcontextprotocol/registry/internal/validators"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/require"
)

// Use raw JSON: marshaling a Go string with omitempty would hide the difference
// between a missing value and an explicitly empty CLI argument.
func TestPublishEndpoint_ArgumentPresence(t *testing.T) {
	seed := make([]byte, ed25519.SeedSize)
	_, err := rand.Read(seed)
	require.NoError(t, err)
	cfg := &config.Config{JWTPrivateKey: hex.EncodeToString(seed)}
	token, err := generateTestJWTToken(cfg, auth.JWTClaims{
		AuthMethod: auth.MethodNone,
		Permissions: []auth.Permission{
			{Action: auth.PermissionActionPublish, ResourcePattern: "example/*"},
		},
	})
	require.NoError(t, err)

	for _, prefix := range []string{"/v0", "/v0.1"} {
		for _, field := range []string{"runtimeArguments", "packageArguments"} {
			t.Run(prefix+"/"+field, func(t *testing.T) {
				registry := service.NewRegistryService(database.NewTestDB(t), cfg)
				mux := http.NewServeMux()
				api := humago.New(mux, huma.DefaultConfig("Test API", "1.0.0"))
				v0.RegisterPublishEndpoint(api, prefix, registry, cfg, auth.NewJWTManager(cfg))
				v0.RegisterValidateEndpoint(api, prefix)

				for i, tc := range []struct {
					name        string
					arg         string
					status      int
					warnRuntime bool
				}{
					{"empty value", `{"type":"positional","value":""}`, http.StatusOK, false},
					{"empty hint", `{"type":"positional","valueHint":""}`, http.StatusOK, false},
					{"both empty", `{"type":"positional","value":"","valueHint":""}`, http.StatusOK, false},
					{"value", `{"type":"positional","value":"file.txt"}`, http.StatusOK, true},
					{"hint", `{"type":"positional","valueHint":"file"}`, http.StatusOK, true},
					{"named", `{"type":"named","name":"--file","value":""}`, http.StatusOK, false},
					{"required switch", `{"type":"named","name":"-y","isRequired":true}`, http.StatusOK, false},
					{"switch with value", `{"type":"named","name":"-y","value":"serve"}`, http.StatusOK, true},
					{"missing", `{"type":"positional"}`, http.StatusUnprocessableEntity, false},
					{"null", `{"type":"positional","value":null}`, http.StatusUnprocessableEntity, false},
					{"invalid type", `{"type":"literal","value":"file.txt"}`, http.StatusUnprocessableEntity, false},
				} {
					t.Run(tc.name, func(t *testing.T) {
						name := fmt.Sprintf("example/argument-%d", i)
						body := fmt.Sprintf(`{"$schema":%q,"name":%q,"description":"Argument presence regression test","version":"1.0.0","packages":[{"registryType":"npm","identifier":"test-package","version":"1.0.0","transport":{"type":"stdio"},%q:[%s]}]}`, model.CurrentSchemaURL, name, field, tc.arg)
						req := httptest.NewRequest(http.MethodPost, prefix+"/publish", bytes.NewBufferString(body))
						req.Header.Set("Content-Type", "application/json")
						req.Header.Set("Authorization", "Bearer "+token)
						rr := httptest.NewRecorder()
						mux.ServeHTTP(rr, req)
						require.Equal(t, tc.status, rr.Code, rr.Body.String())
						if tc.status != http.StatusOK {
							return
						}

						// A server command in the runtime position should warn on both
						// routes without rejecting the manifest or changing the stored value.
						var published service.PublicationResult
						require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &published))
						check := httptest.NewRequest(http.MethodPost, prefix+"/validate", bytes.NewBufferString(body))
						check.Header.Set("Content-Type", "application/json")
						preview := httptest.NewRecorder()
						mux.ServeHTTP(preview, check)
						require.Equal(t, http.StatusOK, preview.Code)
						var validation validators.ValidationResult
						require.NoError(t, json.Unmarshal(preview.Body.Bytes(), &validation))
						require.True(t, validation.Valid)
						if field == "runtimeArguments" && tc.warnRuntime {
							require.Len(t, validation.Issues, 1)
							require.Equal(t, "misplaced-runtime-argument", validation.Issues[0].Reference)
							require.NotNil(t, published.Validation)
							require.Equal(t, validation.Issues, published.Validation.Issues)
						} else {
							require.Empty(t, validation.Issues)
							if published.Validation != nil {
								require.Empty(t, published.Validation.Issues)
							}
						}

						// Read through the service again to exercise JSONB storage decoding,
						// then check that the value survives response serialization too.
						stored, err := registry.GetServerByNameAndVersion(context.Background(), name, "1.0.0", false)
						require.NoError(t, err)
						args := stored.Server.Packages[0].RuntimeArguments
						if field == "packageArguments" {
							args = stored.Server.Packages[0].PackageArguments
						}
						require.Len(t, args, 1)
						encoded, err := json.Marshal(args[0])
						require.NoError(t, err)
						require.JSONEq(t, tc.arg, string(encoded))
						require.Contains(t, rr.Body.String(), string(encoded))
					})
				}
			})
		}
	}
}
