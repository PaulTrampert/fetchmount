package version

import "testing"

// Tests are built without make's -X flag, so they see the default.
func TestDefaultIsDev(t *testing.T) {
	if Version != "dev" {
		t.Errorf("Version = %q, want dev", Version)
	}
}
