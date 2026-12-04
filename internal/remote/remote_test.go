package remote

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/fs/hash"
	"golang.org/x/net/webdav"

	"github.com/PaulTrampert/fetchmount/internal/store"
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

func TestRcloneWrites(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := New(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	read := func(p string) string {
		b, err := os.ReadFile(filepath.Join(dir, p))
		if err != nil {
			return "<" + err.Error() + ">"
		}
		return string(b)
	}
	mt := time.Unix(1750000000, 0)
	if err := r.Mkdir(ctx, "a/b"); err != nil {
		t.Fatal(err)
	}
	if err := r.Mkdir(ctx, "a/b"); err != nil {
		t.Errorf("Mkdir existing: %v", err)
	}
	e, err := r.Put(ctx, "a/b/f.txt", strings.NewReader("one"), 3, mt)
	if err != nil || e.Size != 3 || !e.MTime.Equal(mt) || e.Name != "f.txt" {
		t.Fatalf("Put = %+v, %v", e, err)
	}
	if _, err := r.Put(ctx, "a/b/f.txt", strings.NewReader("two!"), 4, mt); err != nil || read("a/b/f.txt") != "two!" {
		t.Errorf("Put over existing: %v, content %q", err, read("a/b/f.txt"))
	}
	r.Put(ctx, "a/g.txt", strings.NewReader("gee"), 3, mt)
	// File move, replacing an existing file.
	if err := r.Move(ctx, "a/g.txt", "a/b/f.txt", false); err != nil || read("a/b/f.txt") != "gee" {
		t.Errorf("Move over file: %v, content %q", err, read("a/b/f.txt"))
	}
	if err := r.Move(ctx, "a/g.txt", "a/h.txt", false); !errors.Is(err, ErrNotFound) {
		t.Errorf("Move missing: %v", err)
	}
	// Directory move, replacing an empty directory.
	r.Mkdir(ctx, "c")
	if err := r.Move(ctx, "a/b", "c", true); err != nil || read("c/f.txt") != "gee" {
		t.Errorf("Move dir: %v, content %q", err, read("c/f.txt"))
	}
	if err := r.Move(ctx, "a/b", "d", true); !errors.Is(err, ErrNotFound) {
		t.Errorf("Move missing dir: %v", err)
	}
	if err := r.Delete(ctx, "c/f.txt"); err != nil {
		t.Errorf("Delete: %v", err)
	}
	if err := r.Delete(ctx, "c/f.txt"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Delete missing: %v", err)
	}
	if err := r.Rmdir(ctx, "c"); err != nil {
		t.Errorf("Rmdir: %v", err)
	}
	if err := r.Rmdir(ctx, "c"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Rmdir missing: %v", err)
	}
	r.Put(ctx, "a/x", strings.NewReader(""), 0, mt)
	if err := r.Rmdir(ctx, "a"); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("Rmdir non-empty: %v", err)
	}
}

func TestRcloneStatAndCapabilities(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "sub"), 0o755)
	os.WriteFile(filepath.Join(dir, "sub", "a.txt"), []byte("hello"), 0o644)
	mt := time.Unix(1700000000, 0)
	os.Chtimes(filepath.Join(dir, "sub", "a.txt"), mt, mt)
	r, err := New(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	e, err := r.Stat(ctx, "sub/a.txt")
	if err != nil || e.Kind != store.KindFile || e.Size != 5 || !e.MTime.Equal(mt) || e.Name != "a.txt" {
		t.Errorf("Stat(file) = %+v, %v", e, err)
	}
	if e, err := r.Stat(ctx, "sub"); err != nil || e.Kind != store.KindDir {
		t.Errorf("Stat(dir) = %+v, %v", e, err)
	}
	if _, err := r.Stat(ctx, "sub/missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Stat(missing) err = %v", err)
	}
	if p := r.Precision(); p <= 0 || p > time.Second {
		t.Errorf("Precision = %v", p)
	}
	// The local backend has no change notifications: it is polled.
	ok, err := r.ChangeNotify(ctx, func(string, bool) {}, time.Minute)
	if ok || err != nil {
		t.Errorf("ChangeNotify = %v, %v", ok, err)
	}
}

func put(t *testing.T, r *Rclone, p, content string) {
	t.Helper()
	if _, err := r.Put(context.Background(), p, strings.NewReader(content), int64(len(content)), time.Unix(1700000000, 0)); err != nil {
		t.Fatalf("put %s: %v", p, err)
	}
}

func read(t *testing.T, r *Rclone, p string) string {
	t.Helper()
	rc, _, err := r.Open(context.Background(), p)
	if err != nil {
		return "<" + err.Error() + ">"
	}
	defer rc.Close()
	b, _ := io.ReadAll(rc)
	return string(b)
}

// The memory backend is bucket-based like S3: no empty directories, no
// server-side Move or DirMove (only Copy).
func TestRcloneBucketBased(t *testing.T) {
	ctx := context.Background()
	r, err := New(ctx, ":memory:bucket-"+strings.ToLower(t.Name()))
	if err != nil {
		t.Fatal(err)
	}
	if tr := r.Traits(); !tr.NoEmptyDirs || tr.CaseInsensitive {
		t.Errorf("Traits = %+v", tr)
	}
	put(t, r, "d/a.txt", "aaa")
	put(t, r, "d/sub/b.txt", "bee")
	if err := r.Move(ctx, "d", "e", true); err != nil {
		t.Fatalf("Move dir: %v", err)
	}
	if got := read(t, r, "e/a.txt") + read(t, r, "e/sub/b.txt"); got != "aaabee" {
		t.Errorf("after move: %q", got)
	}
	// Bucket-based remotes list a directory that is gone as empty.
	if es, err := r.List(ctx, "d"); len(es) != 0 || (err != nil && !errors.Is(err, ErrNotFound)) {
		t.Errorf("List(d) after move: %v, %v", es, err)
	}

	// An earlier attempt moved part of the tree, then stopped.
	put(t, r, "f/x.txt", "x")
	put(t, r, "g/y.txt", "y")
	if err := r.Move(ctx, "f", "g", true); err != nil {
		t.Fatalf("finishing a move: %v", err)
	}
	if got := read(t, r, "g/x.txt") + read(t, r, "g/y.txt"); got != "xy" {
		t.Errorf("after finishing: %q", got)
	}

	// File move by copy + delete, replacing the destination.
	put(t, r, "h.txt", "new")
	put(t, r, "i.txt", "old")
	if err := r.Move(ctx, "h.txt", "i.txt", false); err != nil {
		t.Fatal(err)
	}
	if got := read(t, r, "i.txt"); got != "new" {
		t.Errorf("i.txt = %q", got)
	}
	if _, err := r.Stat(ctx, "h.txt"); !errors.Is(err, ErrNotFound) {
		t.Errorf("h.txt still there: %v", err)
	}
}

// A change of case on a case-insensitive remote mustn't delete the file
// as "the destination being replaced".
func TestRcloneCaseOnlyRename(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := New(ctx, ":local,case_insensitive=true:"+dir)
	if err != nil {
		t.Fatal(err)
	}
	if !r.Traits().CaseInsensitive {
		t.Fatal("not case-insensitive")
	}
	put(t, r, "a.txt", "keep me")
	put(t, r, "d/b.txt", "me too")
	if err := r.Move(ctx, "a.txt", "A.txt", false); err != nil {
		t.Fatal(err)
	}
	if got := read(t, r, "A.txt"); got != "keep me" {
		t.Errorf("A.txt = %q", got)
	}
	if err := r.Move(ctx, "d", "D", true); err != nil {
		t.Fatal(err)
	}
	if got := read(t, r, "D/b.txt"); got != "me too" {
		t.Errorf("D/b.txt = %q", got)
	}
}

// A plain WebDAV server: no hashes, and modification times are the
// server's own (set when a file is written).
func TestRcloneWebDAV(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	srv := httptest.NewServer(&webdav.Handler{FileSystem: webdav.Dir(dir), LockSystem: webdav.NewMemLS()})
	defer srv.Close()
	r, err := New(ctx, ":webdav,vendor=other,url='"+srv.URL+"':")
	if err != nil {
		t.Fatal(err)
	}
	if r.HashType() != hash.None || r.Traits() != (Traits{}) {
		t.Errorf("hash %v, traits %+v", r.HashType(), r.Traits())
	}
	e, err := r.Put(ctx, "d/a.txt", strings.NewReader("aaa"), 3, time.Unix(1700000000, 0))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond) // a later listing, in a later second
	es, err := r.List(ctx, "d")
	if err != nil || len(es) != 1 {
		t.Fatalf("List(d) = %+v, %v", es, err)
	}
	// What an upload returns is what later listings show, or every upload
	// would look like a change made by someone else.
	if !es[0].Version().Same(e.Version(), r.Precision()) {
		t.Errorf("listing %+v differs from the upload's result %+v", es[0], e)
	}
	if err := r.Move(ctx, "d", "e", true); err != nil {
		t.Fatal(err)
	}
	if got := read(t, r, "e/a.txt"); got != "aaa" {
		t.Errorf("e/a.txt = %q", got)
	}
}
