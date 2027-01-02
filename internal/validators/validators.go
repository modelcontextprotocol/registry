package validators

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/egress"
	"github.com/modelcontextprotocol/registry/internal/malware"
	"github.com/modelcontextprotocol/registry/internal/validators/registries"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

// malwareCheckTimeout bounds how long a publish waits for OSV before going
// ahead without its answer.
const malwareCheckTimeout = 2 * time.Second

// Server name validation patterns
var (
	// Component patterns for namespace and name parts
	namespacePattern = `[a-zA-Z0-9][a-zA-Z0-9.-]*[a-zA-Z0-9]`
	namePartPattern  = `[a-zA-Z0-9][a-zA-Z0-9._-]*[a-zA-Z0-9]`

	// Compiled regexes
	namespaceRegex  = regexp.MustCompile(`^` + namespacePattern + `$`)
	namePartRegex   = regexp.MustCompile(`^` + namePartPattern + `$`)
	serverNameRegex = regexp.MustCompile(`^` + namespacePattern + `/` + namePartPattern + `$`)
)

// Regexes to detect semver range syntaxes
var (
	// Case 1: comparator ranges
	// - "^1.2.3",
	// - "~1.2.3",
	// - ">=1.0.0",
	// - "<=1.0.0",
	// - ">1.0.0",
	// - "<1.0.0",
	// - "=1.0.0",
	comparatorRangeRe = regexp.MustCompile(`^\s*(?:\^|~|>=|<=|>|<|=)\s*v?\d+(?:\.\d+){0,3}(?:-[0-9A-Za-z.-]+)?\s*$`)
	// Case 2: hyphen ranges
	// - "1.2.3 - 2.0.0",
	hyphenRangeRe = regexp.MustCompile(`^\s*v?\d+(?:\.\d+){0,3}(?:-[0-9A-Za-z.-]+)?\s-\s*v?\d+(?:\.\d+){0,3}(?:-[0-9A-Za-z.-]+)?\s*$`)
	// Case 3: OR ranges
	// - "1.2 || 1.3",
	orRangeRe = regexp.MustCompile(`^\s*(?:v?\d+(?:\.\d+){0,3}(?:-[0-9A-Za-z.-]+)?\s*)(?:\|\|\s*v?\d+(?:\.\d+){0,3}(?:-[0-9A-Za-z.-]+)?\s*)+$`)
	// Case 4: dotted version wildcards
	// - "1.2.*",
	// - "1.2.x",
	// - "1.2.X",
	// - "1.x",
	// etc.
	dottedVersionLikeRe = regexp.MustCompile(`^\s*(?:v?\d+|x|X|\*)(?:\.(?:\d+|x|X|\*)){1,2}(?:-[0-9A-Za-z.-]+)?\s*$`)
)

// ValidateSubmission checks the generic server.json and the registry's publish
// and edit requirements. Imported snapshots may contain older, metadata-only entries.
func ValidateSubmission(serverJSON *apiv0.ServerJSON, opts ValidationOptions) *ValidationResult {
	result := ValidateServerJSON(serverJSON, opts)
	if len(serverJSON.Packages) == 0 && len(serverJSON.Remotes) == 0 && serverJSON.WebsiteURL == "" {
		result.AddIssue(NewValidationIssue(ValidationIssueTypeSemantic, "$",
			"provide a package, a remote endpoint, or a websiteUrl with setup information", ValidationIssueSeverityError, "missing-install-option"))
	}
	return result
}

// ValidateServerJSON performs exhaustive validation and returns all issues found
// opts specifies which types of validation to perform. ValidateSchema implies ValidateSchemaVersion.
// Empty schema is always checked and always produces an error when schema validation is performed.
func ValidateServerJSON(serverJSON *apiv0.ServerJSON, opts ValidationOptions) *ValidationResult {
	result := &ValidationResult{Valid: true, Issues: []ValidationIssue{}}
	ctx := &ValidationContext{}

	// Schema validation (version check and/or full validation)
	if opts.ValidateSchemaVersion || opts.ValidateSchema {
		schemaResult := validateServerJSONSchema(serverJSON, opts.ValidateSchema, opts.NonCurrentSchemaPolicy)
		result.Merge(schemaResult)
	}

	if opts.ValidateSubmissionLimits {
		_, preflightResult := validateWritePreflight(serverJSON, opts, collectAllIssues)
		result.Merge(preflightResult)
	}

	// Semantic validation (only if requested)
	if !opts.ValidateSemantic {
		return result
	}

	// Validate server name exists and format
	if _, err := parseServerName(*serverJSON); err != nil {
		issue := NewValidationIssueFromError(
			ValidationIssueTypeSemantic,
			ctx.Field("name").String(),
			err,
			"invalid-server-name",
		)
		result.AddIssue(issue)
	}

	// Validate top-level server version is a specific version (not a range) & not "latest"
	versionResult := validateVersion(ctx.Field("version"), serverJSON.Version)
	result.Merge(versionResult)

	// Validate repository
	repoResult := validateRepository(ctx.Field("repository"), serverJSON.Repository)
	result.Merge(repoResult)

	// Validate website URL if provided
	websiteResult := validateWebsiteURL(ctx.Field("websiteUrl"), serverJSON.WebsiteURL)
	result.Merge(websiteResult)

	// Validate server card URL if provided
	serverCardResult := validateServerCardURL(ctx.Field("serverCard"), serverJSON.ServerCard)
	result.Merge(serverCardResult)

	// Validate title if provided
	titleResult := validateTitle(ctx.Field("title"), serverJSON.Title)
	result.Merge(titleResult)

	// Validate icons if provided
	iconsResult := validateIcons(ctx.Field("icons"), serverJSON.Icons)
	result.Merge(iconsResult)

	// Validate all packages (basic field validation)
	// Detailed package validation (including registry checks) is done during publish
	for i, pkg := range serverJSON.Packages {
		pkgResult := validatePackageField(ctx.Field("packages").Index(i), &pkg)
		result.Merge(pkgResult)
	}

	// Validate all remotes
	var budget templateBudget
	for i, remote := range serverJSON.Remotes {
		remoteResult := validateRemoteTransport(ctx.Field("remotes").Index(i), &remote, opts.AllowPrivateRemoteURLs, &budget)
		result.Merge(remoteResult)
	}

	return result
}

func validateRepository(ctx *ValidationContext, obj *model.Repository) *ValidationResult {
	result := &ValidationResult{Valid: true, Issues: []ValidationIssue{}}

	// The repository field is optional, but its required fields must be present
	// when the repository object itself is provided.
	if obj == nil {
		return result
	}
	if obj.URL == "" {
		issue := NewValidationIssue(
			ValidationIssueTypeSemantic,
			ctx.Field("url").String(),
			"repository url is required when repository is provided",
			ValidationIssueSeverityError,
			"repository-url-required",
		)
		result.AddIssue(issue)
	}
	if obj.Source == "" {
		issue := NewValidationIssue(
			ValidationIssueTypeSemantic,
			ctx.Field("source").String(),
			"repository source is required when repository is provided",
			ValidationIssueSeverityError,
			"repository-source-required",
		)
		result.AddIssue(issue)
	}
	if !result.Valid {
		return result
	}

	// validate the repository source
	repoSource := RepositorySource(obj.Source)
	if !IsValidRepositoryURL(repoSource, obj.URL) {
		issue := NewValidationIssueFromError(
			ValidationIssueTypeSemantic,
			ctx.Field("url").String(),
			fmt.Errorf("%w: %s", ErrInvalidRepositoryURL, obj.URL),
			"invalid-repository-url",
		)
		result.AddIssue(issue)
	}

	// validate subfolder if present
	if obj.Subfolder != "" && !IsValidSubfolderPath(obj.Subfolder) {
		issue := NewValidationIssueFromError(
			ValidationIssueTypeSemantic,
			ctx.Field("subfolder").String(),
			fmt.Errorf("%w: %s", ErrInvalidSubfolderPath, obj.Subfolder),
			"invalid-subfolder-path",
		)
		result.AddIssue(issue)
	}

	return result
}

func validateWebsiteURL(ctx *ValidationContext, websiteURL string) *ValidationResult {
	result := &ValidationResult{Valid: true, Issues: []ValidationIssue{}}

	// Skip validation if website URL is not provided (optional field)
	if websiteURL == "" {
		return result
	}

	// Parse the URL to ensure it's valid
	parsedURL, err := url.Parse(websiteURL)
	if err != nil {
		issue := NewValidationIssueFromError(
			ValidationIssueTypeSemantic,
			ctx.String(),
			fmt.Errorf("invalid websiteUrl: %w", err),
			"invalid-website-url",
		)
		result.AddIssue(issue)
		return result
	}

	// Ensure it's an absolute URL with valid scheme
	if !parsedURL.IsAbs() {
		issue := NewValidationIssue(
			ValidationIssueTypeSemantic,
			ctx.String(),
			fmt.Sprintf("websiteUrl must be absolute (include scheme): %s", websiteURL),
			ValidationIssueSeverityError,
			"website-url-must-be-absolute",
		)
		result.AddIssue(issue)
	}

	// Only allow HTTPS scheme for security
	if parsedURL.Scheme != SchemeHTTPS {
		issue := NewValidationIssue(
			ValidationIssueTypeSemantic,
			ctx.String(),
			fmt.Sprintf("websiteUrl must use https scheme: %s", websiteURL),
			ValidationIssueSeverityError,
			"website-url-invalid-scheme",
		)
		result.AddIssue(issue)
	}

	// An opaque HTTPS URI may parse without providing a website to visit.
	if parsedURL.Scheme == SchemeHTTPS && parsedURL.Hostname() == "" {
		result.AddIssue(NewValidationIssue(ValidationIssueTypeSemantic, ctx.String(),
			"websiteUrl must include a host", ValidationIssueSeverityError, "website-url-missing-host"))
	}

	// Reject characters that aren't valid in a URI per RFC 3986 and that have
	// caused rendering issues when websiteUrl flows into the catalogue UI's
	// href attributes. Publishers should percent-encode these in the source URL.
	if i := strings.IndexAny(websiteURL, "\"'<> \t\n\r"); i >= 0 {
		issue := NewValidationIssue(
			ValidationIssueTypeSemantic,
			ctx.String(),
			fmt.Sprintf("websiteUrl contains an invalid character %q at position %d: %s", websiteURL[i], i, websiteURL),
			ValidationIssueSeverityError,
			"website-url-invalid-characters",
		)
		result.AddIssue(issue)
	}

	return result
}

// validateServerCardURL checks an optional MCP Server Card URL (SEP-2127).
// A card is only meaningful as a verification target if it is fetched over
// HTTPS, so unlike generic remote URLs this field rejects http.
func validateServerCardURL(ctx *ValidationContext, raw string) *ValidationResult {
	result := &ValidationResult{Valid: true, Issues: []ValidationIssue{}}

	// Skip validation if not provided (optional field)
	if raw == "" {
		return result
	}

	if !IsValidURL(raw) {
		result.AddIssue(NewValidationIssue(
			ValidationIssueTypeSemantic,
			ctx.String(),
			fmt.Sprintf("invalid serverCard URL: %s", raw),
			ValidationIssueSeverityError,
			"invalid-server-card-url",
		))
		return result
	}

	parsedURL, err := url.Parse(raw)
	if err != nil || parsedURL.Scheme != SchemeHTTPS {
		result.AddIssue(NewValidationIssue(
			ValidationIssueTypeSemantic,
			ctx.String(),
			fmt.Sprintf("serverCard must use https scheme: %s", raw),
			ValidationIssueSeverityError,
			"server-card-invalid-scheme",
		))
		return result
	}

	if i := strings.IndexAny(raw, "\"'<> \t\n\r"); i >= 0 {
		result.AddIssue(NewValidationIssue(
			ValidationIssueTypeSemantic,
			ctx.String(),
			fmt.Sprintf("serverCard contains an invalid character %q at position %d: %s", raw[i], i, raw),
			ValidationIssueSeverityError,
			"server-card-invalid-characters",
		))
	}

	return result
}

func validateTitle(ctx *ValidationContext, title string) *ValidationResult {
	result := &ValidationResult{Valid: true, Issues: []ValidationIssue{}}

	// Skip validation if title is not provided (optional field)
	if title == "" {
		return result
	}

	// Check that title is not only whitespace
	if strings.TrimSpace(title) == "" {
		issue := NewValidationIssueFromError(
			ValidationIssueTypeSemantic,
			ctx.String(),
			fmt.Errorf("title cannot be only whitespace"),
			"title-whitespace-only",
		)
		result.AddIssue(issue)
	}

	return result
}

func validateIcons(ctx *ValidationContext, icons []model.Icon) *ValidationResult {
	result := &ValidationResult{Valid: true, Issues: []ValidationIssue{}}

	// Skip validation if no icons are provided (optional field)
	if len(icons) == 0 {
		return result
	}

	// Validate each icon
	for i, icon := range icons {
		iconResult := validateIcon(ctx.Index(i), &icon)
		result.Merge(iconResult)
	}

	return result
}

func validateIcon(ctx *ValidationContext, icon *model.Icon) *ValidationResult {
	result := &ValidationResult{Valid: true, Issues: []ValidationIssue{}}

	// Parse the URL to ensure it's valid
	parsedURL, err := url.Parse(icon.Src)
	if err != nil {
		issue := NewValidationIssueFromError(
			ValidationIssueTypeSemantic,
			ctx.Field("src").String(),
			fmt.Errorf("invalid icon src URL: %w", err),
			"icon-src-invalid-url",
		)
		result.AddIssue(issue)
		return result
	}

	// Ensure it's an absolute URL
	if !parsedURL.IsAbs() {
		issue := NewValidationIssueFromError(
			ValidationIssueTypeSemantic,
			ctx.Field("src").String(),
			fmt.Errorf("icon src must be an absolute URL (include scheme): %s", icon.Src),
			"icon-src-not-absolute",
		)
		result.AddIssue(issue)
	}

	// Only allow HTTPS scheme for security (no HTTP or data: URIs)
	if parsedURL.Scheme != SchemeHTTPS {
		issue := NewValidationIssueFromError(
			ValidationIssueTypeSemantic,
			ctx.Field("src").String(),
			fmt.Errorf("icon src must use https scheme (got %s): %s", parsedURL.Scheme, icon.Src),
			"icon-src-invalid-scheme",
		)
		result.AddIssue(issue)
	}

	return result
}

func validatePackageField(ctx *ValidationContext, obj *model.Package) *ValidationResult {
	result := &ValidationResult{Valid: true, Issues: []ValidationIssue{}}

	// Validate identifier has no spaces
	if !HasNoSpaces(obj.Identifier) {
		issue := NewValidationIssueFromError(
			ValidationIssueTypeSemantic,
			ctx.Field("identifier").String(),
			ErrPackageNameHasSpaces,
			"package-name-has-spaces",
		)
		result.AddIssue(issue)
	}

	// Validate version string
	versionResult := validateVersion(ctx.Field("version"), obj.Version)
	result.Merge(versionResult)

	// Validate runtime arguments
	for i, arg := range obj.RuntimeArguments {
		argResult := validateArgument(ctx.Field("runtimeArguments").Index(i), &arg)
		result.Merge(argResult)
	}
	warnMisplacedRuntimeArgument(ctx, obj, result)

	// Validate package arguments
	for i, arg := range obj.PackageArguments {
		argResult := validateArgument(ctx.Field("packageArguments").Index(i), &arg)
		result.Merge(argResult)
	}

	// Validate transport with template variable support
	availableVariables := collectAvailableVariables(obj)
	transportResult := validatePackageTransport(ctx.Field("transport"), &obj.Transport, availableVariables)
	result.Merge(transportResult)

	return result
}

// validateVersion validates the version string.
// NB: we decided that we would not enforce strict semver for version strings
func validateVersion(ctx *ValidationContext, version string) *ValidationResult {
	result := &ValidationResult{Valid: true, Issues: []ValidationIssue{}}

	if version == "latest" {
		issue := NewValidationIssueFromError(
			ValidationIssueTypeSemantic,
			ctx.String(),
			ErrReservedVersionString,
			"reserved-version-string",
		)
		result.AddIssue(issue)
		return result
	}

	// Reject semver range-like inputs
	if looksLikeVersionRange(version) {
		issue := NewValidationIssueFromError(
			ValidationIssueTypeSemantic,
			ctx.String(),
			fmt.Errorf("%w: %q", ErrVersionLooksLikeRange, version),
			"version-looks-like-range",
		)
		result.AddIssue(issue)
	}

	return result
}

// looksLikeVersionRange detects common semver range syntaxes and wildcard patterns
// that indicate the value is not a single, specific version.
// Examples that should return true:
// - "^1.2.3",
// - "~1.2.3",
// - ">=1.0.0",
// - "1.x",
// - "1.2.*",
// - "1 - 2",
// - "1.2 || 1.3"
// Examples that should return false (an x inside a prerelease tag is not a wildcard):
// - "1.0.0-next.1",
// - "1.2.3-linux-x64"
func looksLikeVersionRange(version string) bool {
	trimmed := strings.TrimSpace(version)
	if trimmed == "" {
		return false
	}

	if comparatorRangeRe.MatchString(trimmed) {
		return true
	}
	if hyphenRangeRe.MatchString(trimmed) {
		return true
	}
	if orRangeRe.MatchString(trimmed) {
		return true
	}
	if dottedVersionLikeRe.MatchString(trimmed) {
		// A wildcard (x/X/*) in the numeric part implies range-like intent.
		// The prerelease tag after the first "-" is not checked: "1.0.0-next.1" is a valid version.
		core, _, _ := strings.Cut(trimmed, "-")
		return strings.ContainsAny(core, "xX*")
	}
	return false
}

// validateArgument validates argument details
func validateArgument(ctx *ValidationContext, obj *model.Argument) *ValidationResult {
	result := &ValidationResult{Valid: true, Issues: []ValidationIssue{}}

	switch obj.Type {
	case model.ArgumentTypeNamed:
		// Validate named argument name format
		nameResult := validateNamedArgumentName(ctx.Field("name"), obj.Name)
		result.Merge(nameResult)

		// Validate value and default don't start with the name
		valueResult := validateArgumentValueFields(ctx, obj.Name, obj.Value, obj.Default)
		result.Merge(valueResult)
	case model.ArgumentTypePositional:
		// The schema requires value or valueHint to be present; an explicitly
		// empty value is a valid CLI argument.
		if !obj.HasValueOrHint() {
			issue := NewValidationIssueFromError(
				ValidationIssueTypeSemantic,
				ctx.String(),
				ErrPositionalArgumentValueRequired,
				"positional-argument-value-or-hint-required",
			)
			result.AddIssue(issue)
		}
	default:
		// Reject unknown argument types, including the empty string
		issue := NewValidationIssueFromError(
			ValidationIssueTypeSemantic,
			ctx.Field("type").String(),
			fmt.Errorf("%w: %q", ErrInvalidArgumentType, obj.Type),
			"invalid-argument-type",
		)
		result.AddIssue(issue)
	}
	return result
}

func validateNamedArgumentName(ctx *ValidationContext, name string) *ValidationResult {
	result := &ValidationResult{Valid: true, Issues: []ValidationIssue{}}

	// Check if name is required for named arguments
	if name == "" {
		issue := NewValidationIssueFromError(
			ValidationIssueTypeSemantic,
			ctx.String(),
			ErrNamedArgumentNameRequired,
			"named-argument-name-required",
		)
		result.AddIssue(issue)
		return result
	}

	// Check for invalid characters that suggest embedded values or descriptions
	// Valid: "--directory", "--port", "-v", "config", "verbose"
	// Invalid: "--directory <absolute_path_to_adfin_mcp_folder>", "--port 8080"
	if strings.Contains(name, "<") || strings.Contains(name, ">") ||
		strings.Contains(name, " ") || strings.Contains(name, "$") {
		issue := NewValidationIssueFromError(
			ValidationIssueTypeSemantic,
			ctx.String(),
			fmt.Errorf("%w: %s", ErrInvalidNamedArgumentName, name),
			"invalid-named-argument-name",
		)
		result.AddIssue(issue)
	}

	return result
}

func validateArgumentValueFields(ctx *ValidationContext, name, value, defaultValue string) *ValidationResult {
	result := &ValidationResult{Valid: true, Issues: []ValidationIssue{}}

	// Check if value starts with the argument name (using startsWith, not contains)
	if value != "" && strings.HasPrefix(value, name) {
		issue := NewValidationIssueFromError(
			ValidationIssueTypeSemantic,
			ctx.Field("value").String(),
			fmt.Errorf("%w: value starts with argument name '%s': %s", ErrArgumentValueStartsWithName, name, value),
			"argument-value-starts-with-name",
		)
		result.AddIssue(issue)
	}

	if defaultValue != "" && strings.HasPrefix(defaultValue, name) {
		issue := NewValidationIssueFromError(
			ValidationIssueTypeSemantic,
			ctx.Field("default").String(),
			fmt.Errorf("%w: default starts with argument name '%s': %s", ErrArgumentDefaultStartsWithName, name, defaultValue),
			"argument-default-starts-with-name",
		)
		result.AddIssue(issue)
	}

	return result
}

// collectAvailableVariables collects all available template variables from a package
func collectAvailableVariables(pkg *model.Package) []string {
	var variables []string

	// Add environment variable names
	for _, env := range pkg.EnvironmentVariables {
		variables = append(variables, env.Name)
	}

	// Add runtime argument names and value hints
	for _, arg := range pkg.RuntimeArguments {
		if arg.Name != "" {
			variables = append(variables, arg.Name)
		}
		if arg.ValueHint != "" {
			variables = append(variables, arg.ValueHint)
		}
	}

	// Add package argument names and value hints
	for _, arg := range pkg.PackageArguments {
		if arg.Name != "" {
			variables = append(variables, arg.Name)
		}
		if arg.ValueHint != "" {
			variables = append(variables, arg.ValueHint)
		}
	}

	return variables
}

// collectRemoteTransportVariables extracts available variable names from a remote transport
func collectRemoteTransportVariables(transport *model.Transport) []string {
	var variables []string

	// Add variable names from the Variables map
	for variableName := range transport.Variables {
		if variableName != "" {
			variables = append(variables, variableName)
		}
	}

	return variables
}

// validatePackageTransport validates a package's transport with templating support
func validatePackageTransport(ctx *ValidationContext, transport *model.Transport, availableVariables []string) *ValidationResult {
	result := &ValidationResult{Valid: true, Issues: []ValidationIssue{}}

	// Validate transport type is supported
	switch transport.Type {
	case model.TransportTypeStdio:
		// Validate that URL is empty for stdio transport
		if transport.URL != "" {
			issue := NewValidationIssue(
				ValidationIssueTypeSemantic,
				ctx.Field("url").String(),
				fmt.Sprintf("url must be empty for %s transport type, got: %s", transport.Type, transport.URL),
				ValidationIssueSeverityError,
				"stdio-transport-url-not-empty",
			)
			result.AddIssue(issue)
		}
	case model.TransportTypeStreamableHTTP, model.TransportTypeSSE:
		// URL is required for streamable-http and sse
		if transport.URL == "" {
			issue := NewValidationIssue(
				ValidationIssueTypeSemantic,
				ctx.Field("url").String(),
				fmt.Sprintf("url is required for %s transport type", transport.Type),
				ValidationIssueSeverityError,
				"streamable-transport-url-required",
			)
			result.AddIssue(issue)
		} else if !IsValidTemplatedURL(transport.URL, availableVariables) {
			// Check if it's a template variable issue or basic URL issue
			templateVars := extractTemplateVariables(transport.URL)
			var err error
			if len(templateVars) > 0 {
				err = fmt.Errorf("%w: template variables in URL %s reference undefined variables. Available variables: %v",
					ErrInvalidPackageTransportURL, transport.URL, availableVariables)
			} else {
				err = fmt.Errorf("%w: %s", ErrInvalidPackageTransportURL, transport.URL)
			}
			issue := NewValidationIssueFromError(
				ValidationIssueTypeSemantic,
				ctx.Field("url").String(),
				err,
				"invalid-templated-url",
			)
			result.AddIssue(issue)
		}
	default:
		issue := NewValidationIssue(
			ValidationIssueTypeSemantic,
			ctx.Field("type").String(),
			fmt.Sprintf("unsupported transport type: %s", transport.Type),
			ValidationIssueSeverityError,
			"unsupported-transport-type",
		)
		result.AddIssue(issue)
	}

	return result
}

// validateRemoteTransport validates a remote transport with optional templating
func validateRemoteTransport(ctx *ValidationContext, obj *model.Transport, allowPrivate bool, budget *templateBudget) *ValidationResult {
	result := &ValidationResult{Valid: true, Issues: []ValidationIssue{}}

	// Validate transport type is supported - remotes only support streamable-http and sse
	switch obj.Type {
	case model.TransportTypeStreamableHTTP, model.TransportTypeSSE:
		// URL is required for streamable-http and sse
		if obj.URL == "" {
			issue := NewValidationIssue(
				ValidationIssueTypeSemantic,
				ctx.Field("url").String(),
				fmt.Sprintf("url is required for %s transport type", obj.Type),
				ValidationIssueSeverityError,
				"remote-transport-url-required",
			)
			result.AddIssue(issue)
		} else if _, ok := checkRemoteTransportURL(obj, allowPrivate, budget); !ok {
			issue := NewValidationIssueFromError(
				ValidationIssueTypeSemantic,
				ctx.Field("url").String(),
				fmt.Errorf("%w: %s", ErrInvalidRemoteURL, obj.URL),
				"invalid-remote-url",
			)
			result.AddIssue(issue)
		}

		// Collect available variables from the transport's Variables field
		availableVariables := collectRemoteTransportVariables(obj)

		// Validate URL format with template variable support
		if !IsValidTemplatedURL(obj.URL, availableVariables) {
			// Check if it's a template variable issue or basic URL issue
			templateVars := extractTemplateVariables(obj.URL)
			var err error
			if len(templateVars) > 0 {
				err = fmt.Errorf("%w: template variables in URL %s reference undefined variables. Available variables: %v",
					ErrInvalidRemoteURL, obj.URL, availableVariables)
			} else {
				err = fmt.Errorf("%w: %s", ErrInvalidRemoteURL, obj.URL)
			}
			issue := NewValidationIssueFromError(
				ValidationIssueTypeSemantic,
				ctx.Field("url").String(),
				err,
				"invalid-templated-url",
			)
			result.AddIssue(issue)
		}
		return result
	default:
		issue := NewValidationIssue(
			ValidationIssueTypeSemantic,
			ctx.Field("type").String(),
			fmt.Sprintf("unsupported transport type for remotes: %s (only streamable-http and sse are supported)", obj.Type),
			ValidationIssueSeverityError,
			"unsupported-remote-transport-type",
		)
		result.AddIssue(issue)
	}

	return result
}

type writePreflight struct {
	ownershipIndices []int
	remoteTargets    []remoteHostLookupTarget
}

type preflightMode int

const (
	stopAtFirstIssue preflightMode = iota
	collectAllIssues
)

// validateWritePreflight checks the local rules enforced on writes before any
// external registry, malware, DNS, or database work begins. Both ValidateServerJSON
// (/validate) and ValidateWriteRequest (publish, edit, and import) call this single
// function so local submission and preflight budget rules are defined in one place.
func validateWritePreflight(req *apiv0.ServerJSON, opts ValidationOptions, mode preflightMode) (writePreflight, *ValidationResult) {
	result := &ValidationResult{Valid: true, Issues: []ValidationIssue{}}

	if err := validateSubmissionSize(req); err != nil {
		result.AddIssue(NewValidationIssueFromError(ValidationIssueTypeSemantic, err.path, err, "submission-size"))
		if mode == stopAtFirstIssue {
			return writePreflight{}, result
		}
	}

	for i, pkg := range req.Packages {
		for _, field := range packageDotSegmentFields(pkg) {
			path := fmt.Sprintf("packages[%d].%s", i, field)
			result.AddIssue(NewValidationIssueFromError(ValidationIssueTypeSemantic, path, ErrPackageDotSegment, "package-field-is-dot-segment"))
			if mode == stopAtFirstIssue {
				return writePreflight{}, result
			}
		}
	}

	if !opts.EnableRegistryValidation {
		return writePreflight{}, result
	}

	var preflight writePreflight
	ownershipIndices, pkgIndex, err := ownershipCheckIndices(req.Packages)
	if err != nil {
		path := fmt.Sprintf("packages[%d]", pkgIndex)
		result.AddIssue(NewValidationIssueFromError(ValidationIssueTypeSemantic, path, err, "package-ownership-limit"))
		if mode == stopAtFirstIssue {
			return writePreflight{}, result
		}
	} else {
		preflight.ownershipIndices = ownershipIndices
	}

	remoteTargets, remoteIndex, err := collectRemoteDNSLookupTargets(req.Remotes, opts.AllowPrivateRemoteURLs)
	if err != nil {
		path := fmt.Sprintf("remotes[%d].url", remoteIndex)
		result.AddIssue(NewValidationIssueFromError(ValidationIssueTypeSemantic, path, err, "remote-host-lookup-limit"))
	} else {
		preflight.remoteTargets = remoteTargets
	}

	return preflight, result
}

// ValidateRestoreLinks applies current link rules without requiring old
// listings to adopt a newer schema or change unrelated metadata.
func ValidateRestoreLinks(req *apiv0.ServerJSON) error {
	ctx := &ValidationContext{}
	if err := validateWebsiteURL(ctx.Field("websiteUrl"), req.WebsiteURL).FirstError(); err != nil {
		return err
	}
	return validateIcons(ctx.Field("icons"), req.Icons).FirstError()
}

// RestoreBudget counts work across versions before starting external checks.
// Allow four full submissions worth of package checks and DNS lookups.
type RestoreBudget struct {
	packages, hosts int
}

func (b *RestoreBudget) Add(req *apiv0.ServerJSON, cfg *config.Config) error {
	plan, result := validateWritePreflight(req, ValidationOptions{}.WithConfig(cfg), stopAtFirstIssue)
	if err := result.FirstError(); err != nil {
		return err
	}
	b.packages += len(plan.ownershipIndices)
	b.hosts += len(plan.remoteTargets)
	if b.packages > 4*maxPackageOwnershipChecks || b.hosts > 4*maxRemoteHostLookupsPerRequest {
		return errors.New("too many external checks for one restore; restore individual versions first")
	}
	return nil
}

// ValidateWriteRequest runs all write-time checks shared by publish, edit, and import.
// Local submission checks always run; outbound registry, malware, and DNS checks
// run when cfg.EnableRegistryValidation is true and skipRegistryValidation is false
// (deleted versions skip outbound checks so takedowns and edits on withdrawn records succeed).
// Note: ValidateServerJSON should be called separately before this function.
func ValidateWriteRequest(ctx context.Context, req apiv0.ServerJSON, cfg *config.Config, skipRegistryValidation bool) error {
	return validateWrite(ctx, req, cfg, skipRegistryValidation, nil, false, nil)
}

// ValidatePublication runs before the listing transaction. Only optional
// destination reservations need short, separate transactions.
// Preview uses the same policy but must not emit publication audit events.
func ValidatePublication(ctx context.Context, req apiv0.ServerJSON, cfg *config.Config, preview bool, budget egress.Budget) (*ValidationResult, error) {
	result := &ValidationResult{Valid: true, Issues: []ValidationIssue{}}
	err := validateWrite(ctx, req, cfg, false, result, preview, budget)
	return result, err
}

func validateWrite(ctx context.Context, req apiv0.ServerJSON, cfg *config.Config, skipRegistryValidation bool, report *ValidationResult, preview bool, budget egress.Budget) error {
	opts := ValidationOptions{}.WithConfig(cfg)
	if skipRegistryValidation {
		opts.EnableRegistryValidation = false
	}

	preflight, preflightResult := validateWritePreflight(&req, opts, stopAtFirstIssue)
	if err := preflightResult.FirstError(); err != nil {
		if report != nil {
			report.Merge(preflightResult)
		}
		return err
	}
	if !opts.EnableRegistryValidation {
		return nil
	}
	if report != nil {
		report.Online = true
	}
	return validateRegistryRequest(ctx, req, cfg, preflight, report, preview, budget)
}

// Keep independent results until all checks finish. Malware takes precedence
// over ownership failures, regardless of which provider responds first.
func validateRegistryRequest(ctx context.Context, req apiv0.ServerJSON, cfg *config.Config, plan writePreflight, report *ValidationResult, preview bool, budget egress.Budget) error {
	remoteCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	remote := make(chan error, 1)
	go func() { remote <- validateRemoteURLs(remoteCtx, req, cfg.AllowPrivateRemoteURLs, plan.remoteTargets) }()
	osv := make(chan error, 1)
	go func() { osv <- checkKnownMalware(ctx, req, cfg, report, preview) }()

	var extra <-chan *ValidationResult
	var packages *ValidationResult
	if report != nil {
		extra = publicationProbes(remoteCtx, req, cfg, preview, budget)
		packages = &ValidationResult{Valid: true}
	}
	pkgErr := validateRegistryOwnership(ctx, req, plan.ownershipIndices, packages)
	err := <-osv
	if err == nil {
		err = pkgErr
	}
	if err != nil && !preview {
		cancel()
	}
	remoteErr := <-remote
	if remoteErr != nil && !preview {
		cancel()
	}
	if report != nil {
		report.Merge(packages)
		if remoteErr != nil {
			report.AddIssue(NewValidationIssueFromError(ValidationIssueTypeOnline, "remotes", remoteErr, "remote-address"))
		}
		probes := <-extra
		if (err == nil && remoteErr == nil) || preview {
			report.Merge(probes)
		}
	}
	if err != nil {
		return err
	}
	return remoteErr
}

// ValidateNoKnownMalware checks a server's packages for one that OSV.dev lists
// as malware at exactly the version named. One request covers every package.
// What it does with a match is set by cfg.MalwareCheckMode: every match is
// logged, and only in enforce mode is the server refused. In report mode it
// goes through, so that the check can be watched before it is relied on.
//
// OSV being slow or unreachable never blocks a publish: the check is skipped
// and logged, and the scheduled sweep (internal/malware) covers what it missed.
func ValidateNoKnownMalware(ctx context.Context, req apiv0.ServerJSON, cfg *config.Config) error {
	return checkKnownMalware(ctx, req, cfg, nil, false)
}

func checkKnownMalware(ctx context.Context, req apiv0.ServerJSON, cfg *config.Config, report *ValidationResult, preview bool) error {
	enforce := cfg.MalwareCheckMode == config.MalwareCheckEnforce
	if (!enforce && cfg.MalwareCheckMode != config.MalwareCheckReport) || len(req.Packages) == 0 {
		return nil
	}
	packages := make([]malware.Package, 0, len(req.Packages))
	for _, pkg := range req.Packages {
		packages = append(packages, malware.Package{RegistryType: pkg.RegistryType, Identifier: pkg.Identifier, Version: pkg.Version})
	}

	// The bound is on the whole check, however many requests it takes.
	checkCtx, cancel := context.WithTimeout(ctx, malwareCheckTimeout)
	defer cancel()
	// What OSV did answer is acted on even when the answer is incomplete.
	found, err := malware.NewClient(cfg.OSVAPIURL, malwareCheckTimeout, 0).Malware(checkCtx, packages)
	action := "allowed"
	if enforce {
		action = "refused"
	}
	var refusal error
	for i, pkg := range packages {
		ids := found[pkg]
		if len(ids) == 0 {
			continue
		}
		if report != nil {
			severity := ValidationIssueSeverityWarning
			if enforce {
				severity = ValidationIssueSeverityError
			}
			report.onlineIssue(fmt.Sprintf("packages[%d]", i), "known_malware", fmt.Sprintf("OSV lists this release as malware (%s). Remove it and review https://osv.dev/vulnerability/%s", strings.Join(ids, ", "), ids[0]), severity)
		}
		if !preview {
			slog.WarnContext(ctx, malware.PublishMatchMarker, "action", action, "server", req.Name, "version", req.Version,
				"registry_type", pkg.RegistryType, "package", pkg.Identifier, "package_version", pkg.Version, "osv", strings.Join(ids, ","))
		}
		if enforce && refusal == nil {
			refusal = fmt.Errorf("%w: package %d (%s) version %s is listed by OSV as %s, see https://osv.dev/vulnerability/%s",
				ErrKnownMalware, i, pkg.Identifier, pkg.Version, strings.Join(ids, ", "), ids[0])
		}
	}
	if refusal != nil {
		return refusal
	}
	if err != nil {
		if report != nil {
			report.inconclusive("packages", "osv-unavailable", "OSV could not check every eligible release. Retry later.")
		}
		if !preview {
			slog.WarnContext(ctx, "malware check skipped", "server", req.Name, "version", req.Version, "error", err.Error())
		}
	}
	return nil
}

func validateRegistryOwnership(ctx context.Context, req apiv0.ServerJSON, ownershipIndices []int, report *ValidationResult) error {
	for _, i := range ownershipIndices {
		pkg := req.Packages[i]
		validate := ValidatePackage
		if report != nil && pkg.RegistryType == model.RegistryTypePyPI {
			validate = registries.ValidatePyPIRelease
		}
		if err := validate(ctx, pkg, req.Name); err != nil {
			if report != nil {
				report.packageFailure(i, err)
			}
			return fmt.Errorf("registry validation failed for package %d (%s): %w", i, pkg.Identifier, err)
		}
		if report != nil && pkg.RegistryType == model.RegistryTypeMCPB {
			if err := report.verifyBundle(ctx, i, pkg, malware.BundleDigest); err != nil {
				return err
			}
		}
	}
	return nil
}

func validatePublisherExtensions(req *apiv0.ServerJSON) error {
	const maxExtensionSize = 4 * 1024 // 4KB limit

	// Check size limit for _meta publisher-provided extension
	if req.Meta != nil && req.Meta.PublisherProvided != nil {
		extensionsJSON, err := json.Marshal(req.Meta.PublisherProvided)
		if err != nil {
			return fmt.Errorf("failed to marshal _meta.io.modelcontextprotocol.registry/publisher-provided extension: %w", err)
		}
		if len(extensionsJSON) > maxExtensionSize {
			return fmt.Errorf("_meta.io.modelcontextprotocol.registry/publisher-provided extension exceeds 4KB limit (%d bytes)", len(extensionsJSON))
		}
	}

	// Note: ServerJSON._meta only contains PublisherProvided data
	// Official registry metadata is handled separately in the response structure

	return nil
}

func parseServerName(serverJSON apiv0.ServerJSON) (string, error) {
	name := serverJSON.Name
	if name == "" {
		return "", fmt.Errorf("server name is required and must be a string")
	}

	// Validate format: dns-namespace/name
	if !strings.Contains(name, "/") {
		return "", fmt.Errorf("server name must be in format 'dns-namespace/name' (e.g., 'com.example.api/server')")
	}

	// Check for multiple slashes - reject if found
	slashCount := strings.Count(name, "/")
	if slashCount > 1 {
		return "", ErrMultipleSlashesInServerName
	}

	// Split and check for empty parts
	parts := strings.SplitN(name, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", fmt.Errorf("server name must be in format 'dns-namespace/name' with non-empty namespace and name parts")
	}

	// Validate name format using regex
	if !serverNameRegex.MatchString(name) {
		namespace := parts[0]
		serverName := parts[1]

		// Check which part is invalid for a better error message
		if !namespaceRegex.MatchString(namespace) {
			return "", fmt.Errorf("%w: namespace '%s' is invalid. Namespace must start and end with alphanumeric characters, and may contain dots and hyphens in the middle", ErrInvalidServerNameFormat, namespace)
		}
		if !namePartRegex.MatchString(serverName) {
			return "", fmt.Errorf("%w: name '%s' is invalid. Name must start and end with alphanumeric characters, and may contain dots, underscores, and hyphens in the middle", ErrInvalidServerNameFormat, serverName)
		}
		// Fallback in case both somehow pass individually but not together
		return "", fmt.Errorf("%w: invalid format for '%s'", ErrInvalidServerNameFormat, name)
	}

	return name, nil
}
