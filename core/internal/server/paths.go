package server

import (
	"os"
	"path/filepath"
)

// configDirOverride is set by tests to redirect persisted state to a temp dir.
var configDirOverride string

// osUserConfigDir returns <user config>/blocks.
func osUserConfigDir() (string, error) {
	if configDirOverride != "" {
		return configDirOverride, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "blocks"), nil
}
