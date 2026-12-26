package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/PaulTrampert/fetchmount/internal/frontend/fuse"
)

// status of a folder lists what is in it, but a locked one, which looks
// empty, is named itself (#158).
func TestStatusOfFolders(t *testing.T) {
	dir := t.TempDir()
	set := func(p, st string) {
		if err := syscall.Setxattr(p, fuse.StatusXattr, []byte(st), 0); err != nil {
			t.Skipf("no user xattrs here: %v", err)
		}
	}
	locked, file := filepath.Join(dir, "locked"), filepath.Join(dir, "a.txt")
	os.Mkdir(locked, 0o755)
	os.WriteFile(file, nil, 0o644)
	set(dir, fuse.StatusDir)
	set(locked, fuse.StatusLocked)
	set(file, fuse.StatusLocal)
	run := func(p string) string {
		var out bytes.Buffer
		c := statusCmd()
		c.SetOut(&out)
		c.SetArgs([]string{p})
		if err := c.Execute(); err != nil {
			t.Fatal(err)
		}
		return strings.Join(strings.Fields(out.String()), " ")
	}
	if got, want := run(locked), "locked "+locked; got != want {
		t.Errorf("a locked folder: %q, want %q", got, want)
	}
	if got, want := run(dir), "local "+file+" locked "+locked; got != want {
		t.Errorf("its parent: %q, want %q", got, want)
	}
}
