package v0

// PublishFailure extends the existing problem response. A missing retry hint
// means callers must not automatically repeat a publish.
type PublishFailure struct {
	Code              string `json:"code"`
	Retryable         bool   `json:"retryable"`
	RetryAfterSeconds int    `json:"retryAfterSeconds,omitempty"`
	RegistryType      string `json:"registryType,omitempty"`
}

const (
	TokenExpired               = "token_expired"
	TokenInvalid               = "token_invalid"
	PermissionDenied           = "permission_denied"
	InvalidSchema              = "invalid_schema"
	VersionHeld                = "version_held"
	VersionAlreadyExists       = "version_already_exists"
	PackageVersionNotFound     = "package_version_not_found"
	PackageOwnershipFailed     = "package_ownership_failed"
	PackageRegistryUnavailable = "package_registry_unavailable"
	PackageInvalid             = "package_invalid"
)
