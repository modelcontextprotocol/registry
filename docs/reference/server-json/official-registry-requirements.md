# Official Registry Server.json Requirements

This document describes the additional requirements and validation rules that apply when publishing to the official MCP Registry at `registry.modelcontextprotocol.io`.

For step-by-step publishing instructions, see the [publishing guide](../../modelcontextprotocol-io/quickstart.mdx).

## Overview

While the [generic server.json format](./generic-server-json.md) defines the base specification, the official registry enforces additional validation to ensure:

- **Namespace authentication** - Servers are published under appropriate namespaces
- **Package ownership verification** - Publishers actually control referenced packages
- **Restricted registry base urls** - Packages are from trusted public registries
- **`_meta` namespace restrictions** - Restricted to `publisher` key only

## Installation or connection information

Each published version and each full edit must provide at least one package in `packages`, one endpoint in `remotes`, or an HTTPS `websiteUrl`. For an embedded server or one that requires manual setup, both arrays may be omitted. Use `websiteUrl` to point users to instructions for enabling or connecting to the server. See the [custom installation example](./generic-server-json.md#server-with-custom-installation-path).

## Size limits for publishing and editing

A submitted server version may use up to 131,072 bytes (128 KiB). The registry measures the compact JSON encoding of the decoded `ServerJSON`, including publisher-provided metadata and JSON escaping. Request whitespace and registry-managed response metadata are outside this measurement.

Each string in `packages` and `remotes` may use up to 4,096 UTF-8 bytes before JSON escaping. This includes transport URLs, header and environment inputs, package and runtime arguments, variable names and definitions, and individual choices. Existing field-specific limits and the 4,096-byte limit on the entire publisher-provided extension also apply.

These limits apply to publish and full edit requests even when external registry validation is disabled. Existing versions remain readable under their usual visibility rules. A full edit of an oversized version must bring the submitted record within both limits. Status-only updates, including moderation, can still operate on the stored version.

## Namespace Authentication

Publishers must prove ownership of their namespace. For example to publish to `com.example/server`, the publisher must prove they own the `example.com` domain.

See the [publishing guide](../../modelcontextprotocol-io/quickstart.mdx) for authentication details for GitHub and domain namespaces.

## Package Ownership Verification

All packages must include metadata proving the publisher owns them. This prevents impersonation and ensures authenticity (see more reasoning in [#96](https://github.com/modelcontextprotocol/registry/issues/96)).

For detailed verification requirements for each registry type, see [package types](../../modelcontextprotocol-io/package-types.mdx), which has an "Ownership Verification" section per registry.

## Restricted Registry Base URLs

Only trusted public registries are supported. Private registries and alternative mirrors are not allowed.

**Supported registries:**
- **NPM**: `https://registry.npmjs.org` only
- **PyPI**: `https://pypi.org` only
- **NuGet**: `https://api.nuget.org/v3/index.json` only
- **Cargo**: `https://crates.io` only
- **Docker/OCI**:
  - Docker Hub (`docker.io`)
  - GitHub Container Registry (`ghcr.io`)
  - Quay.io (`quay.io`)
  - Google Artifact Registry (`*.pkg.dev`)
  - Azure Container Registry (`*.azurecr.io`)
  - Microsoft Container Registry (`mcr.microsoft.com`)
- **MCPB**: `https://github.com` releases and `https://gitlab.com` releases only

## `_meta` Namespace Restrictions

The `_meta` field in `server.json` allows publishers to include custom metadata alongside their server definitions.

### Publisher-Provided Metadata

When publishing to the official registry, **only data under the specific key `io.modelcontextprotocol.registry/publisher-provided` will be preserved**. Any other keys in the `_meta` object are silently dropped during publishing and will not be stored or returned by the registry.

**Example:**

```jsonc
{
  "_meta": {
    "io.modelcontextprotocol.registry/publisher-provided": {
      "tool": "ci-publisher",
      "version": "1.0.0",
      "custom_data": "your data here"
    },
    "some.other.key": {
      // This will be dropped and not preserved
    }
  }
}
```

**Size limit:** The publisher-provided extension is limited to 4KB (4096 bytes) of JSON. If the marshaled JSON exceeds this limit, publishing will fail with an error indicating the actual size.

#### Recommended: Namespaced Subkeys

When your `publisher-provided` metadata gets large or comes from multiple sources (e.g. GitHub-specific hints alongside your own CI tool's metadata), grouping keys under reverse-DNS subkeys is a useful convention to avoid accidental collisions:

```jsonc
{
  "_meta": {
    "io.modelcontextprotocol.registry/publisher-provided": {
      "com.github": {
        "serverDisplayName": "My Server"
      },
      "io.example.ci-publisher": {
        "tool": "ci-publisher",
        "version": "1.0.0"
      }
    }
  }
}
```

This is **not enforced**; flat keys work fine for simple cases, and existing examples in this repo use the flat form. Use the namespaced form when organizing metadata from more than one source.

### Security Scan Receipts

The `io.modelcontextprotocol.registry/security-scan` extension defines a scanner-neutral, evidence-scoped receipt shape (see the [format specification](./generic-server-json.md#security-scan-receipts-iomodelcontextprotocolregistrysecurity-scan)). It is defined at the format level so any registry or client can read and verify receipts.

Today the official registry preserves only the `io.modelcontextprotocol.registry/publisher-provided` key, so a **publisher-asserted** scan receipt (`"attestation": "publisher-asserted"`) is carried by nesting it under `publisher-provided`, where it counts against the 4KB limit like any other publisher metadata. Receipts with `"attestation": "registry-attested"` or `"third-party-attested"` are not yet produced or stored by the official registry; those values are reserved for when registry- or third-party-attested receipts are supported.

When publishing to the official registry, nest the receipt array under `publisher-provided`:

```jsonc
{
  "_meta": {
    "io.modelcontextprotocol.registry/publisher-provided": {
      "io.modelcontextprotocol.registry/security-scan": [
        {
          "scanner": "example-scanner",
          "scanner_version": "1.2.3",
          "scanned_artifact_digest": "sha256:...",
          "scan_scope": ["dependency", "package"],
          "verdict": "clean",
          "scanned_at": "2026-06-28T00:00:00Z",
          "attestation": "publisher-asserted"
        }
      ]
    }
  }
}
```

Regardless of where a receipt is stored, the client invariant holds: do not render `clean` unless the receipt's `scanned_artifact_digest` binds to the current package or artifact and the displayed claim names the covered `scan_scope`.

### Registry API Metadata vs server.json Metadata

The `_meta` field in `server.json` is **different** from the `_meta` field returned in registry API responses:

- **In `server.json`**: The `_meta` field contains publisher-provided custom metadata under `io.modelcontextprotocol.registry/publisher-provided`
- **In API responses**: The `_meta` field is returned as a separate property at the response level (not inside `server.json`) and contains registry-managed metadata like:
  - `status`: Server lifecycle status (active, deprecated, deleted)
  - `publishedAt`: When the server was first published
  - `updatedAt`: When the server was last updated
  - `isLatest`: Whether this is the latest version. Deprecation does not, by itself, remove this flag; clients must check `status` separately to determine whether the version is active.

**Example: What you publish (server.json)**

```jsonc
{
  "name": "io.github.example/my-server",
  "version": "1.0.0",
  "description": "My MCP server",
  // ... other fields ...
  "_meta": {
    "io.modelcontextprotocol.registry/publisher-provided": {
      "tool": "ci-publisher",
      "version": "2.0.0"
    }
  }
}
```

**Example: What the registry API returns**

```jsonc
{
  "server": {
    "name": "io.github.example/my-server",
    "version": "1.0.0",
    "description": "My MCP server",
    // ... other fields ...
    "_meta": {
      "io.modelcontextprotocol.registry/publisher-provided": {
        "tool": "ci-publisher",
        "version": "2.0.0"
      }
    }
  },
  "_meta": {
    // Registry-managed metadata at response level
    "status": "active",
    "publishedAt": "2024-01-15T10:30:00Z",
    "updatedAt": "2024-01-15T10:30:00Z",
    "isLatest": true
  }
}
```

Notice how the registry API response has **two** `_meta` fields:
1. Inside the `server` object: Your publisher-provided metadata (preserved from server.json)
2. At the response level: Registry-managed metadata (automatically added by the registry)

Registry-managed metadata cannot be set or overridden by publishers. See the [API documentation](../api/generic-registry-api.md) for the complete response structure.
