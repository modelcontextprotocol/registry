# MCP Registry

The MCP registry provides MCP clients with a list of MCP servers, like an app store for MCP servers.

[**📤 Publish my MCP server**](docs/modelcontextprotocol-io/quickstart.mdx) | [**⚡️ Live API docs**](https://registry.modelcontextprotocol.io/docs) | [**👀 Ecosystem vision**](docs/design/ecosystem-vision.md) | 📖 **[Full documentation](./docs)**

## Development Status

**2025-10-24 update**: The Registry API has entered an **API freeze (v0.1)** 🎉. For the next month or more, the API will remain stable with no breaking changes, allowing integrators to confidently implement support. This freeze applies to v0.1 while development continues on v0. We'll use this period to validate the API in real-world integrations and gather feedback to shape v1 for general availability. Thank you to everyone for your contributions and patience—your involvement has been key to getting us here!

**2025-09-08 update**: The registry has launched in preview 🎉 ([announcement blog post](https://blog.modelcontextprotocol.io/posts/2025-09-08-mcp-registry-preview/)). While the system is now more stable, this is still a preview release and breaking changes or data resets may occur. A general availability (GA) release will follow later. We'd love your feedback in [GitHub discussions](https://github.com/modelcontextprotocol/registry/discussions/new?category=ideas) or in the [#registry-dev Discord](https://discord.com/channels/1358869848138059966/1369487942862504016) ([joining details here](https://modelcontextprotocol.io/community/communication)).

Registry Working Group:
- **Radoslav (Rado) Dimitrov** (Stacklok) [@rdimitrov](https://github.com/rdimitrov) - WG Lead
- **Tadas Antanavicius** (PulseMCP) [@tadasant](https://github.com/tadasant)
- **Bob Dickinson** (TeamSpark) [@BobDickinson](https://github.com/BobDickinson)
- **Preeti (Pree) Dewani** (Ravenmail) [@pree-dew](https://github.com/pree-dew)

## Contributing

We use multiple channels for collaboration - see [modelcontextprotocol.io/community/communication](https://modelcontextprotocol.io/community/communication).

Often (but not always) ideas flow through this pipeline:

- **[Discord](https://modelcontextprotocol.io/community/communication)** - Real-time community discussions
- **[Discussions](https://github.com/modelcontextprotocol/registry/discussions)** - Propose and discuss product/technical requirements
- **[Issues](https://github.com/modelcontextprotocol/registry/issues)** - Track well-scoped technical work  
- **[Pull Requests](https://github.com/modelcontextprotocol/registry/pulls)** - Contribute work towards issues

### Quick start:

#### Pre-requisites

- **Docker**
- **Go** - version per the `go` directive in [go.mod](./go.mod); the Go toolchain fetches it for you
- **ko** - Container image builder for Go ([installation instructions](https://ko.build/install/))
- **golangci-lint** - version per the `golangci-lint-action` pin in [ci.yml](./.github/workflows/ci.yml), so local lint matches CI

#### Running the server

```bash
# Start full development environment
make dev-compose
```

This starts the registry at [`localhost:8080`](http://localhost:8080) with PostgreSQL. The database uses ephemeral storage and is reset each time you restart the containers, ensuring a clean state for development and testing.

**Note:** The registry uses [ko](https://ko.build) to build container images. The `make dev-compose` command automatically builds the registry image with ko and loads it into your local Docker daemon before starting the services.

By default, the registry seeds from the production API with a filtered subset of servers (to keep startup fast). This ensures your local environment mirrors production behavior and all seed data passes validation. For offline development you can seed from a file without validation with `MCP_REGISTRY_SEED_FROM=data/seed.json MCP_REGISTRY_ENABLE_REGISTRY_VALIDATION=false make dev-compose`.

The setup can be configured with environment variables in [docker-compose.yml](./docker-compose.yml) - see [.env.example](./.env.example) for a reference.

<details>
<summary>Alternative: Running a pre-built Docker image</summary>

Pre-built Docker images are automatically published to GitHub Container Registry. Note that the image does not bundle PostgreSQL, so you need to run your own and point the registry at it via `MCP_REGISTRY_DATABASE_URL` (see [docker-compose.yml](./docker-compose.yml) for a working example):

```bash
# Run latest stable release
docker run -p 8080:8080 ghcr.io/modelcontextprotocol/registry:latest

# Run latest from main branch (continuous deployment)
docker run -p 8080:8080 ghcr.io/modelcontextprotocol/registry:main

# Run specific release version
docker run -p 8080:8080 ghcr.io/modelcontextprotocol/registry:v1.0.0

# Run development build from main branch
docker run -p 8080:8080 ghcr.io/modelcontextprotocol/registry:main-20250906-abc123d
```

**Available tags:** 
- **Releases**: `latest`, `v1.0.0`, `v1.1.0`, etc.
- **Continuous**: `main` (latest main branch build)
- **Development**: `main-<date>-<sha>` (specific commit builds)

</details>

#### Experimental AI Catalog

To try remote server discovery locally, start the registry with a small remote seed and the catalog enabled.

```bash
MCP_REGISTRY_ENABLE_AI_CATALOG=true \
MCP_REGISTRY_SEED_FROM='https://registry.modelcontextprotocol.io/v0/servers?version=latest&search=github/github-mcp-server' \
make dev-compose
```

In another terminal, inspect the first inline card.

```bash
curl -fsS --compressed http://localhost:8080/.well-known/ai-catalog.json | jq '.entries[0]'
```

The endpoint is disabled by default. It projects [AI Catalog v0.9](https://github.com/Agent-Card/ai-catalog/blob/v0.9.0/specification/ai-catalog.md) with one inline [MCP Server Card](https://github.com/modelcontextprotocol/ext-server-card/blob/28db12c9b4a379489d46e49bf1bd4a991f05c9b7/schema.ts) per server whose latest version is active and has remotes. The identifier is the registry name. A card includes all remote transports and omits local packages and registry metadata. The registry does not contact the remote servers or verify ownership of their URLs.

By default each process builds its own in-memory snapshot at startup and every 15 minutes. Hosted deployments can [share a snapshot through Cloud Storage](deploy/README.md#shared-ai-catalog). A failed refresh retries after one minute. If the uncompressed catalog exceeds 128 MiB, the refresh fails and preserves the previous snapshot. The endpoint returns HTTP 503 until the first successful build or if the last success is an hour old. Clients can cache responses for 60 seconds and revalidate with `If-None-Match` using the ETag for their chosen encoding.

#### Optional UI thumbnails

The Registry UI can display server icons from a read-only directory. The browser requests only same-origin PNGs. The API never fetches icons on a cache miss. Leave `MCP_REGISTRY_UI_ICONS_DIR` unset to disable thumbnail requests and the route.

1. Select and review records from `/v0.1/servers?version=latest`. Follow `metadata.nextCursor` for more pages. Save the selected response pages as consecutive JSON objects in `approved-pages.json`, retaining each record's official metadata.
2. Run the builder separately from the API, without credentials and with restricted network access. It contacts the selected publishers. Use a new directory for every run.

   ```bash
   go run ./cmd/registry-icons -out ./icons-next < approved-pages.json
   ```

3. Check the exit status and generated count before activating a snapshot. Individual downloads or decodes can fail. Keep the previous snapshot if a refresh fails or coverage drops unexpectedly.
4. Publish the directory atomically, preserving modification times. Mount it read-only on every replica, ensure the API user can read the files (created with mode `0600`), and set `MCP_REGISTRY_UI_ICONS_DIR` to its mounted path. Refresh daily and replace the whole snapshot to remove withdrawn icons.

The builder considers active latest records only. It accepts up to 10,000 distinct sources, taking the first 100 per host. It uses the hosted URL checks, requires HTTPS without redirects, and re-encodes PNG, JPEG and WebP images up to 512 KiB and 2048 pixels per side as PNGs up to 120 pixels per side. SVGs are skipped. The UI needs Web Crypto (HTTPS or localhost) to compute the thumbnail key. Files older than 48 hours are ignored and responses can be cached for five minutes. Cards remain usable without an icon.

#### Publishing a server

Publishing an MCP server does **not** happen through a pull request to this repository. Adding a `server.json`, a server directory, or an entry in `data/seed.json` will not publish or list your server, even if the PR is merged. Use the `mcp-publisher` CLI from your server's own project instead.

To publish a server, we've built a simple CLI. You can use it with:

```bash
# Build the latest CLI
make publisher

# Use it!
./bin/mcp-publisher --help
```

See [the publisher guide](./docs/modelcontextprotocol-io/quickstart.mdx) for more details.

#### Other commands

```bash
# Run lint, schema validation, and all tests
# Note: this also runs `make dev-down`, stopping any running dev-compose environment
make check
```

There are also a few more helpful commands for development. Run `make help` to learn more, or look in [Makefile](./Makefile).

<!--
For Claude and other AI tools: Always prefer make targets over custom commands where possible.
-->

## Architecture

### Project Structure

```
├── cmd/                     # Application entry points
│   ├── publisher/           # Server publishing tool
│   ├── registry/            # Registry API server
│   └── usage-collector/     # Daily usage collector for the hosted instance
├── data/                    # Seed data
├── deploy/                  # Deployment configuration (Pulumi)
├── docs/                    # Documentation
├── internal/                # Private application code
│   ├── api/                 # HTTP handlers and routing
│   ├── auth/                # Authentication (GitHub OAuth, JWT, namespace blocking)
│   ├── config/              # Configuration management
│   ├── database/            # Data persistence (PostgreSQL)
│   ├── importer/            # Seed data import
│   ├── malware/             # OSV.dev malware checks (on publish and the scheduled sweep)
│   ├── service/             # Business logic
│   ├── telemetry/           # Metrics and monitoring
│   ├── usage/               # Usage collection for the hosted instance
│   └── validators/          # Input validation
├── pkg/                     # Public packages
│   ├── api/                 # API types and structures
│   │   └── v0/              # Version 0 API types
│   └── model/               # Data models for server.json
├── scripts/                 # Development and testing scripts
├── tests/                   # Integration tests
└── tools/                   # CLI tools and utilities
    └── validate-*.sh        # Schema validation tools
```

### Authentication

Publishing supports multiple authentication methods:
- **GitHub OAuth** - For publishing by logging into GitHub
- **GitHub OIDC** - For publishing from GitHub Actions
- **DNS verification** - For proving ownership of a domain and its subdomains
- **HTTP verification** - For proving ownership of a domain

The registry validates namespace ownership when publishing. E.g. to publish...:
- `io.github.domdomegg/my-cool-mcp` you must login to GitHub as `domdomegg`, or be in a GitHub Action on domdomegg's repos
- `me.adamjones/my-cool-mcp` you must prove ownership of `adamjones.me` via DNS or HTTP challenge

## Community Projects

Check out [community projects](docs/community-projects.md) to explore notable registry-related work created by the community.

## More documentation

See the [documentation](./docs) for more details if your question has not been answered here!

## Licensing

New code and specification contributions use Apache-2.0. Earlier MIT contributions
remain under MIT unless their authors have consented to relicensing under Apache-2.0.
Documentation other than specifications uses CC BY 4.0. See [LICENSE](./LICENSE)
for the transition details and license terms.
