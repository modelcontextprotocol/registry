package registries

import (
	"context"

	"github.com/modelcontextprotocol/registry/pkg/model"
)

// ValidateCargoREADME exposes the package-private validateCargoREADME to the
// external _test package so httptest-driven tests can exercise the README-fetch
// and mcp-name token-match pipeline against a mock server, bypassing the
// exact-baseURL guard that the public ValidateCargo enforces.
//
// Intended for cargo_test.go's positive-path and transient-error tests only.
var ValidateCargoREADME = validateCargoREADME

// ValidatePyPIPackage and ValidateNPMPackage expose the package-private
// validatePyPIPackage / validateNPMPackage to the external _test package so
// httptest-driven tests can exercise the metadata fetch and status-disambiguation
// pipeline (missing package vs missing/unpropagated version vs transient upstream)
// against a mock server, bypassing the exact-baseURL guard that the public
// ValidatePyPI / ValidateNPM enforce.
var (
	ValidatePyPIPackage = func(ctx context.Context, pkg model.Package, name string) error {
		return validatePyPIPackage(ctx, pkg, name, true)
	}
	ValidateNPMPackage = validateNPMPackage
)
