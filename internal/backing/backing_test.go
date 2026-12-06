package backing

import (
	"bytes"
	"crypto/md5"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func TestOpenRefusesForeignDirectory(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "precious.txt"), []byte("x"), 0o644)
	if _, err := Open(dir); !errors.Is(err, ErrNotEmpty) {
		t.Errorf("err = %v", err)
	}
	if _, err := Open(filepath.Join(dir, "missing")); err == nil {
		t.Error("opened a missing directory")
	}
	// An empty directory becomes a store, and stays one.
	empty := t.TempDir()
	d, err := Open(empty)
	if err != nil {
		t.Fatal(err)
	}
	d.Close()
	os.WriteFile(filepath.Join(empty, "f"), nil, 0o644)
	d, err = Open(empty)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	d.Close()
}

func TestStubsAndFiles(t *testing.T) {
	root := t.TempDir()
	d, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := d.Mkdir("a", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := d.Mkdir("a", 0o755); err != nil {
		t.Errorf("Mkdir existing: %v", err)
	}
	if err := d.MakeStub("a/s"); err != nil {
		t.Fatal(err)
	}
	st, err := d.Stat("a/s")
	if err != nil || !IsStub(st) {
		t.Fatalf("stub stat = %+v, %v", st, err)
	}
	if err := d.MakeStub("a/s"); err != nil {
		t.Errorf("MakeStub existing: %v", err)
	}
	// Outside the store (e.g. with the daemon down), a stub can't be read.
	if os.Getuid() != 0 {
		if _, err := os.ReadFile(filepath.Join(root, "a/s")); !errors.Is(err, os.ErrPermission) {
			t.Errorf("reading a stub directly: %v", err)
		}
	}

	f, err := d.OpenFile("a/f", os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("content")
	f.Close()
	st, _ = d.Stat("a/f")
	if IsStub(st) || !IsRegular(st) || st.Size != 7 {
		t.Errorf("file stat = %+v", st)
	}
	mt := time.Unix(1700000000, 5)
	if err := d.Utimes("a/f", nil, &mt); err != nil {
		t.Fatal(err)
	}
	if err := d.Chmod("a/f", 0o600); err != nil {
		t.Fatal(err)
	}
	st, _ = d.Stat("a/f")
	if st.Mtim.Nano() != mt.UnixNano() || st.Mode&0o777 != 0o600 {
		t.Errorf("after utimes/chmod: %+v", st)
	}
	if err := d.Rename("a/f", "a/g"); err != nil {
		t.Fatal(err)
	}
	st2, _ := d.Stat("a/g")
	if Sig(st2) != Sig(st) {
		t.Error("rename changed the signature")
	}
	names, _ := d.ReadDir("")
	if len(names) != 1 || names[0] != "a" {
		t.Errorf("root names = %v (the store's own directory must be hidden)", names)
	}
	names, _ = d.ReadDir("a")
	sort.Strings(names)
	if len(names) != 2 || names[0] != "g" || names[1] != "s" {
		t.Errorf("names = %v", names)
	}
	if err := d.Rmdir("a"); err == nil {
		t.Error("Rmdir of a non-empty directory")
	}
	if err := d.Unlink("a/g"); err != nil {
		t.Error(err)
	}
	if err := d.RemoveAll("a"); err != nil {
		t.Error(err)
	}
	if _, err := d.Stat("a"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("after RemoveAll: %v", err)
	}
}

func TestTempFinishAndSnapshot(t *testing.T) {
	d, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	f, rel, err := d.CreateTemp(7)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("downloaded")
	mt := time.Unix(1600000000, 0)
	sig, err := Finish(f, 0o644, mt)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Rename(rel, "x"); err != nil {
		t.Fatal(err)
	}
	st, _ := d.Stat("x")
	if Sig(st) != sig || st.Mode&0o777 != 0o644 || !time.Unix(0, st.Mtim.Nano()).Equal(mt) {
		t.Errorf("committed file: %+v, sig %s vs %s", st, Sig(st), sig)
	}

	h := md5.New()
	snap, err := d.Snapshot("x", h)
	if err != nil {
		t.Fatal(err)
	}
	// The original changes; the snapshot doesn't.
	g, _ := d.OpenFile("x", os.O_WRONLY|os.O_TRUNC, 0)
	g.WriteString("changed")
	g.Close()
	b, _ := io.ReadAll(snap)
	snap.Close()
	want := md5.Sum([]byte("downloaded"))
	if string(b) != "downloaded" || !bytes.Equal(h.Sum(nil), want[:]) {
		t.Errorf("snapshot = %q", b)
	}

	g, rel2, _ := d.CreateTemp(8)
	d.Discard(g, rel2)
	h2, rel3, _ := d.CreateTemp(9)
	h2.Close()
	if err := d.CleanTemp(); err != nil {
		t.Fatal(err)
	}
	for _, r := range []string{rel2, rel3} {
		if _, err := d.Stat(r); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s left behind: %v", r, err)
		}
	}
	names, _ := d.readDir(UploadDir)
	if len(names) != 0 {
		t.Errorf("snapshots left behind: %v", names)
	}
}

func TestTrash(t *testing.T) {
	root := t.TempDir()
	d, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	os.MkdirAll(filepath.Join(root, "dir", "sub"), 0o755)
	os.WriteFile(filepath.Join(root, "dir", "sub", "f"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(root, "g"), []byte("y"), 0o644)
	old := time.Unix(1000, 0)
	if err := d.Trash("dir", old); err != nil {
		t.Fatal(err)
	}
	if err := d.Trash("g", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "dir")); !os.IsNotExist(err) {
		t.Error("dir still in place")
	}
	if b, err := os.ReadFile(filepath.Join(root, TrashDir, "1000000000000-dir", "sub", "f")); err != nil || string(b) != "x" {
		t.Errorf("trashed content: %q, %v", b, err)
	}
	if err := d.CleanTemp(); err != nil {
		t.Fatal(err)
	}
	if err := d.CleanTrash(time.Unix(2000, 0)); err != nil {
		t.Fatal(err)
	}
	names, _ := d.readDir(TrashDir)
	if len(names) != 1 || !strings.HasSuffix(names[0], "-g") {
		t.Errorf("after cleaning: %v (want only the recent g)", names)
	}
}

// Touch must raise IN_ATTRIB in the parent's watch, named after the root,
// and leave the times as they were.
func TestTouch(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "Cloud")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	d, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	before, err := d.Stat("")
	if err != nil {
		t.Fatal(err)
	}

	for name, touch := range map[string]func() error{
		"Touch":     d.Touch,
		"TouchPath": func() error { return TouchPath(root) },
	} {
		t.Run(name, func(t *testing.T) {
			in, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
			if err != nil {
				t.Fatal(err)
			}
			defer unix.Close(in)
			if _, err := unix.InotifyAddWatch(in, parent, unix.IN_ATTRIB); err != nil {
				t.Fatal(err)
			}
			if err := touch(); err != nil {
				t.Fatal(err)
			}
			buf := make([]byte, 4096)
			n, err := unix.Read(in, buf)
			if err != nil {
				t.Fatalf("no inotify event: %v", err)
			}
			ev := (*unix.InotifyEvent)(unsafe.Pointer(&buf[0]))
			got := strings.TrimRight(string(buf[unix.SizeofInotifyEvent:unix.SizeofInotifyEvent+ev.Len]), "\x00")
			if n < unix.SizeofInotifyEvent || ev.Mask&unix.IN_ATTRIB == 0 || got != "Cloud" {
				t.Errorf("event %#x %q, want IN_ATTRIB Cloud", ev.Mask, got)
			}
			after, err := d.Stat("")
			if err != nil {
				t.Fatal(err)
			}
			if after.Atim != before.Atim || after.Mtim != before.Mtim {
				t.Errorf("times changed: %v %v, were %v %v", after.Atim, after.Mtim, before.Atim, before.Mtim)
			}
		})
	}
}
