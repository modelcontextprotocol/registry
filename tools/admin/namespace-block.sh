#!/usr/bin/env bash
# Manage live publisher namespace blocks with a registry admin token.
set -euo pipefail

usage() {
    echo "Usage: $0 list | block NAMESPACE | unblock NAMESPACE" >&2
    exit 2
}

endpoint="${REGISTRY_URL:-https://registry.modelcontextprotocol.io}/v0.1/admin/namespace-blocks"
case "${1:-}" in
    list)
        [[ $# == 1 ]] || usage
        method=GET
        ;;
    block|unblock)
        [[ $# == 2 && $2 =~ ^[[:alnum:]][[:alnum:].-]*$ ]] || usage
        endpoint="$endpoint/$2"
        if [[ $1 == block ]]; then
            method=PUT
        else
            method=DELETE
        fi
        ;;
    *) usage ;;
esac

: "${REGISTRY_TOKEN:?Sign in with tools/admin/auth.sh and export REGISTRY_TOKEN}"
curl --silent --show-error --fail-with-body --request "$method" \
    --header "X-Moderation-Reason: ${MODERATION_REASON:-}" \
    --header "Authorization: Bearer $REGISTRY_TOKEN" "$endpoint"
case "$method" in
    PUT) echo "Blocked $2" ;;
    DELETE) echo "Unblocked $2" ;;
esac
