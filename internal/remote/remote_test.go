package remote

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rclone/rclone/fs/hash"

	"github.com/PaulTrampert/cloud-fs/internal/store"
)

func TestRcloneLocal(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "sub"), 0o755)
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello"), 0o644)
	mt := time.Unix(1700000000, 0)
	os.Chtimes(filepath.Join(dir, "a.txt"), mt, mt)
	os.WriteFile(filepath.Join(dir, "sub", "b.txt"), []byte("bee"), 0o644)

	r, err := New(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if r.HashType() == hash.None {
		t.Error("local backend should have a hash type")
	}
	es, err := r.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]store.Entry{}
	for _, e := range es {
		got[e.Name] = e
	}
	if a := got["a.txt"]; a.Kind != store.KindFile || a.Size != 5 || !a.MTime.Equal(mt) || a.Hash != "" {
		t.Errorf("a.txt = %+v (local hashes are slow, so none expected)", a)
	}
	if s := got["sub"]; s.Kind != store.KindDir {
		t.Errorf("sub = %+v", s)
	}
	es, err = r.List(ctx, "sub")
	if err != nil || len(es) != 1 || es[0].Name != "b.txt" {
		t.Errorf("List(sub) = %+v, %v", es, err)
	}
	if _, err := r.List(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("List(missing) err = %v", err)
	}

	rc, e, err := r.Open(ctx, "sub/b.txt")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if string(b) != "bee" || e.Size != 3 || e.Name != "b.txt" {
		t.Errorf("Open = %q, %+v", b, e)
	}
	for _, p := range []string{"nope", "sub"} {
		if _, _, err := r.Open(ctx, p); !errors.Is(err, ErrNotFound) {
			t.Errorf("Open(%s) err = %v", p, err)
		}
	}
}

func TestNewFileIsError(t *testing.T) {
	f := filepath.Join(t.TempDir(), "f")
	os.WriteFile(f, nil, 0o644)
	if _, err := New(context.Background(), f); err == nil {
		t.Error("expected error for a file remote")
	}
}
