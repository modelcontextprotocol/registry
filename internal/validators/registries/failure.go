package registries

import "fmt"

// ValidationError retains a stable classification through the validator's error chain.
// Only known registry types and codes are supplied at the error site.
type ValidationError struct {
	RegistryType string
	Code         string
	Err          error
}

func (f *ValidationError) Error() string { return f.Err.Error() }
func (f *ValidationError) Unwrap() error { return f.Err }

func failuref(registryType, code, format string, args ...any) error {
	return &ValidationError{RegistryType: registryType, Code: code, Err: fmt.Errorf(format, args...)}
}
