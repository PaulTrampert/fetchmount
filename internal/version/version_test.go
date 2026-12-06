package version

import "testing"

// Tests are built without make's -X flags, so they see the defaults.
func TestDefaults(t *testing.T) {
	if Version != "dev" {
		t.Errorf("Version = %q, want dev", Version)
	}
	if Commit != "" {
		t.Errorf("Commit = %q, want empty", Commit)
	}
}
