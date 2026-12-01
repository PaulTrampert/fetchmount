package backing

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCommitAndCleanup(t *testing.T) {
	dir := t.TempDir()
	d, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	tmp, _ := d.CreateTemp(7)
	tmp.WriteString("data")
	if err := d.Commit(tmp, 7); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(d.Path(7)); string(b) != "data" || !d.Exists(7) {
		t.Errorf("content = %q", b)
	}
	f, err := d.OpenFile(7)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()

	// Leftover temp files are removed on open.
	left, _ := d.CreateTemp(8)
	left.Close()
	if _, err := Open(dir); err != nil {
		t.Fatal(err)
	}
	if ents, _ := os.ReadDir(filepath.Join(dir, "tmp")); len(ents) != 0 {
		t.Errorf("tmp not cleaned: %v", ents)
	}
	if err := d.Remove(7); err != nil || d.Exists(7) {
		t.Errorf("Remove: %v", err)
	}
	if err := d.Remove(7); err != nil {
		t.Errorf("Remove twice: %v", err)
	}
}
