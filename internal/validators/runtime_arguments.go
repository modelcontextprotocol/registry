package validators

import (
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/registry/pkg/model"
)

// Clients can infer the runtime from registryType even when runtimeHint is
// absent. Only the first free positional argument can select the package.
// Keep this advisory because clients and runtime versions differ in option parsing.
func warnMisplacedRuntimeArgument(ctx *ValidationContext, pkg *model.Package, result *ValidationResult) {
	var runtime string
	switch pkg.RegistryType {
	case model.RegistryTypeNPM:
		runtime = model.RuntimeHintNPX
	case model.RegistryTypePyPI:
		runtime = model.RuntimeHintUVX
	default:
		return
	}

	needsValue, endOptions := false, false
	for i, arg := range pkg.RuntimeArguments {
		token, present := runtimeArgumentToken(arg)
		if !present {
			continue
		}
		if !endOptions && token == "--" {
			endOptions, needsValue = true, false
			continue
		}
		if !endOptions && strings.HasPrefix(token, "-") {
			name, _, inline := strings.Cut(token, "=")
			switch runtimeOptionKind(runtime, name) {
			case packageSelector:
				// The executable can intentionally differ from the package.
				return
			case valueOption:
				needsValue = !inline && !hasNamedOptionInput(arg)
			case booleanSwitch:
				needsValue = false
				// Even a typed boolean can be emitted as two argv entries.
				// isRequired alone can mean that the switch itself is required.
				if arg.Type == model.ArgumentTypeNamed && (arg.Value != "" || arg.Default != "") {
					message := fmt.Sprintf("Some clients pass this switch value separately, so %s may treat it as the package name. Use a single token for the intended switch setting.", runtime)
					addRuntimeWarning(ctx, result, i, message)
					return
				}
			case unknownOption:
				needsValue = false
			}
			continue
		}
		if needsValue {
			needsValue = false
			continue
		}
		addRuntimeWarning(ctx, result, i, fmt.Sprintf("%s may treat this argument as the package name or fail to start.", runtime))
		return
	}
}

func addRuntimeWarning(ctx *ValidationContext, result *ValidationResult, index int, message string) {
	result.AddIssue(NewValidationIssue(ValidationIssueTypeLinter, ctx.Field("runtimeArguments").Index(index).String(),
		message+" Move server commands and their arguments to packageArguments.",
		ValidationIssueSeverityWarning, "misplaced-runtime-argument"))
}

// A client may supply a prompted value after a named option that takes
// a value. In that case the next manifest argument is independent.
func hasNamedOptionInput(arg model.Argument) bool {
	return arg.Type == model.ArgumentTypeNamed && (arg.Value != "" || arg.Default != "" ||
		arg.Description != "" || arg.IsRequired || len(arg.Choices) > 0 || arg.IsSecret)
}

// A hint can prompt for a positional value even without a literal token.
func runtimeArgumentToken(arg model.Argument) (string, bool) {
	switch arg.Type {
	case model.ArgumentTypeNamed:
		return arg.Name, arg.Name != ""
	case model.ArgumentTypePositional:
		return arg.Value, arg.Value != "" || arg.ValueHint != "" || arg.Default != ""
	default:
		return "", false
	}
}

type runtimeOption int

const (
	unknownOption runtimeOption = iota
	packageSelector
	valueOption
	booleanSwitch
)

// Keep runtime-specific spellings separate (e.g. -p and -P). Only known
// switches warrant a warning for a named value. An unknown option may take one.
func runtimeOptionKind(runtime, name string) runtimeOption {
	if runtime == model.RuntimeHintNPX {
		// Compare npm 11.20 bin/npx-cli.js with @npmcli/config definitions
		// and shorthands. Options whose types include Boolean are switches.
		// Its -p shorthand selects a package instead of enabling parseable output.
		switch name {
		case "--package", "-p":
			return packageSelector
		case "--_auth", "--access", "--allow-directory", "--allow-file", "--allow-git", "--allow-remote",
			"--allow-scripts", "--also", "--audit-level", "--auth-type", "--before", "--ca", "--cache", "--cache-max",
			"--cache-min", "--cafile", "--call", "--cert", "--cidr", "--cpu", "--depth", "--diff", "--diff-dst-prefix",
			"--diff-src-prefix", "--diff-unified", "--editor", "--enjoy-by", "--expect-result-count", "--expires",
			"--fetch-retries", "--fetch-retry-factor", "--fetch-retry-maxtimeout", "--fetch-retry-mintimeout",
			"--fetch-timeout", "--git", "--globalconfig", "--heading", "--https-proxy", "--include",
			"--init-author-email", "--init-author-name", "--init-author-url", "--init-license", "--init-module",
			"--init-type", "--init-version", "--init.author.email", "--init.author.name", "--init.author.url",
			"--init.license", "--init.module", "--init.version", "--install-strategy", "--key", "--libc",
			"--local-address", "--location", "--lockfile-version", "--loglevel", "--logs-dir", "--logs-max",
			"--maxsockets", "--message", "--min-release-age", "--min-release-age-exclude", "--name", "--node-gyp",
			"--node-options", "--noproxy", "--omit", "--only", "--orgs", "--orgs-permission", "--os", "--otp",
			"--pack-destination", "--packages", "--packages-and-scopes-permission", "--password", "--prefix", "--preid",
			"--provenance-file", "--proxy", "--reg", "--registry", "--replace-registry-host", "--save-prefix",
			"--sbom-format", "--sbom-type", "--scope", "--scopes", "--script-shell", "--searchexclude", "--searchlimit",
			"--searchopts", "--searchstaleness", "--shell", "--tag", "--tag-version-prefix", "--token-description",
			"--umask", "--user-agent", "--userconfig", "--viewer", "--which", "--workspace", "-C", "-L", "-c", "-m", "-w":
			return valueOption
		case "--all", "--allow-same-version", "--allow-scripts-pending", "--allow-scripts-pin", "--audit", "--bin-links",
			"--browser", "--bypass-2fa", "--color", "--commit-hooks", "--dangerously-allow-all-scripts", "--dd", "--ddd",
			"--desc", "--description", "--dev", "--diff-ignore-all-space", "--diff-name-only", "--diff-no-prefix",
			"--diff-text", "--dry-run", "--engine-strict", "--expect-results", "--force", "--foreground-scripts",
			"--format-package-lock", "--fund", "--git-tag-version", "--global", "--global-style", "--help",
			"--if-present", "--ignore-scripts", "--include-attestations", "--include-staged", "--include-workspace-root",
			"--init-private", "--install-links", "--iwr", "--json", "--legacy-bundling", "--legacy-peer-deps", "--link",
			"--local", "--long", "--no", "--no-audit", "--no-fund", "--no-install", "--no-progress",
			"--no-update-notifier", "--no-yes", "--offline", "--omit-lockfile-registry-resolved", "--optional",
			"--package-lock", "--package-lock-only", "--packages-all", "--parseable", "--porcelain", "--prefer-dedupe",
			"--prefer-offline", "--prefer-online", "--production", "--progress", "--provenance", "--quiet", "--read-only",
			"--readonly", "--rebuild-bundle", "--save", "--save-bundle", "--save-dev", "--save-exact", "--save-optional",
			"--save-peer", "--save-prod", "--shrinkwrap", "--sign-git-commit", "--sign-git-tag", "--silent",
			"--strict-allow-scripts", "--strict-peer-deps", "--strict-ssl", "--timing", "--unicode", "--update-notifier",
			"--usage", "--verbose", "--version", "--versions", "--workspaces", "--workspaces-update", "--ws", "--yes",
			"-?", "-B", "-D", "-E", "-H", "-O", "-P", "-S", "-a", "-d", "-f", "-g", "-h", "-l", "-q", "-s", "-v", "-y":
			return booleanSwitch
		}
	} else {
		// Compare the value placeholders and aliases in uvx 0.13 --help.
		switch name {
		case "--from":
			return packageSelector
		case "--python", "-p", "--with", "-w", "--with-editable", "--with-requirements",
			"--index", "--default-index", "--index-url", "-i", "--extra-index-url", "--find-links", "-f",
			"--directory", "--project", "--config-file", "--cache-dir", "--env-file", "--allow-insecure-host",
			"--constraints", "-c", "--build-constraints", "-b", "--overrides", "--resolution", "--prerelease",
			"--exclude-newer", "--index-strategy", "--keyring-provider", "--python-platform", "--link-mode", "--color",
			"--refresh-package", "--upgrade-package", "-P", "--upgrade-group", "--reinstall-package", "--torch-backend",
			"--prerelease-package", "--fork-strategy", "--exclude-newer-package", "--no-sources-package",
			"--config-setting", "-C", "--config-settings-package", "--no-build-isolation-package", "--no-build-package", "--no-binary-package":
			return valueOption
		case "--isolated", "--no-env-file", "--lfs", "--no-index", "--upgrade", "-U", "--no-sources", "--reinstall",
			"--compile-bytecode", "--no-build-isolation", "--no-build", "--no-binary", "--require-build-hashes",
			"--no-require-build-hashes", "--no-cache", "-n", "--refresh", "--managed-python", "--no-managed-python",
			"--no-python-downloads", "--quiet", "-q", "--verbose", "-v", "--system-certs", "--offline", "--no-progress", "--no-config":
			return booleanSwitch
		}
	}
	return unknownOption
}
