package validators

import (
	"context"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/registry/internal/validators/registries"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

// The largest of 262,556 catalog versions measured in November 2026 needed nine checks.
const maxPackageOwnershipChecks = 16

// ownershipCheckIndices returns the first index of each distinct check in request
// order, or the offending package index when the distinct-check cap is exceeded.
// Keep the key in sync with all fields read by ValidatePackage and its
// registry validators, including fields they reject when present. The server
// name is shared by all entries in this request.
func ownershipCheckIndices(packages []model.Package) ([]int, int, error) {
	type ownershipKey struct {
		registryType, registryBaseURL, identifier, version, fileSHA256 string
	}
	seen := make(map[ownershipKey]struct{})
	var indices []int
	for i, pkg := range packages {
		key := ownershipKey{
			registryType:    pkg.RegistryType,
			registryBaseURL: pkg.RegistryBaseURL,
			identifier:      pkg.Identifier,
			version:         pkg.Version,
			fileSHA256:      pkg.FileSHA256,
		}
		if _, ok := seen[key]; ok {
			continue
		}
		if len(indices) == maxPackageOwnershipChecks {
			return nil, i, fmt.Errorf("package %d (%s) exceeds the limit of %d distinct package ownership checks per server version",
				i, pkg.Identifier, maxPackageOwnershipChecks)
		}
		seen[key] = struct{}{}
		indices = append(indices, i)
	}
	return indices, -1, nil
}

// packageDotSegmentFields names the fields of pkg that are exactly "." or "..".
// The npm, PyPI, NuGet and cargo validators put the identifier and version into
// request paths with url.PathEscape, which leaves "." alone, so either value
// would stay a dot segment in the URL. The identifier is checked for every
// registry type, as no type accepts a bare "." or ".." there (MCPB needs an
// HTTPS URL, OCI an image reference). The version is checked only for those
// four types and RubyGems: MCPB builds its request from the identifier alone,
// OCI refuses a version, and the OSV lookup sends the version in a JSON body.
// The RubyGems validator appends ".json" to the version, so it never stays a
// dot segment there, but no gem has such a version either. NuGet drops build
// metadata ("+...") from the version before building its URLs, so for NuGet
// what is left of the version is checked.
func packageDotSegmentFields(pkg model.Package) []string {
	var fields []string
	if isDotSegment(pkg.Identifier) {
		fields = append(fields, "identifier")
	}
	version := pkg.Version
	switch pkg.RegistryType {
	case model.RegistryTypeNuGet:
		version, _, _ = strings.Cut(version, "+")
	case model.RegistryTypeNPM, model.RegistryTypePyPI, model.RegistryTypeCargo, model.RegistryTypeRubyGems:
	default:
		return fields
	}
	if isDotSegment(version) {
		fields = append(fields, "version")
	}
	return fields
}

func isDotSegment(s string) bool {
	return s == "." || s == ".."
}

// ValidatePackage validates that the package referenced in the server configuration is:
// 1. allowed on the official registry (based on registry base url); and
// 2. owned by the publisher, by checking for a matching server name in the package metadata
func ValidatePackage(ctx context.Context, pkg model.Package, serverName string) error {
	switch pkg.RegistryType {
	case model.RegistryTypeNPM:
		return registries.ValidateNPM(ctx, pkg, serverName)
	case model.RegistryTypePyPI:
		return registries.ValidatePyPI(ctx, pkg, serverName)
	case model.RegistryTypeNuGet:
		return registries.ValidateNuGet(ctx, pkg, serverName)
	case model.RegistryTypeOCI:
		return registries.ValidateOCI(ctx, pkg, serverName)
	case model.RegistryTypeMCPB:
		return registries.ValidateMCPB(ctx, pkg, serverName)
	case model.RegistryTypeCargo:
		return registries.ValidateCargo(ctx, pkg, serverName)
	case model.RegistryTypeRubyGems:
		return registries.ValidateRubyGems(ctx, pkg, serverName)
	default:
		return fmt.Errorf("unsupported registry type: %s", pkg.RegistryType)
	}
}
