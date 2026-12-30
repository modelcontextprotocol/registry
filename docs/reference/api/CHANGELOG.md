# Registry API Changelog

Changes to the REST API endpoints and responses.

## Unreleased

### ⚠️ BREAKING CHANGES

#### Server version history is paginated

Both `/v0` and `/v0.1` return up to 100 versions per request, newest first. Clients that previously read the entire history in one response must follow `metadata.nextCursor` until it is absent. Pass the cursor unchanged as a URL-encoded query parameter. Keep the same server name and `include_deleted` setting. Each response reports its own `metadata.count`.

Upgrade `mcp-publisher` before using `status --all-versions` on a long history. To prevent a partial preview, a first request with `include_deleted=true` that omits `limit` returns HTTP 422 when more than 100 versions exist. Set `limit=100` and follow each page. The bulk status operation itself still applies to every version.

#### Remote URLs may be shared across server names

The official registry no longer rejects publishing, admin metadata edits, or restoring deleted versions because another server name references the same remote URL. This applies to both `/v0` and `/v0.1`. Namespace authorization, remote URL validation, and uniqueness of server name/version pairs remain unchanged. Existing records and API response schemas are unchanged; no data migration is required.

**Downstream compatibility:** This relaxes a previously documented publishing restriction and changes the guarantee that a remote URL belongs to only one server name. Consumers that index records by remote URL or select a single canonical listing from a URL must support multiple matching server names. Identify records by server name and version (and registry when combining sources), and preserve each listing's metadata and configuration separately. A shared URL does not establish ownership or endorsement.

Operators should communicate this change to downstream consumers before rollout. Re-enabling the restriction after shared URLs have been published could block subsequent publications, edits, or restores for those servers.

### Added

#### Server Status Management Endpoints

New endpoints for managing server lifecycle status:

- `PATCH /v0/servers/{serverName}/versions/{version}/status` - Update status of a specific server version
- `PATCH /v0/servers/{serverName}/status` - Update status of all versions of a server in a single transaction

**Status values:**
- `active` - Server is active and visible in default listings
- `deprecated` - Server is deprecated but still visible with a warning message
- `deleted` - Server is hidden from default listings

**Authentication:** Requires `publish` or `edit` permission for the server namespace.

#### New Response Fields

New fields added to `_meta["io.modelcontextprotocol.registry/official"]` (RegistryExtensions):

- `statusChangedAt` - Timestamp when the server status was last changed
- `statusMessage` - Optional message explaining status change (e.g., deprecation reason, migration guidance)

#### Server Filtering Enhancements

New `include_deleted` query parameter added to multiple endpoints:

- `GET /v0/servers` - Include deleted servers in list results (default: `false`, automatically `true` when `updated_since` is provided)
- `GET /v0/servers/{serverName}/versions/{version}` - Include deleted servers in detail results (default: `false`)
- `GET /v0/servers/{serverName}/versions` - Include deleted servers in version history (default: `false`)

#### Malware check on publish and edit

The official registry now checks the packages in `POST /publish` and `PUT /servers/{serverName}/versions/{version}` against the malware records (`MAL-*`) of [OSV.dev](https://osv.dev). A package matches when a record lists it at exactly the version named: the record names that version, or names no versions because every release is malware. This applies to npm, PyPI, NuGet and Cargo packages on both `/v0` and `/v0.1`; OCI images and MCPB bundles are not covered by OSV.

The check starts in report mode: a match is logged for the maintainers and the request succeeds as before. Once it is set to enforce, a match is refused with `400`, and the error names the package and links to the OSV record. Operators choose with `MCP_REGISTRY_MALWARE_CHECK_MODE` (`report`, `enforce` or `off`).

Ordinary vulnerabilities (CVE, GHSA) are not a match. Status changes, including taking a version down, are not checked. If OSV cannot be reached the request proceeds as before. Request and response schemas are unchanged.

#### npm dist-tags are refused as package versions

An npm package `version` that is a dist-tag, such as `next` or `beta`, is now refused with `400` on publish and edit; the error gives the version the tag points at. A package version was already required to be a specific version (`latest` and ranges are refused), but npm resolved other tags, so they passed. A tag can be moved to another release after publishing, and an entry that names one cannot be checked against malware records. Existing entries are unchanged.

## 2025-10-17

### Added

#### API Versioning - v0.1 Introduction

Introduced `/v0.1/` as a stable API version while `/v0/` continues as the development version.

**New version paths:**
- All `/v0/` endpoints are now also available at `/v0.1/`
- Both versions currently share identical behavior
- `/v0/` will continue to evolve with additive changes (new optional fields, new endpoints)
- `/v0.1/` will remain stable with only additive, backward-compatible changes
- Both versions will be maintained until a future v1.0 release

**Migration guidance:**
- Production applications should consider using `/v0.1/` for stability
- Development and testing can continue using `/v0/` for latest features
- No immediate action required - `/v0/` remains fully supported

### ⚠️ BREAKING CHANGES

#### Endpoint Simplification

Removed redundant endpoint to simplify API surface and reduce implementation burden for subregistries.

**Removed endpoints:**
- `GET /v0/servers/{serverName}` - Use `GET /v0/servers/{serverName}/versions/latest` instead

## 2025-09-29

### ⚠️ BREAKING CHANGES

#### API Endpoint Restructuring

API endpoints updated to use server names instead of server IDs for better usability.

**Changed endpoints:**
- `GET /v0/servers/{server_id}` → `GET /v0/servers/{serverName}`
- `GET /v0/servers/{server_id}/versions` → `GET /v0/servers/{serverName}/versions`

**New endpoints:**
- `GET /v0/servers/{serverName}/versions/{version}` - Get specific server version
- `PUT /v0/servers/{serverName}/versions/{version}` - Edit server version (admin only)

**Response format changes:**
- Introduced `ServerResponse` schema separating server data from registry metadata
- Moved `status` field from server data to `_meta.io.modelcontextprotocol.registry/official`
- Removed `io.modelcontextprotocol.registry/official` metadata from `ServerDetail` schema

### Changed
- OpenAPI spec version: `2025-09-16` → `2025-09-29`

## 2025-09-16

### ⚠️ BREAKING CHANGES

#### Server ID Endpoints ([#396](https://github.com/modelcontextprotocol/registry/issues/396))

API endpoints updated for consistent server identification across versions.

**Problem:** Each server version had a unique ID, preventing version history tracking and server renaming.

**Solution:** Introduced consistent server identification across versions.

**Changed endpoints:**
- `GET /v0/servers/{id}` → `GET /v0/servers/{server_id}`

**New endpoints:**
- `GET /v0/servers/{server_id}/versions` - List all versions of a server
- `GET /v0/servers/{server_id}?version=1.0.0` - Get specific version

**Changed response metadata:**
- `_meta.*.id` → `_meta.*.serverId`
- Added: `_meta.*.versionId`

#### Migration Examples

**Old Structure:**
```json
{
  "_meta": {
    "io.modelcontextprotocol.registry/official": {
      "id": "550e8400-e29b-41d4-a716-446655440000",
      "published_at": "2024-01-01T00:00:00Z",
      "is_latest": true
    }
  }
}
```

**New Structure:**
```json
{
  "_meta": {
    "io.modelcontextprotocol.registry/official": {
      "serverId": "550e8400-e29b-41d4-a716-446655440000",
      "versionId": "773f9b2e-1a47-4c8d-b5e6-2f8d9c4a7b3e",
      "published_at": "2024-01-01T00:00:00Z",
      "is_latest": true
    }
  }
}
```

#### Migration Checklist for API Consumers

- [ ] Update API endpoint URLs from `/v0/servers/{id}` to `/v0/servers/{server_id}`
- [ ] Update code reading registry metadata from `id` to `serverId`/`versionId`
- [ ] Add support for new `/v0/servers/{server_id}/versions` endpoint if needed
- [ ] Update JSON parsing to expect camelCase field names
- [ ] Test with new API responses

### Changed
- OpenAPI spec version: `2025-07-09` → `2025-09-16`

## 2025-07-09

Initial release of the Registry API.
