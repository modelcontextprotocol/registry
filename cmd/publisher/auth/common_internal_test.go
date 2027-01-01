package auth

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha512"
	"encoding/hex"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEncodeECDSAP384Signature_FixedWidth(t *testing.T) {
	// r is small enough that big.Int.Bytes() drops its leading zero bytes. The
	// old append(r.Bytes(), s.Bytes()...) then produced fewer than 96 bytes,
	// which the registry rejects with "invalid signature size for ECDSA P-384".
	r := big.NewInt(1)
	s := new(big.Int).SetBytes(bytes.Repeat([]byte{0xff}, 48))

	sig := encodeECDSAP384Signature(r, s)

	require.Len(t, sig, 96)
	// The verifier splits the signature at byte 48, so a fixed-width encoding
	// must round-trip both components back exactly.
	require.Zero(t, new(big.Int).SetBytes(sig[:48]).Cmp(r))
	require.Zero(t, new(big.Int).SetBytes(sig[48:]).Cmp(s))
}

func TestInProcessSigner_ECDSAP384_SignatureVerifies(t *testing.T) {
	// Fixed, valid P-384 private scalar (well below the group order).
	scalar := bytes.Repeat([]byte{0x11}, 48)
	priv, err := parseRawPrivateKey(elliptic.P384(), scalar)
	require.NoError(t, err)

	signer, err := NewInProcessSigner(hex.EncodeToString(scalar), AlgorithmECDSAP384)
	require.NoError(t, err)

	timestamp, signature, err := signer.GetSignedTimestamp(context.Background())
	require.NoError(t, err)
	require.Len(t, signature, 96)

	digest := sha512.Sum384([]byte(*timestamp))
	r := new(big.Int).SetBytes(signature[:48])
	s := new(big.Int).SetBytes(signature[48:])
	require.True(t, ecdsa.Verify(&priv.PublicKey, digest[:], r, s))
}

func TestDomainLoginRejectsRedirect(t *testing.T) {
	var followed atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		followed.Store(true)
	}))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer origin.Close()

	signer, err := NewInProcessSigner(hex.EncodeToString(make([]byte, 32)), AlgorithmEd25519)
	require.NoError(t, err)
	for _, legacyURL := range []string{"", origin.URL} {
		t.Setenv("MCP_PUBLISHER_LEGACY_DOMAIN_AUTH_URL", legacyURL)
		_, err := NewHTTPProvider(origin.URL, "example.com", &signer).GetToken(t.Context())
		require.ErrorContains(t, err, "final registry URL")
		require.False(t, followed.Load())
	}
}

func TestDomainLoginSignatureHints(t *testing.T) {
	const mismatch = `{"detail":"DNS authentication failed","errors":[{"message":"signature verification failed (tried published key ed25519:abcdefgh)"}]}`
	const dns = "DNS TXT records"
	const web = "/.well-known/mcp-registry-auth"
	for _, tc := range []struct {
		name, method, proof string
		status              int
		body, location      string
		checkURL            bool
	}{
		{"dns", "dns", "v2:ab", 401, mismatch, dns, true},
		{"http multi-key", "http", "v2:ab", 401, `{"errors":[{"message":"signature verification failed against all 2 published keys"}]}`, web, true},
		{"mixed algorithms", "http", "v2:ab", 401, `{"errors":[{"message":"Ed25519: signature does not match public key"}]}`, web, true},
		{"wrong algorithm", "dns", "v2:ab", 401, `{"errors":[{"message":"invalid signature size for ECDSA P-384"}]}`, dns, false},
		{"legacy", "dns", "ab", 401, mismatch, dns, false},
		{"expired", "dns", "v2:ab", 401, `{"errors":[{"message":"timestamp too old"}]}`, "", false},
		{"lookup", "http", "v2:ab", 401, `{"errors":[{"message":"failed to fetch keys: signature verification failed"}]}`, "", false},
		{"plain text", "dns", "v2:ab", 401, "signature verification failed", "", false},
		{"other status", "dns", "v2:ab", 403, mismatch, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			c := CryptoProvider{registryURL: server.URL, authMethod: tc.method}
			token, err := c.exchangeTokenForRegistry(t.Context(), "example.com", "timestamp", tc.proof)
			require.Empty(t, token)
			require.EqualValues(t, 1, calls.Load())
			original := fmt.Sprintf("token exchange failed with status %d: %s", tc.status, tc.body)
			if tc.location == "" {
				require.EqualError(t, err, original)
				return
			}
			require.ErrorContains(t, err, original)
			require.ErrorContains(t, err, "--print-record")
			require.ErrorContains(t, err, tc.location)
			require.Equal(t, tc.checkURL, strings.Contains(err.Error(), "--registry"))
			require.NotContains(t, err.Error(), server.URL)
		})
	}
}
