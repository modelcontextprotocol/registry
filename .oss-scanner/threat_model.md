# MCP Registry

The official Registry publishes metadata about MCP servers. Downstream
catalogs use it to discover package identifiers, installation instructions
and remote endpoints. The Registry does not host or run the listed servers.
Namespace verification establishes a publisher's right to use a name. It
does not certify a package's safety or a remote endpoint's ownership.

## Trust boundaries

- Anyone can read public metadata. Publishers control the content of their
  own listings. Their descriptions, URLs and installation arguments remain
  untrusted, even after namespace verification.
- Publishers can manage listings only within their authorized namespaces.
  Registry-managed metadata and moderation decisions are separate from
  publisher-supplied fields. Only moderators can reverse a moderator takedown.
  Deleted versions remain available by explicit request.
- The Registry trusts its operator configuration and database. Responses
  from external services are data, and publishing credentials must remain
  private to the Registry and the publisher using them.
- The publisher CLI runs on the publisher's machine. Its local credentials
  are private. The server manifest is intended for publication.

## Scope and impact

Cover the Registry API, publisher CLI and usage collector in the root Go
module. Keep testing local to the container, using fixtures and mock services.
Live infrastructure, third-party packages, listed servers and downstream
clients are outside this review.

Prioritize impacts on the integrity of published metadata across namespaces,
moderation decisions, credential confidentiality and service availability.
Distinguish effects on other users from errors confined to a publisher's
own listing. Include the affected configuration and any required privileges
in the private advisory, following SECURITY.md.

## Offline tests

The binaries are in `/src/bin`. From `/src`, start PostgreSQL once per
container. The standard `make test-unit` target starts it with Docker
Compose, which is unavailable here.

The Go suite mixes local tests with tests that call public package
registries and release hosts. Exclude the live groups below when offline.
The remaining tests include the mock registry fixtures and database tests.

```sh
service postgresql start
live='^Test(PublishRegistryValidation|Validate(_RegistryTypesAndUrls|'\
'MCPB(_OptionalFields)?|(Cargo|NPM|NuGet|PyPI)_RealPackages|'\
'Cargo_LivePositivePath|'\
'OCI_(RegistryAllowlist|RegistryPatterns|SuccessfulValidation|LabelMismatch)))$'
go test -race -count=1 -p 4 -skip "$live" ./internal/... ./cmd/... ./pkg/...
python3 -m unittest discover -s tools/admin
```
