package azurekeyvault

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha512"
	"fmt"
	"os"

	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/security/keyvault/azkeys"
	"github.com/modelcontextprotocol/registry/cmd/publisher/auth"
)

func GetSignatureProvider(vaultName, keyName string) (auth.Signer, error) {
	if vaultName == "" {
		return nil, fmt.Errorf("--vault option (vault name) is required")
	}

	if keyName == "" {
		return nil, fmt.Errorf("--key option (key name) is required")
	}

	return Signer{
		vaultName: vaultName,
		keyName:   keyName,
	}, nil
}

type Signer struct {
	vaultName string
	keyName   string
}

func (d Signer) GetSignedTimestamp(ctx context.Context) (*string, []byte, error) {
	return d.SignTimestamp(ctx, "")
}

func (d Signer) newClient() (*azkeys.Client, error) {
	cred, err := azidentity.NewDefaultAzureCredential(nil)
	if err != nil {
		return nil, fmt.Errorf("authentication to Azure failed: %w", err)
	}

	vaultURL := fmt.Sprintf("https://%s.vault.azure.net/", d.vaultName)
	client, err := azkeys.NewClient(vaultURL, cred, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create Key Vault client: %w", err)
	}

	return client, nil
}

func (d Signer) ProofRecord(ctx context.Context) (string, error) {
	client, err := d.newClient()
	if err != nil {
		return "", err
	}
	return d.publicRecord(ctx, client)
}

func (d Signer) publicRecord(ctx context.Context, client *azkeys.Client) (string, error) {
	keyResp, err := client.GetKey(ctx, d.keyName, "", nil)
	if err != nil {
		return "", fmt.Errorf("failed to retrieve key for public parameters: %w", err)
	}

	if keyResp.Key == nil || keyResp.Key.Kty == nil || keyResp.Key.Crv == nil {
		return "", fmt.Errorf("missing EC public key parameters")
	}
	if *keyResp.Key.Kty != azkeys.KeyTypeEC && *keyResp.Key.Kty != azkeys.KeyTypeECHSM {
		return "", fmt.Errorf("unsupported key type: kty: %s (only EC or EC-HSM keys are supported)", *keyResp.Key.Kty)
	}

	if *keyResp.Key.Crv != azkeys.CurveNameP384 {
		return "", fmt.Errorf("unsupported curve: %s (only P-384 is supported)", *keyResp.Key.Crv)
	}

	// Azure returns the two coordinates separately. Pad shorter values to P-384 width.
	const size = 48
	x, y := keyResp.Key.X, keyResp.Key.Y
	if len(x) == 0 || len(y) == 0 || len(x) > size || len(y) > size {
		return "", fmt.Errorf("invalid P-384 public key coordinates")
	}
	point := make([]byte, 1+2*size)
	point[0] = 4 // SEC 1 uncompressed point
	copy(point[1+size-len(x):], x)
	copy(point[len(point)-len(y):], y)
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P384(), point)
	if err != nil {
		return "", fmt.Errorf("invalid P-384 public key: %w", err)
	}
	return auth.ECDSAP384Record(*pub), nil
}

// SignTimestamp creates the timestamp after any key lookup, preserving the freshness window.
func (d Signer) SignTimestamp(ctx context.Context, prefix string) (*string, []byte, error) {
	fmt.Fprintf(os.Stdout, "Signing using Azure Key Vault %s and key %s\n", d.vaultName, d.keyName)

	client, err := d.newClient()
	if err != nil {
		return nil, nil, err
	}
	record, err := d.publicRecord(ctx, client)
	if err != nil {
		return nil, nil, err
	}
	fmt.Fprintln(os.Stdout, "Successfully read the public key from Key Vault.")
	auth.PrintKeyInfo(record)
	timestamp := auth.GetTimestamp()
	digest := sha512.Sum384([]byte(prefix + timestamp))
	alg := azkeys.SignatureAlgorithmES384
	fmt.Fprintln(os.Stdout, "Executing the sign request...")
	signResp, err := client.Sign(ctx, d.keyName, "", azkeys.SignParameters{
		Algorithm: &alg,
		Value:     digest[:],
	}, nil)

	if err != nil {
		return nil, nil, fmt.Errorf("failed to sign message: %w", err)
	}

	return &timestamp, signResp.Result, nil
}
