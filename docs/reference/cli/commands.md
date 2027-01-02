# Publisher CLI Commands Reference

Complete command reference for the `mcp-publisher` CLI tool.

See the [publishing guide](../../modelcontextprotocol-io/quickstart.mdx) for a walkthrough of using the CLI to publish a server.

## Installation

Install via Homebrew (macOS/Linux):

```bash
$ brew install mcp-publisher
```

## Global Options

All commands support:
- `--help`, `-h` - Show command help

`--registry` is a flag on `login` only (default: `https://registry.modelcontextprotocol.io`). The
`publish` command reads the registry URL from the stored login token, so passing `--registry` to
`publish` would be interpreted as the `server.json` path.

## Commands

### `mcp-publisher init`

Generate a `server.json` template with automatic detection.

**Usage:**
```bash
mcp-publisher init
```

**Behavior:**
- Creates `server.json` in current directory
- Auto-detects package managers (`package.json`, `setup.py`, etc.)
- Pre-fills fields where possible
- Writes `TODO:` placeholders for fields it cannot detect — it is non-interactive and takes no flags

**Example output:**
```json
{
  "name": "io.github.username/server-name",
  "description": "TODO: Add server description",
  "version": "1.0.0",
  "packages": [
    {
      "registryType": "npm",
      "identifier": "detected-package-name",
      "version": "1.0.0"
    }
  ]
}
```

### `mcp-publisher wait-for-npm`

After publishing to npm, run this optional check before `mcp-publisher login` so your Registry token stays fresh.

```bash
mcp-publisher wait-for-npm --timeout=10m server.json
```

The command checks each exact public npm version in the file without credentials.
It skips other package types and waits up to ten minutes total by default.
If you use a custom file, pass the same path to `wait-for-npm` and `publish`.

### `mcp-publisher login <method>`

Authenticate with the registry.

**Authentication Methods:**

#### GitHub Interactive
```bash
mcp-publisher login github [--token=PAT] [--registry=URL]
```
- Opens browser for GitHub OAuth flow
- Grants access to `io.github.{username}/*` and `io.github.{org}/*` namespaces
- `--token` supplies a GitHub Personal Access Token instead of the interactive flow, which is how
  [publishing from GitHub Actions](../../modelcontextprotocol-io/github-actions.mdx) authenticates
  without a browser. This flag is accepted by `login github` only.

Both `--token` and `MCP_GITHUB_TOKEN` send a reusable credential to the selected
registry. Use only a trusted registry and its final HTTPS URL. The CLI warns for
custom destinations and refuses redirects during the token exchange.
For GitHub Actions, prefer `login github-oidc` with a registry-specific audience.

Operators can set `MCP_REGISTRY_DISABLE_GITHUB_PAT=true` to reject personal access
tokens. First verify GitHub OAuth and migrate affected workflows, including
organization publishers. This setting changes login policy only. The server
still receives any token a client submits. Existing Registry sessions keep
their normal lifetime.

Interactive login handles retryable OAuth errors in both HTTP 200 and HTTP 400 responses.
Access denial, expired codes, and unrecognized OAuth errors still stop polling; an
`incorrect_device_code` error receives at most two additional attempts per login.

#### GitHub OIDC (CI/CD)  
```bash
mcp-publisher login github-oidc [--registry=URL]
```
- Uses GitHub Actions OIDC tokens automatically
- Requires `id-token: write` permission in workflow
- No browser interaction needed

The CLI derives the OIDC `aud` claim from `--registry` (scheme + host, e.g.
`https://registry.modelcontextprotocol.io`) so tokens are bound to the specific
deployment they were minted for. Self-hosters must set
`MCP_REGISTRY_GITHUB_OIDC_AUDIENCE` on the registry to the matching value;
publishers running an older `mcp-publisher` will fail with `invalid audience`
and need to upgrade.

Also see [the guide to publishing from GitHub Actions](../../modelcontextprotocol-io/github-actions.mdx).

#### Print a DNS or HTTP proof record

```bash
mcp-publisher login dns --print-record --private-key-file key.hex
mcp-publisher login http --print-record --algorithm ecdsap384 --private-key-file p384.hex
```

`--print-record` prints one public `v=MCPv1` line and exits. It accepts the usual key options and needs no `--domain`. It skips signing, Registry requests and token storage. Google KMS and Azure Key Vault still require access to read the public key.

Publish the complete line, including any trailing `=`, as a TXT value at the exact login domain or in the HTTPS verification file. Verify it is publicly visible, then log in with the same key and `--domain`, omitting `--print-record`.

#### DNS Verification
```bash
mcp-publisher login dns --domain=example.com --private-key=HEX_KEY [--algorithm=ed25519|ecdsap384] [--registry=URL]
mcp-publisher login dns --domain=example.com --private-key-file=PATH [--algorithm=ed25519|ecdsap384] [--registry=URL]
MCP_PRIVATE_KEY=HEX_KEY mcp-publisher login dns --domain=example.com [--algorithm=ed25519|ecdsap384] [--registry=URL]
```
- Verifies domain ownership via DNS TXT record
- Grants access to `com.example.*` namespaces
- Requires Ed25519 private key (64-character hex) or ECDSA P-384 private key (96-character hex)
  - `--algorithm` defaults to `ed25519`. **For an ECDSA P-384 key you must pass `--algorithm ecdsap384`**, otherwise the key is rejected with `invalid seed length: expected 32 bytes, got 48`.
  - Pass the key with `--private-key`, from a file with `--private-key-file` (the file holds the hex key, not PEM), or through the `MCP_PRIVATE_KEY` environment variable. `--private-key` and `--private-key-file` are mutually exclusive; either one overrides `MCP_PRIVATE_KEY`. Explicitly empty flags are errors, even when the environment variable is set.
  - The private key can be stored in a cloud signing provider like Google KMS or Azure Key Vault. Cloud providers derive the algorithm from the key itself, so `--algorithm` does not apply to them.

The hex-key extraction steps below create a new `mcp-key.*` file each time and leave existing hex-key files untouched. Keep the generated file private and remove it when it is no longer needed.

**Setup:** (for Ed25519, recommended)
```bash
# Generate keypair
openssl genpkey -algorithm Ed25519 -out key.pem

# Get public key for DNS record
openssl pkey -in key.pem -pubout -outform DER | tail -c 32 | base64

# Add DNS TXT record:
# example.com. IN TXT "v=MCPv1; k=ed25519; p=PUBLIC_KEY"

# Create a fresh private-key file (mktemp creates it with mode 0600)
KEY_FILE="$(mktemp ./mcp-key.XXXXXX)"
(umask 077; openssl pkey -in key.pem -noout -text | sed -n '/priv:/,/pub:/p' | sed '1d;$d' | tr -d ' :\n' > "${KEY_FILE}")
```

**Setup:** (for ECDSA P-384)
```bash
# Generate keypair
openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:secp384r1 -out key.pem

# Get public key for DNS record
openssl ec -in key.pem -text -noout -conv_form compressed | grep -A4 "pub:" | tail -n +2 | tr -d ' :\n' | xxd -r -p | base64

# Add DNS TXT record:
# example.com. IN TXT "v=MCPv1; k=ecdsap384; p=PUBLIC_KEY"

# Create a fresh private-key file (mktemp creates it with mode 0600)
KEY_FILE="$(mktemp ./mcp-key.XXXXXX)"
(umask 077; openssl ec -in key.pem -noout -text | sed -n '/priv:/,/pub:/p' | sed '1d;$d' | tr -d ' :\n' > "${KEY_FILE}")

# Log in, selecting the ECDSA P-384 algorithm explicitly
mcp-publisher login dns --algorithm ecdsap384 --domain=example.com --private-key-file "${KEY_FILE}"
```

**Setup:** (for Google KMS signing)

This requires the [gcloud CLI](https://cloud.google.com/sdk/docs/install).

```bash
# log in and set default project
gcloud auth login
gcloud config set project myproject

# Create a keyring in your project
gcloud kms keyrings create mykeyring --location global

# Create an Ed25519 signing key
gcloud kms keys create mykey --default-algorithm=ec-sign-ed25519 --purpose=asymmetric-signing --keyring=mykeyring --location=global

# Enable Application Default Credentials (ADC) so the publisher tool can sign
gcloud auth application-default login

# Print the public record
mcp-publisher login dns google-kms --print-record --resource=projects/myproject/locations/global/keyRings/mykeyring/cryptoKeys/mykey/cryptoKeyVersions/1

# Add the printed line as the TXT value
# example.com. IN TXT "v=MCPv1; k=ed25519; p=PUBLIC_KEY"

# Log in once the record is visible
mcp-publisher login dns google-kms --domain=example.com --resource=projects/myproject/locations/global/keyRings/mykeyring/cryptoKeys/mykey/cryptoKeyVersions/1
```

**Setup:** (for Azure Key Vault signing)

This requires the [Azure CLI](https://learn.microsoft.com/en-us/cli/azure/install-azure-cli?view=azure-cli-latest).

```bash
# log in and set default subscription
az login
az account set --subscription "My Subscription (name or ID)"

# Create a resource group
az group create --location westus --resource-group MyResourceGroup

# Create a Key Vault
az keyvault create --name MyKeyVault --location westus --resource-group MyResourceGroup

# Create an ECDSA P-384 signing key
az keyvault key create --name MyKey --vault-name MyKeyVault --curve P-384

# Print the public record
mcp-publisher login dns azure-key-vault --print-record --vault MyKeyVault --key MyKey

# Add the printed line as the TXT value
# example.com. IN TXT "v=MCPv1; k=ecdsap384; p=PUBLIC_KEY"

# Log in once the record is visible
mcp-publisher login dns azure-key-vault --domain=example.com --vault MyKeyVault --key MyKey
```

#### HTTP Verification
```bash
mcp-publisher login http --domain=example.com --private-key=HEX_KEY [--algorithm=ed25519|ecdsap384] [--registry=URL]
mcp-publisher login http --domain=example.com --private-key-file=PATH [--algorithm=ed25519|ecdsap384] [--registry=URL]
MCP_PRIVATE_KEY=HEX_KEY mcp-publisher login http --domain=example.com [--algorithm=ed25519|ecdsap384] [--registry=URL]
```
- Verifies domain ownership via HTTPS endpoint  
- Grants access to `com.example.*` namespaces
- Requires Ed25519 private key (64-character hex) or ECDSA P-384 private key (96-character hex)
  - `--algorithm` defaults to `ed25519`. **For an ECDSA P-384 key you must pass `--algorithm ecdsap384`**.
  - The key can come from `--private-key`, `--private-key-file` or `MCP_PRIVATE_KEY`, as for DNS verification.
  - The private key can be stored in a cloud signing provider like Google KMS or Azure Key Vault. Cloud providers derive the algorithm from the key itself, so `--algorithm` does not apply to them.

**Setup:** (for Ed25519, recommended)
```bash
# Generate keypair (same as DNS)
openssl genpkey -algorithm Ed25519 -out key.pem

# Host public key at:
# https://example.com/.well-known/mcp-registry-auth
# Content: v=MCPv1; k=ed25519; p=PUBLIC_KEY
```

**Setup:** (for ECDSA P-384)
```bash
# Generate keypair (same as DNS)
openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:secp384r1 -out key.pem

# Host public key at:
# https://example.com/.well-known/mcp-registry-auth
# Content: v=MCPv1; k=ecdsap384; p=PUBLIC_KEY

# Create a fresh private-key file (mktemp creates it with mode 0600)
KEY_FILE="$(mktemp ./mcp-key.XXXXXX)"
(umask 077; openssl ec -in key.pem -noout -text | sed -n '/priv:/,/pub:/p' | sed '1d;$d' | tr -d ' :\n' > "${KEY_FILE}")

# Log in, selecting the ECDSA P-384 algorithm explicitly
mcp-publisher login http --algorithm ecdsap384 --domain=example.com --private-key-file "${KEY_FILE}"
```

Cloud signing is also supported for HTTP authentication, similar to the DNS examples above. Just swap out the `dns` positional argument for `http`.

#### Anonymous (Testing)
```bash
mcp-publisher login none [--registry=URL]
```
- No authentication - for local testing only
- Only works with local registry instances

### `mcp-publisher validate`

Validate a `server.json` file without publishing.

**Usage:**
```bash
mcp-publisher validate [file] [--online | --offline]
```

**Arguments:**
- `file` - Path to server.json file (default: `./server.json`)

By default, the CLI sends the file to the configured registry for schema and semantic checks. This request is anonymous and does not contact upstream providers.

- Use `--offline` to run the CLI's copy of the schema and semantic checks without sending the file anywhere. Registry-specific limits and policy can differ.
- Use `--online` after logging in with publish permission for the namespace. The registry checks the submission without creating a version. This can contact external services and probe public URLs in the file.

```bash
mcp-publisher validate server.json --offline
mcp-publisher validate server.json --online
mcp-publisher publish server.json
```

Online validation checks package releases and ownership, including image labels, and compares MCPB checksums for complete downloads up to 16 MiB. It also checks configured malware policy, public GitHub repository metadata, website setup instructions and anonymous MCP discovery. The command exits unsuccessfully for errors and incomplete mandatory checks such as a rate-limited ownership lookup. Warnings and inconclusive optional checks let you continue. Review the field paths and guidance before publishing.

When you use `--online`, the registry can also show up to five sweep warnings about active versions of the same server. These can flag broken package references, repository moves or a possible replacement listing. Verify the affected version and the publisher's intent before changing an existing listing. These warnings do not block publication.

`publish` runs the registry checks again and displays diagnostics even on success. A preflight does not reserve a version. Providers, listings and advisories can change later, so scheduled sweeps still check published entries.

**Behavior:**
- Reports local schema and semantic issues together
- Validates JSON syntax and schema compliance
- Runs semantic validation (business logic checks)
- Checks for deprecated schema versions and provides migration guidance
- Includes detailed error locations with JSON paths (e.g., `packages[0].transport.url`)
- Shows validation issue type (json, schema, semantic, linter, online)
- Displays severity level (error, warning, info, inconclusive)
- Provides schema references showing which validation rule triggered each error

**Example output:**
```bash
$ mcp-publisher validate
✅ server.json is valid

$ mcp-publisher validate custom-server.json
❌ Validation failed with 2 issue(s):

1. [error] repository.url (schema)
   '' has invalid format 'uri'
   Reference: #/definitions/Repository/properties/url/format from: [#/definitions/ServerDetail]/properties/repository/[#/definitions/Repository]/properties/url/format

2. [error] name (semantic)
   server name must be in format 'dns-namespace/name'
   Reference: invalid-server-name
```

### `mcp-publisher publish`

Publish server to the registry.

For detailed guidance on the publishing process, see the [publishing guide](../../modelcontextprotocol-io/quickstart.mdx).

**Usage:**
```bash
mcp-publisher publish [PATH]
```

**Options:**
- `PATH` - Path to server.json (default: `./server.json`)

**Process:**
1. Validates `server.json` against schema
2. Publishes the `server.json` to the registry server URL specified in the login token
3. Server: Verifies package ownership (see [Official Registry Requirements](../server-json/official-registry-requirements.md))
4. Server: Checks namespace authentication
5. Server: Publishes to registry

**Example:**
```bash
# Basic publish
mcp-publisher publish

# Custom file location  
mcp-publisher publish ./config/server.json
```

### `mcp-publisher status`

Update the lifecycle status of a published server.

**Usage:**
```bash
mcp-publisher status --status <active|deprecated|deleted> [flags] <server-name> [version]
```

**Flags:**
- `--status` (required) - New status: `active`, `deprecated`, or `deleted`
- `--message` - Optional message explaining the status change (not allowed when status is `active`)
- `--all-versions` - Apply the status change to every version. Upgrade the publisher before using this flag with a paginated registry. The official registry rejects incomplete previews from older clients when the history exceeds 100 versions.
- `--yes`, `-y` - Skip confirmation prompt (only applies when using `--all-versions`)

**Arguments:**
- `server-name` - Full server name (e.g., `io.github.user/my-server`)
- `version` - Server version to update (required unless `--all-versions` is set)

**Status Values:**
- `active` - Server is active and visible in default listings
- `deprecated` - Server is deprecated but still visible with a warning message
- `deleted` - Server is hidden from default listings

**Examples:**
```bash
# Deprecate a specific version
mcp-publisher status --status deprecated --message "Please upgrade to 2.0.0" \
  io.github.user/my-server 1.0.0

# Delete a version with security issues
mcp-publisher status --status deleted --message "Critical security vulnerability" \
  io.github.user/my-server 1.0.0

# Restore a version to active
mcp-publisher status --status active io.github.user/my-server 1.0.0

# Deprecate all versions at once
mcp-publisher status --status deprecated --all-versions --message "Project archived" \
  io.github.user/my-server
```

**Requirements:**
- Must be logged in with `publish` or `edit` permission for the server namespace

### `mcp-publisher logout`

Clear stored authentication credentials.

**Usage:**
```bash
mcp-publisher logout
```

**Behavior:**
- Removes `~/.config/mcp-publisher/token.json`
- Also cleans up legacy token files (`~/.mcp_publisher_token`, `.mcpregistry_*`)
- Does not revoke tokens on server side

## Configuration

### Token Storage
Authentication tokens are stored in `~/.config/mcp-publisher/token.json` as JSON:
```json
{
  "token": "jwt-token-here",
  "method": "github",
  "registry": "https://registry.modelcontextprotocol.io"
}
```

> **Note:** Tokens were previously stored in `~/.mcp_publisher_token`. If you are upgrading, run `mcp-publisher logout` followed by `mcp-publisher login` to migrate to the new location.
