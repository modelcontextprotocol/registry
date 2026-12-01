#!/bin/bash
# Signs in as a registry admin: with GitHub where it is set up, otherwise with gcloud

set -euo pipefail

REGISTRY_URL="${REGISTRY_URL:-https://registry.modelcontextprotocol.io}"
REGISTRY_URL="${REGISTRY_URL%/}"

TOOLS_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

lower() {
    printf '%s' "$1" | tr '[:upper:]' '[:lower:]'
}

# For our registries, the GitHub app comes from this checkout and never from
# the server, so another server can't ask for a code that works on ours.
stack_client_id() {
    local file="$TOOLS_DIR/../../deploy/Pulumi.$1.yaml" line id
    line=$(grep -E '^ *mcp-registry:githubAdminClientId:' "$file") || { [ -r "$file" ] && return 0; return 1; }
    # As in the deploy code, an empty value means that GitHub sign-in is off
    if printf '%s\n' "$line" | grep -qE ":githubAdminClientId: *(\"\"|'')( +#.*)?\$"; then
        return 0
    fi
    id=$(printf '%s\n' "$line" | sed -nE "s/^[^:]*:[^:]*: *[\"']?([A-Za-z0-9._-]+)[\"']? *(#.*)?\$/\1/p")
    if [ -z "$id" ]; then
        echo "Error: can't read githubAdminClientId in ${file}" >&2
        return 1
    fi
    printf '%s' "$id"
}
PROD_ID=$(stack_client_id gcpProd)
STAGING_ID=$(stack_client_id gcpStaging)

GOOGLE=false
case "$REGISTRY_URL" in
    https://registry.modelcontextprotocol.io | https://prod.registry.modelcontextprotocol.io)
        CLIENT_ID="$PROD_ID"
        GOOGLE=true
        ;;
    https://staging.registry.modelcontextprotocol.io)
        CLIENT_ID="$STAGING_ID"
        GOOGLE=true
        ;;
    *)
        # Letters, digits, dots and hyphens only, so the host can't be disguised
        if ! [[ "$REGISTRY_URL" =~ ^(https?)://([A-Za-z0-9.-]+)(:[0-9]+)?$ ]]; then
            echo "Error: REGISTRY_URL must look like https://host or https://host:port" >&2
            exit 1
        fi
        HOST=$(lower "${BASH_REMATCH[2]}")
        case "$HOST" in
            localhost | 127.0.0.1) GOOGLE=true ;;
            modelcontextprotocol.io* | *.modelcontextprotocol.io*)
                echo "Error: use the registry's exact URL, such as https://registry.modelcontextprotocol.io" >&2
                exit 1
                ;;
            *)
                if [ "${BASH_REMATCH[1]}" != https ]; then
                    echo "Error: REGISTRY_URL must use https" >&2
                    exit 1
                fi
                ;;
        esac
        CLIENT_ID="${GITHUB_ADMIN_CLIENT_ID:-}"
        if [ -n "$CLIENT_ID" ]; then
            if ! [[ "$CLIENT_ID" =~ ^[A-Za-z0-9._-]+$ ]]; then
                echo "Error: GITHUB_ADMIN_CLIENT_ID is not a client ID" >&2
                exit 1
            fi
            # Ignore case, in case GitHub does
            LOWER_ID=$(lower "$CLIENT_ID")
            if [ "$LOWER_ID" = "$(lower "$PROD_ID")" ] || [ "$LOWER_ID" = "$(lower "$STAGING_ID")" ]; then
                echo "Error: GITHUB_ADMIN_CLIENT_ID is for another registry" >&2
                exit 1
            fi
        fi
        ;;
esac

if [ -n "$CLIENT_ID" ]; then
    ENDPOINT=github-admin
    BODY=$(python3 "$TOOLS_DIR/github-login.py" "$CLIENT_ID")
elif [ "$GOOGLE" = true ]; then
    ENDPOINT=oidc
    if ! gcloud projects list &> /dev/null; then
        gcloud auth login >&2
    fi
    TOKEN=$(gcloud auth print-identity-token)
    BODY=$(printf '%s' "$TOKEN" | jq -Rs '{oidc_token: .}')
else
    # Our registries accept gcloud's tokens, so don't give one to another server
    echo "Error: set GITHUB_ADMIN_CLIENT_ID for ${REGISTRY_URL}" >&2
    exit 1
fi

# Exchange for registry token
RESPONSE=$(printf '%s' "$BODY" | curl -sS -X POST "${REGISTRY_URL}/v0/auth/${ENDPOINT}" \
  -H "Content-Type: application/json" --data-binary @-)

# Check if successful
if ! REGISTRY_TOKEN=$(printf '%s\n' "$RESPONSE" | jq -r '.registry_token // empty' 2>/dev/null); then
    REGISTRY_TOKEN=""
fi

# The output is run as a command, so only accept the characters of a JWT
if ! [[ "$REGISTRY_TOKEN" =~ ^[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$ ]]; then
    echo "Error: Authentication failed" >&2
    if ! printf '%s\n' "$RESPONSE" | jq '.' >&2 2>/dev/null; then
        printf '%s\n' "$RESPONSE" >&2
    fi
    exit 1
fi

# Output the export command
echo "# Successfully authenticated! Now run this to use your token:" >&2
echo "export REGISTRY_TOKEN='${REGISTRY_TOKEN}'"
