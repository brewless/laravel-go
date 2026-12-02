package brewless

import (
	"os"
	"testing"
)

// TestMain never lets a test run the test binary as the application: it
// would run every test again. A test that needs the application's commands
// sets its own.
func TestMain(m *testing.M) {
	directory, err := os.MkdirTemp("", "brewless-app")
	if err != nil {
		panic(err)
	}
	script := directory + "/app"
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		panic(err)
	}
	executable = func() (string, error) { return script, nil }

	code := m.Run()
	_ = os.RemoveAll(directory)
	os.Exit(code)
}
