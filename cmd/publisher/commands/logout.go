package commands

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
)

var legacyIntermediateFiles = []string{
	".mcpregistry_github_token",
	".mcpregistry_registry_token",
}

func LogoutCommand() error {
	// Clean the working directory even when the home directory is unavailable.
	paths := slices.Clone(legacyIntermediateFiles)
	tokenPath, cleanupErr := tokenFilePath()
	if cleanupErr == nil {
		paths = append(paths, tokenPath)
	}
	if homeDir, err := os.UserHomeDir(); err == nil {
		paths = append(paths, filepath.Join(homeDir, LegacyTokenFileName))
		for _, name := range legacyIntermediateFiles {
			paths = append(paths, filepath.Join(homeDir, name))
		}
	}

	removed := false
	for _, path := range paths {
		info, err := os.Lstat(path)
		if err == nil {
			// Remove links themselves. Never follow one or remove a directory.
			if !info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
				continue
			}
			err = os.Remove(path)
		}
		switch {
		case err == nil:
			removed = true
		case !os.IsNotExist(err):
			cleanupErr = errors.Join(cleanupErr, err)
		}
	}
	if cleanupErr != nil {
		return fmt.Errorf("failed to remove saved credentials: %w", cleanupErr)
	}
	if !removed {
		_, _ = fmt.Fprintln(os.Stdout, "Not logged in")
		return nil
	}
	_, _ = fmt.Fprintln(os.Stdout, "✓ Successfully logged out")
	return nil
}
