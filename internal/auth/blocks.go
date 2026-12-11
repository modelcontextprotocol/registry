package auth

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// NamespaceBlockReader returns the current policy from the primary database.
type NamespaceBlockReader interface {
	ListBlockedNamespaces(context.Context) ([]string, error)
}

var ErrNamespacePolicyUnavailable = errors.New("namespace policy unavailable")

var ErrNamespaceBlocked = errors.New("your namespace is blocked. raise an issue at https://github.com/modelcontextprotocol/registry/ if you think this is a mistake")

func (j *JWTManager) checkNamespaceBlocks(ctx context.Context, permissions []Permission) error {
	// Standalone token helpers have no store. The HTTP server supplies one.
	if j.blockedNamespaces == nil {
		return nil
	}
	for _, perm := range permissions {
		// Preserve the existing exemption for trusted global grants. Managing the
		// block list itself requires global edit authority.
		if perm.ResourcePattern == "*" {
			return nil
		}
	}
	namespaces, err := j.blockedNamespaces.ListBlockedNamespaces(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNamespacePolicyUnavailable, err)
	}
	for _, perm := range permissions {
		pattern := strings.ToLower(perm.ResourcePattern)
		ns, _, _ := strings.Cut(pattern, "/")
		for _, blocked := range namespaces {
			// A grant can be inside the blocked namespace, or a wider wildcard
			// grant can include the blocked namespace among its resources.
			if ns == blocked || strings.HasPrefix(ns, blocked+".") || isResourceMatch(blocked+"/test", pattern) {
				return ErrNamespaceBlocked
			}
		}
	}
	return nil
}
