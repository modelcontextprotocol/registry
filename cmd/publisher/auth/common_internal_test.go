package auth

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha512"
	"encoding/hex"
	"math/big"
	"net/http"
	"net/http/httptest"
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
