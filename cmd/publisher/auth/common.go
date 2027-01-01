package auth

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/modelcontextprotocol/registry/internal/domainproof"
)

type CryptoAlgorithm string

const (
	AlgorithmEd25519 CryptoAlgorithm = "ed25519"

	// ECDSA with NIST P-384 curve
	// public key is in compressed format
	// signature is in R || S format
	AlgorithmECDSAP384 CryptoAlgorithm = "ecdsap384"
)

// CryptoProvider provides common functionality for DNS and HTTP authentication
type CryptoProvider struct {
	registryURL string
	domain      string
	signer      Signer
	authMethod  string
}

type Signer interface {
	GetSignedTimestamp(ctx context.Context) (*string, []byte, error)
}

func GetTimestamp() string {
	return time.Now().UTC().Format(time.RFC3339)
}

func NewInProcessSigner(privateKey string, algorithm CryptoAlgorithm) (Signer, error) {
	if privateKey == "" {
		return nil, fmt.Errorf("%s private key (hex) is required", algorithm)
	}

	// Decode private key from hex
	privateKeyBytes, err := hex.DecodeString(privateKey)
	if err != nil {
		return nil, fmt.Errorf("invalid hex private key format: %w", err)
	}

	return &InProcessSigner{
		privateKey:      privateKeyBytes,
		cryptoAlgorithm: algorithm,
	}, nil
}

// GetToken retrieves the registry JWT token using cryptographic authentication
func (c *CryptoProvider) GetToken(ctx context.Context) (string, error) {
	if c.domain == "" {
		return "", fmt.Errorf("%s domain is required", c.authMethod)
	}

	timestamp, signedTimestamp, err := c.signProof(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to sign timestamp: %w", err)
	}

	// Exchange signature for registry token
	registryToken, err := c.exchangeTokenForRegistry(ctx, c.domain, *timestamp, signedTimestamp)
	if err != nil {
		return "", fmt.Errorf("failed to exchange %s signature: %w", c.authMethod, err)
	}

	return registryToken, nil
}

// Keep the original Signer API for existing callers. An older signer must
// never silently downgrade a login to a timestamp-only proof.
func (c *CryptoProvider) signProof(ctx context.Context) (*string, string, error) {
	prefix, err := domainproof.Prefix(c.registryURL, c.authMethod, c.domain)
	if err != nil {
		return nil, "", err
	}
	if os.Getenv("MCP_PUBLISHER_LEGACY_DOMAIN_AUTH_URL") == c.registryURL {
		fmt.Fprintln(os.Stderr, "warning: using legacy domain authentication for the explicitly configured registry")
		ts, sig, err := c.signer.GetSignedTimestamp(ctx)
		return ts, hex.EncodeToString(sig), err
	}
	signer, ok := c.signer.(interface {
		SignTimestamp(context.Context, string) (*string, []byte, error)
	})
	if !ok {
		return nil, "", fmt.Errorf("signer does not support registry-bound proofs")
	}
	ts, sig, err := signer.SignTimestamp(ctx, prefix)
	return ts, domainproof.Marker + hex.EncodeToString(sig), err
}

type InProcessSigner struct {
	privateKey      []byte
	cryptoAlgorithm CryptoAlgorithm
}

func (c *InProcessSigner) GetSignedTimestamp(ctx context.Context) (*string, []byte, error) {
	return c.SignTimestamp(ctx, "")
}

func (c *InProcessSigner) ed25519Key() (ed25519.PrivateKey, error) {
	if len(c.privateKey) != ed25519.SeedSize {
		return nil, fmt.Errorf("invalid seed length: expected %d bytes, got %d", ed25519.SeedSize, len(c.privateKey))
	}
	return ed25519.NewKeyFromSeed(c.privateKey), nil
}

func (c *InProcessSigner) p384Key() (*ecdsa.PrivateKey, error) {
	if len(c.privateKey) != 48 {
		return nil, fmt.Errorf("invalid seed length for ECDSA P-384: expected 48 bytes, got %d", len(c.privateKey))
	}
	key, err := parseRawPrivateKey(elliptic.P384(), c.privateKey)
	if err != nil {
		return nil, fmt.Errorf("failed to parse ECDSA private key: %w", err)
	}
	return key, nil
}

func (c *InProcessSigner) ProofRecord(_ context.Context) (string, error) {
	switch c.cryptoAlgorithm {
	case AlgorithmEd25519:
		key, err := c.ed25519Key()
		if err != nil {
			return "", err
		}
		return Ed25519Record(key.Public().(ed25519.PublicKey)), nil
	case AlgorithmECDSAP384:
		key, err := c.p384Key()
		if err != nil {
			return "", err
		}
		return ECDSAP384Record(key.PublicKey), nil
	default:
		return "", fmt.Errorf("unsupported crypto algorithm: %s", c.cryptoAlgorithm)
	}
}

// SignTimestamp creates the timestamp after any key lookup, preserving the freshness window.
func (c *InProcessSigner) SignTimestamp(_ context.Context, prefix string) (*string, []byte, error) {
	fmt.Fprintf(os.Stdout, "Signing in process using key algorithm %s\n", c.cryptoAlgorithm)

	timestamp := GetTimestamp()

	switch c.cryptoAlgorithm {
	case AlgorithmEd25519:
		privateKey, err := c.ed25519Key()
		if err != nil {
			return nil, nil, err
		}
		PrintEd25519KeyInfo(privateKey.Public().(ed25519.PublicKey))

		signature := ed25519.Sign(privateKey, []byte(prefix+timestamp))
		return &timestamp, signature, nil
	case AlgorithmECDSAP384:
		privateKey, err := c.p384Key()
		if err != nil {
			return nil, nil, err
		}
		digest := sha512.Sum384([]byte(prefix + timestamp))
		PrintEcdsaP384KeyInfo(privateKey.PublicKey)

		r, s, err := ecdsa.Sign(rand.Reader, privateKey, digest[:])
		if err != nil {
			return nil, nil, fmt.Errorf("failed to sign message: %w", err)
		}
		signature := encodeECDSAP384Signature(r, s)
		return &timestamp, signature, nil
	default:
		return nil, nil, fmt.Errorf("unsupported crypto algorithm: %s", c.cryptoAlgorithm)
	}
}

// encodeECDSAP384Signature encodes r and s as fixed-width R || S (48 bytes each,
// 96 bytes total). big.Int.Bytes drops leading zero bytes, so appending them
// directly can produce fewer than 96 bytes when r or s is small, which the
// registry rejects with "invalid signature size for ECDSA P-384". FillBytes
// left-pads each component to 48 bytes so verification always sees 96 bytes.
// r and s come from ecdsa.Sign in this file and are bounded by the P-384 group
// order, so they always fit in 48 bytes and FillBytes cannot panic.
func encodeECDSAP384Signature(r, s *big.Int) []byte {
	signature := make([]byte, 96)
	r.FillBytes(signature[:48])
	s.FillBytes(signature[48:])
	return signature
}

// parseRawPrivateKey parses a raw ECDSA private key from bytes.
// This mimics crypto/ecdsa.ParseRawPrivateKey from Go 1.25+ for compatibility with Go 1.24.
func parseRawPrivateKey(curve elliptic.Curve, privateKeyBytes []byte) (*ecdsa.PrivateKey, error) {
	if curve == nil {
		return nil, fmt.Errorf("nil curve")
	}

	expectedBytes := (curve.Params().N.BitLen() + 7) / 8
	if len(privateKeyBytes) != expectedBytes {
		return nil, fmt.Errorf("invalid private key length: expected %d bytes, got %d", expectedBytes, len(privateKeyBytes))
	}

	// Only standard NIST curves supported
	switch curve {
	case elliptic.P224(), elliptic.P256(), elliptic.P384(), elliptic.P521():
		// ok
	default:
		return nil, fmt.Errorf("unsupported curve")
	}

	d := new(big.Int).SetBytes(privateKeyBytes)
	params := curve.Params()
	if d.Sign() <= 0 || d.Cmp(params.N) >= 0 {
		return nil, fmt.Errorf("invalid private scalar")
	}

	x, y := curve.ScalarBaseMult(d.Bytes()) //nolint:staticcheck // SA1019: needs crypto/ecdh refactor
	return &ecdsa.PrivateKey{
		PublicKey: ecdsa.PublicKey{
			Curve: curve,
			X:     x, //nolint:staticcheck // SA1019: needs crypto/ecdh refactor
			Y:     y, //nolint:staticcheck // SA1019: needs crypto/ecdh refactor
		},
		D: d, //nolint:staticcheck // SA1019: needs crypto/ecdh refactor
	}, nil
}

// Login is not needed for cryptographic auth since authentication is cryptographic
func (c *CryptoProvider) Login(_ context.Context) error {
	return nil
}

func Ed25519Record(pubKey ed25519.PublicKey) string {
	return "v=MCPv1; k=ed25519; p=" + base64.StdEncoding.EncodeToString(pubKey)
}

func ECDSAP384Record(pubKey ecdsa.PublicKey) string {
	compressed := elliptic.MarshalCompressed(pubKey.Curve, pubKey.X, pubKey.Y) //nolint:staticcheck // SA1019: needs crypto/ecdh refactor
	return "v=MCPv1; k=ecdsap384; p=" + base64.StdEncoding.EncodeToString(compressed)
}

func PrintEd25519KeyInfo(pubKey ed25519.PublicKey) {
	PrintKeyInfo(Ed25519Record(pubKey))
}

func PrintEcdsaP384KeyInfo(pubKey ecdsa.PublicKey) {
	PrintKeyInfo(ECDSAP384Record(pubKey))
}

func PrintKeyInfo(record string) {
	fmt.Fprintln(os.Stdout, "Expected proof record:")
	fmt.Fprintln(os.Stdout, record)
}

// exchangeTokenForRegistry exchanges signature for a registry JWT token
func (c *CryptoProvider) exchangeTokenForRegistry(ctx context.Context, domain, timestamp, signedTimestamp string) (string, error) {
	if c.registryURL == "" {
		return "", fmt.Errorf("registry URL is required for token exchange")
	}

	// Prepare the request body
	payload := map[string]string{
		"domain":           domain,
		"timestamp":        timestamp,
		"signed_timestamp": signedTimestamp,
	}

	jsonData, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("failed to marshal request: %w", err)
	}

	// Make the token exchange request
	exchangeURL := fmt.Sprintf("%s/v0/auth/%s", c.registryURL, c.authMethod)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, exchangeURL, bytes.NewBuffer(jsonData))
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to send request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return "", fmt.Errorf("registry redirected domain login, use the final registry URL directly")
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("failed to read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		var hint string
		if resp.StatusCode == http.StatusUnauthorized {
			hint = c.signatureHint(body, strings.HasPrefix(signedTimestamp, domainproof.Marker))
		}
		return "", fmt.Errorf("token exchange failed with status %d: %s%s", resp.StatusCode, body, hint)
	}

	var tokenResp RegistryTokenResponse
	err = json.Unmarshal(body, &tokenResp)
	if err != nil {
		return "", fmt.Errorf("failed to unmarshal response: %w", err)
	}

	return tokenResp.RegistryToken, nil
}

// Only recognize signature errors in the Registry's structured 401 response.
// Older or unrelated responses retain their original error text.
func (c *CryptoProvider) signatureHint(body []byte, bound bool) string {
	var problem struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if json.Unmarshal(body, &problem) != nil || len(problem.Errors) == 0 {
		return ""
	}
	message := problem.Errors[0].Message
	mismatch := strings.HasPrefix(message, "signature verification failed") ||
		strings.HasSuffix(message, "signature does not match public key")
	if !mismatch && !strings.HasPrefix(message, "invalid signature size for ") {
		return ""
	}

	location := "the DNS TXT records for your login domain"
	if c.authMethod == httpAuthMethod {
		location = "the file at https://<domain>/.well-known/mcp-registry-auth"
	}
	hint := "\nRun the same login command with --print-record. Check that the full line appears in " + location + "."
	hint += " If you rotated keys, check for a cached copy of the old record."
	if bound && mismatch {
		hint += "\nIf the record matches, compare --registry with the Registry's public base URL (scheme, host, port and base path)."
	}
	return hint
}
