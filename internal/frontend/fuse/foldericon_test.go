//go:build fuse

package fuse

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/PaulTrampert/fetchmount/internal/remote/remotetest"
)

// The root's .directory (issue #64) is the daemon's: shown read-only,
// never uploaded, and a remote one is hidden. A .directory in a subfolder
// is the user's and syncs both ways.
func TestFolderIconFile(t *testing.T) {
	e := mount(t, true)
	ctx := context.Background()
	names := func() []string {
		ents, err := os.ReadDir(e.mnt)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, d := range ents {
			out = append(out, d.Name())
		}
		return out
	}
	if _, err := os.Stat(e.p(".directory")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stat before it is written: %v", err)
	}
	// KIO reads the .directory of a folder with a size only.
	if fi, err := os.Stat(e.mnt); err != nil || fi.Size() == 0 {
		t.Errorf("the root's size: %v", err)
	}

	// Written behind the mount, as the daemon does.
	write := func(content string) {
		t.Helper()
		if err := e.nodes.Backing().WriteFile(".directory", []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		e.fsys.FolderIconChanged()
	}
	rootTime := func() time.Time {
		fi, err := os.Stat(e.mnt)
		if err != nil {
			t.Fatal(err)
		}
		return fi.ModTime()
	}
	before := rootTime()
	write("[Desktop Entry]\nIcon=folder-cloud\n")
	// The root's time changes, at once, as a local directory's does: KIO
	// reads the folder's icon again only if its attributes changed.
	if after := rootTime(); !after.After(before) {
		t.Errorf("the root's time didn't change: %v, then %v", before, after)
	}
	fi, err := os.Stat(e.p(".directory"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode() != 0o444 || fi.Size() != 34 {
		t.Errorf("mode %v size %d", fi.Mode(), fi.Size())
	}
	if !slices.Contains(names(), ".directory") {
		t.Errorf("not listed: %v", names())
	}
	if b, err := os.ReadFile(e.p(".directory")); err != nil || string(b) != "[Desktop Entry]\nIcon=folder-cloud\n" {
		t.Errorf("read %q, %v", b, err)
	}
	if got := xattr(t, e.p(".directory")); got != StatusLocalOnly {
		t.Errorf("status %q", got)
	}

	// Read-only.
	os.WriteFile(e.p("other"), []byte("x"), 0o644)
	for _, c := range []struct {
		what string
		err  error
		want syscall.Errno
	}{
		{"write", os.WriteFile(e.p(".directory"), []byte("mine"), 0o644), syscall.EACCES},
		{"remove", os.Remove(e.p(".directory")), syscall.EPERM},
		{"rename away", os.Rename(e.p(".directory"), e.p("moved")), syscall.EPERM},
		{"rename over", os.Rename(e.p("other"), e.p(".directory")), syscall.EPERM},
		{"chmod", os.Chmod(e.p(".directory"), 0o644), syscall.EPERM},
		{"mkdir", os.Mkdir(e.p(".directory"), 0o755), syscall.EEXIST},
	} {
		if !errors.Is(c.err, c.want) {
			t.Errorf("%s: err = %v, want %v", c.what, c.err, c.want)
		}
	}

	// Rewritten: the new content is read at once, not the cached pages.
	write("[Desktop Entry]\nIcon=folder-remote\n")
	if b, err := os.ReadFile(e.p(".directory")); err != nil || string(b) != "[Desktop Entry]\nIcon=folder-remote\n" {
		t.Errorf("read after rewrite %q, %v", b, err)
	}

	// A remote .directory at the root is hidden; one in a subfolder shows.
	e.r.AddFile(".directory", "the remote's")
	e.r.AddFile("empty/.directory", "[Desktop Entry]\nIcon=folder-blue\n")
	if err := e.watch.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the subfolder's remote .directory", func() bool {
		b, err := os.ReadFile(e.p("empty/.directory"))
		return err == nil && string(b) == "[Desktop Entry]\nIcon=folder-blue\n"
	})
	if b, _ := os.ReadFile(e.p(".directory")); string(b) != "[Desktop Entry]\nIcon=folder-remote\n" {
		t.Errorf("the remote's root .directory shown: %q", b)
	}
	if n := slices.Index(names(), ".directory"); n < 0 || slices.Index(names()[n+1:], ".directory") >= 0 {
		t.Errorf("listed once? %v", names())
	}

	// A .directory written in a subfolder is uploaded.
	if err := os.WriteFile(e.p("docs/.directory"), []byte("[Desktop Entry]\nIcon=folder-red\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	eventually(t, "docs/.directory uploaded", e.remoteHas("docs/.directory", "[Desktop Entry]\nIcon=folder-red\n"))
	eventually(t, "other uploaded", e.remoteHas("other", "x"))
	// By now the root's would have been uploaded too, had it been queued.
	time.Sleep(200 * time.Millisecond)
	if c, _ := e.r.Content(".directory"); c != "the remote's" {
		t.Errorf("the remote's root .directory is now %q", c)
	}
	if n := e.r.Calls(remotetest.OpPut, ".directory") + e.r.Calls(remotetest.OpPutIf, ".directory"); n != 0 {
		t.Errorf("%d uploads of the root's .directory", n)
	}

	// Removed behind the mount: gone from the mount.
	if err := e.nodes.Backing().Unlink(".directory"); err != nil {
		t.Fatal(err)
	}
	e.fsys.FolderIconChanged()
	if _, err := os.Stat(e.p(".directory")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stat after removal: %v", err)
	}
}

// GNOME Files reads the root's info, its GVfs metadata (the folder icon)
// with it, again only on an event in its parent's watch (issue #84). A
// change to the mount root raises none there; touching the store under
// the mount, the parent's entry, does, and the mount stays as it was.
func TestTouchUnderMount(t *testing.T) {
	e := mount(t, false)
	saw := inotifyWatch(t, filepath.Dir(e.mnt))
	if err := e.nodes.Backing().Touch(); err != nil {
		t.Fatal(err)
	}
	if !saw(unix.IN_ATTRIB, filepath.Base(e.mnt)) {
		t.Error("no IN_ATTRIB for the mount root in its parent")
	}
	if b, err := os.ReadFile(e.p("hello.txt")); err != nil || string(b) != "hello, world\n" {
		t.Errorf("read through the mount after: %q, %v", b, err)
	}
}
