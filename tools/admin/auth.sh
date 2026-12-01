#!/bin/bash
# Signs in as a registry admin: with GitHub where it is set up, otherwise with gcloud

set -euo pipefail

REGISTRY_URL="${REGISTRY_URL:-https://registry.modelcontextprotocol.io}"
REGISTRY_URL="${REGISTRY_URL%/}"

# For our registries, the GitHub app comes from this checkout and never from
# the server, so another server can't ask for a token that works on ours.
stack_client_id() {
    sed -n 's/^  mcp-registry:githubAdminClientId: *\([A-Za-z0-9._-]*\).*$/\1/p' \
      "$(dirname "${BASH_SOURCE[0]}")/../../deploy/Pulumi.$1.yaml"
}

case "$REGISTRY_URL" in
    https://registry.modelcontextprotocol.io | https://prod.registry.modelcontextprotocol.io)
        CLIENT_ID=$(stack_client_id gcpProd) ;;
    https://staging.registry.modelcontextprotocol.io)
        CLIENT_ID=$(stack_client_id gcpStaging) ;;
    *)
        CLIENT_ID="${GITHUB_ADMIN_CLIENT_ID:-}" ;;
esac

# Each step returns on failure, because set -e is off inside $(...)
github_token() {
    local device code interval reply token error
    device=$(curl -sS -X POST https://github.com/login/device/code \
      -H "Accept: application/json" \
      --data-urlencode "client_id=${CLIENT_ID}") || return 1
    if ! code=$(printf '%s\n' "$device" | jq -er '.device_code' 2>/dev/null); then
        echo "Error: GitHub sign-in could not start: $(printf '%s\n' "$device" | jq -r '.error_description // .error // "unexpected response"' 2>/dev/null)" >&2
        return 1
    fi
    interval=$(printf '%s\n' "$device" | jq -er '.interval // 5') || return 1
    printf '%s\n' "$device" | jq -er '"Open \(.verification_uri) and enter the code \(.user_code)"' >&2 || return 1

    while true; do
        sleep "$interval" || return 1
        # The device code goes through stdin to keep it out of process listings
        reply=$(printf '%s' "$code" | curl -sS -X POST https://github.com/login/oauth/access_token \
          -H "Accept: application/json" \
          --data-urlencode "client_id=${CLIENT_ID}" \
          --data-urlencode "device_code@-" \
          --data-urlencode "grant_type=urn:ietf:params:oauth:grant-type:device_code") || reply=""
        token=$(printf '%s\n' "$reply" | jq -r '.access_token // empty' 2>/dev/null) || token=""
        if [ -n "$token" ]; then
            printf '%s' "$token"
            return
        fi
        # Keep trying after a failed request. GitHub ends the wait when the code expires.
        error=$(printf '%s\n' "$reply" | jq -r '.error // empty' 2>/dev/null) || error=""
        case "$error" in
            "" | authorization_pending) ;;
            slow_down) interval=$((interval + 5)) ;;
            *) echo "Error: GitHub sign-in failed: ${error}" >&2; return 1 ;;
        esac
    done
}

if [ -n "$CLIENT_ID" ]; then
    TOKEN=$(github_token)
    ENDPOINT=github-admin
    FIELD=github_token
else
    if ! gcloud projects list &> /dev/null; then
        gcloud auth login >&2
    fi
    TOKEN=$(gcloud auth print-identity-token)
    ENDPOINT=oidc
    FIELD=oidc_token
fi

# Exchange for registry token
RESPONSE=$(printf '%s' "$TOKEN" | jq -Rs --arg field "$FIELD" '{($field): .}' | \
  curl -sS -X POST "${REGISTRY_URL}/v0/auth/${ENDPOINT}" \
  -H "Content-Type: application/json" --data-binary @-)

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
