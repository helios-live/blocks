package server

import (
	"os"
	"testing"
)

// testConfigDir is the package-wide config directory for tests. Without it,
// New/trackSession/sessionDir would read and write the developer's real
// ~/Library/Application Support/blocks state, leaking test sessions into the
// running app and clobbering its settings.
var testConfigDir string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "blocks-test-config")
	if err != nil {
		panic(err)
	}
	testConfigDir = dir
	configDirOverride = dir
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
