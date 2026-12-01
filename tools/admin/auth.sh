#!/bin/bash
# Simple OIDC authentication helper using gcloud

set -euo pipefail

REGISTRY_URL="${REGISTRY_URL:-https://registry.modelcontextprotocol.io}"
REGISTRY_URL="${REGISTRY_URL%/}"

ADMIN_SERVICE_ACCOUNT="${ADMIN_SERVICE_ACCOUNT:-}"
ADMIN_AUDIENCE="${ADMIN_AUDIENCE:-}"

# Keep these accounts in step with mcp-registry:adminServiceAccount in deploy/
case "$REGISTRY_URL" in
    https://registry.modelcontextprotocol.io | https://prod.registry.modelcontextprotocol.io)
        : "${ADMIN_SERVICE_ACCOUNT:=registry-admin@mcp-registry-prod.iam.gserviceaccount.com}"
        : "${ADMIN_AUDIENCE:=https://registry.modelcontextprotocol.io}"
        ;;
    https://staging.registry.modelcontextprotocol.io)
        : "${ADMIN_SERVICE_ACCOUNT:=registry-admin@mcp-registry-staging.iam.gserviceaccount.com}"
        ;;
esac

if ! gcloud projects list &> /dev/null; then
    gcloud auth login >&2
fi

if [ -n "$ADMIN_SERVICE_ACCOUNT" ]; then
    # Get an identity token for the admin service account, valid only for this registry
    OIDC_TOKEN=$(gcloud auth print-identity-token \
      --impersonate-service-account="$ADMIN_SERVICE_ACCOUNT" \
      --audiences="${ADMIN_AUDIENCE:-$REGISTRY_URL}" \
      --include-email)
else
    # Registries without an admin service account, such as local ones
    OIDC_TOKEN=$(gcloud auth print-identity-token)
fi

# Exchange for registry token
RESPONSE=$(curl -sS -X POST "${REGISTRY_URL}/v0/auth/oidc" \
  -H "Content-Type: application/json" \
  -d "{\"oidc_token\": \"${OIDC_TOKEN}\"}")

# Check if successful
if ! REGISTRY_TOKEN=$(printf '%s\n' "$RESPONSE" | jq -r '.registry_token // empty' 2>/dev/null); then
    REGISTRY_TOKEN=""
fi

if [ -z "$REGISTRY_TOKEN" ]; then
    echo "Error: Authentication failed" >&2
    if ! printf '%s\n' "$RESPONSE" | jq '.' >&2 2>/dev/null; then
        printf '%s\n' "$RESPONSE" >&2
    fi
    exit 1
fi

# Output the export command
echo "# Successfully authenticated! Now run this to use your token:" >&2
echo "export REGISTRY_TOKEN='${REGISTRY_TOKEN}'"
