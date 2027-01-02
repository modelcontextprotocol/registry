# Rolling out registry-bound domain login

1. Set `MCP_REGISTRY_DOMAIN_AUTH_URL` to the canonical public base URL on every replica. Use HTTPS in production and a distinct URL for each deployment. The hosted stacks supply their respective URLs. Leave `MCP_REGISTRY_REQUIRE_BOUND_DOMAIN_PROOFS=false` for the migration. Deploy the server first. An unconfigured server continues to support legacy clients only.
2. Upgrade publishers to v1.8.59 or later only after every replica (v1.8.58 or later) has `MCP_REGISTRY_DOMAIN_AUTH_URL` configured. Starting in v1.8.59, `mcp-publisher` signs registry-bound proofs by default and refuses login redirects. Keep legacy verification enabled until publishers, including pinned CI binaries, have migrated. Test DNS and HTTP login using the canonical URL. Check successful legacy use by counting the `domain-auth: accepted legacy` log messages. They include the method only. Set a cutover date with publishers, allowing for infrequent jobs. Never silently retry with an older proof.
3. After migration, set `MCP_REGISTRY_REQUIRE_BOUND_DOMAIN_PROOFS=true` on all replicas (hosted Pulumi setting `mcp-registry:requireBoundDomainProofs`). Verify that both API versions reject legacy requests and accept current clients. The protection is incomplete while any replica still accepts legacy proofs. Reverting the setting restores legacy access and its associated risk. Existing tokens retain their normal expiry. Rolling back to a server that only accepts timestamps would break upgraded publishers.

## Wire format

The existing `domain`, `timestamp` and `signed_timestamp` fields stay in place.
For v2 the signature field contains `v2:` followed by the hex signature. The signed
UTF-8 message has five lines joined with a single LF and no final newline.

1. `mcp-registry-domain-v2`
2. Registry base URL with lowercase scheme and host, default port removed, escaped path preserved and trailing slashes removed
3. `dns` or `http` as selected by the endpoint
4. Exact submitted domain
5. Exact RFC3339 timestamp

The verifier takes the registry URL from configuration. Request headers do not
select the destination. The existing 15-second clock tolerance still applies.
This proof scopes login to one context. It does not provide single-use semantics
within that context. Keep traffic encrypted and never log proofs.
