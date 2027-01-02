package auth

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/modelcontextprotocol/registry/internal/auth"
	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/domainproof"
	"github.com/modelcontextprotocol/registry/internal/telemetry"
)

func TestDomainAuthFailureMetrics(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { require.NoError(t, provider.Shutdown(context.Background())) }()
	metrics, err := telemetry.NewMetrics(provider.Meter("test"))
	require.NoError(t, err)
	cfg := &config.Config{JWTPrivateKey: strings.Repeat("ab", 32), DomainAuthURL: "https://registry.test"}
	h := NewCoreAuthHandler(cfg, auth.NewJWTManager(cfg))
	h.metrics = metrics
	pub, key, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	record := "v=MCPv1; k=ed25519; p=" + base64.StdEncoding.EncodeToString(pub)
	now := time.Now().UTC().Format(time.RFC3339)
	signed := hex.EncodeToString(ed25519.Sign(key, []byte(now)))
	const domain = "private.example.com"
	var want []string
	for _, tc := range []struct {
		domain, timestamp, proof, record string
		method                           auth.Method
		want                             string
	}{
		{"invalid", now, signed, record, auth.MethodDNS, "dns unknown domain"},
		{domain, "invalid", signed, record, auth.MethodHTTP, "http unknown timestamp"},
		{domain, now, "invalid", record, auth.MethodDNS, "dns unknown proof"},
		{domain, now, signed, "", auth.MethodHTTP, "http legacy key_fetch"},
		{domain, now, domainproof.Marker + signed, "no record", auth.MethodDNS, "dns bound key_record"},
		{domain, now, domainproof.Marker + signed, record, auth.MethodHTTP, "http bound verification"},
		{domain, now, signed, record, auth.MethodHTTP, ""},
	} {
		fetch := func(context.Context, string) ([]string, error) {
			if tc.record == "" {
				return nil, errors.New("private upstream error")
			}
			return []string{tc.record}, nil
		}
		_, err := h.ExchangeToken(t.Context(), tc.domain, tc.timestamp, tc.proof, fetch, false, tc.method)
		if tc.want == "" {
			require.NoError(t, err)
		} else {
			require.Error(t, err)
			want = append(want, tc.want)
		}
	}
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	require.Len(t, rm.ScopeMetrics, 1)
	require.Len(t, rm.ScopeMetrics[0].Metrics, 1)
	counter := rm.ScopeMetrics[0].Metrics[0]
	require.Equal(t, "mcp_registry.domain.auth.failures", counter.Name)
	sum := counter.Data.(metricdata.Sum[int64])
	var got []string
	for _, p := range sum.DataPoints {
		require.EqualValues(t, 1, p.Value)
		require.Equal(t, 3, p.Attributes.Len())
		method, _ := p.Attributes.Value("method")
		format, _ := p.Attributes.Value("proof_format")
		stage, _ := p.Attributes.Value("stage")
		got = append(got, method.AsString()+" "+format.AsString()+" "+stage.AsString())
	}
	require.ElementsMatch(t, want, got)
}
