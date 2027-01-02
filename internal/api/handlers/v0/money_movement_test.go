package v0_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	v0 "github.com/modelcontextprotocol/registry/internal/api/handlers/v0"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func moneyMovementServerJSON(moneyMovement string) string {
	return fmt.Sprintf(`{
		"$schema": %q,
		"name": "com.example/test-server",
		"description": "A test server",
		"version": "1.0.0",
		"websiteUrl": "https://example.org/setup",
		"moneyMovement": %s
	}`, model.CurrentSchemaURL, moneyMovement)
}

func TestValidateEndpoint_MoneyMovement(t *testing.T) {
	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("Test API", "1.0.0"))
	v0.RegisterValidateEndpoint(api, "/v0")

	testCases := []struct {
		name           string
		moneyMovement  string
		expectedStatus int
	}{
		{"link with user key", `{"grade": "link", "keyHolder": "user"}`, http.StatusOK},
		{"proposes with chain limit", `{"grade": "proposes", "keyHolder": "user", "limitEnforcedBy": "chain"}`, http.StatusOK},
		{"settles with agent key and chain limit", `{"grade": "settles", "keyHolder": "agent", "limitEnforcedBy": "chain"}`, http.StatusOK},
		{"settles from stored card with no limit", `{"grade": "settles", "keyHolder": "server", "limitEnforcedBy": "none"}`, http.StatusOK},
		{"none", `{"grade": "none"}`, http.StatusOK},
		{"explicit unknown", `{"grade": "unknown"}`, http.StatusOK},
		{"grade is required", `{"keyHolder": "user"}`, http.StatusUnprocessableEntity},
		{"grade outside the enum", `{"grade": "maybe"}`, http.StatusUnprocessableEntity},
		{"boolean grade is rejected", `{"grade": false}`, http.StatusUnprocessableEntity},
		{"keyHolder outside the enum", `{"grade": "settles", "keyHolder": "bank"}`, http.StatusUnprocessableEntity},
		{"limitEnforcedBy outside the enum", `{"grade": "settles", "limitEnforcedBy": "contract"}`, http.StatusUnprocessableEntity},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "/v0/validate",
				bytes.NewBufferString(moneyMovementServerJSON(tc.moneyMovement)))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")

			rr := httptest.NewRecorder()
			mux.ServeHTTP(rr, req)

			require.Equal(t, tc.expectedStatus, rr.Code, "response: %s", rr.Body.String())
			if tc.expectedStatus == http.StatusOK {
				var result struct {
					Valid bool `json:"valid"`
				}
				require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
				assert.True(t, result.Valid, "response: %s", rr.Body.String())
			}
		})
	}
}

func TestServerJSON_MoneyMovementRoundTrip(t *testing.T) {
	var server apiv0.ServerJSON
	require.NoError(t, json.Unmarshal([]byte(moneyMovementServerJSON(
		`{"grade": "settles", "keyHolder": "agent", "limitEnforcedBy": "chain"}`)), &server))
	require.NotNil(t, server.MoneyMovement)
	assert.Equal(t, "settles", server.MoneyMovement.Grade)
	require.NotNil(t, server.MoneyMovement.KeyHolder)
	assert.Equal(t, "agent", *server.MoneyMovement.KeyHolder)
	require.NotNil(t, server.MoneyMovement.LimitEnforcedBy)
	assert.Equal(t, "chain", *server.MoneyMovement.LimitEnforcedBy)

	encoded, err := json.Marshal(server)
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"moneyMovement":{"grade":"settles","keyHolder":"agent","limitEnforcedBy":"chain"}`)

	// A server that says nothing keeps saying nothing: no moneyMovement key is
	// added, so consumers read it as unknown rather than none.
	server.MoneyMovement = nil
	encoded, err = json.Marshal(server)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "moneyMovement")
}
