package routes

import (
	"os"
	"testing"
)

// TestMain keeps a developer's own CIO_HOME from winning over each test's HOME.
func TestMain(m *testing.M) {
	_ = os.Unsetenv("CIO_HOME")
	os.Exit(m.Run())
}
