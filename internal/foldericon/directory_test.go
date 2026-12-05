package foldericon

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func ours(name string) string {
	return "[Desktop Entry]\n" + note + "\n" + marker + name + "\nIcon=" + name + "\n"
}

func TestDirectory(t *testing.T) {
	for _, tc := range []struct {
		desc  string
		old   *string // nil: no file
		name  string
		force bool
		want  *string // nil: remove the file
		write bool
	}{
		{desc: "new file", name: "folder-cloud", want: p(ours("folder-cloud")), write: true},
		{desc: "no icon, no file", old: nil, name: "", write: false},
		{desc: "unchanged", old: p(ours("folder-cloud")), name: "folder-cloud", want: p(ours("folder-cloud"))},
		{desc: "ours replaced (theme changed)", old: p(ours("folder-cloud")), name: "folder-remote",
			want: p(ours("folder-remote")), write: true},
		{desc: "ours removed", old: p(ours("folder-cloud")), name: "", want: nil, write: true},
		{desc: "the user's kept", old: p("[Desktop Entry]\nIcon=folder-red\n"), name: "folder-cloud",
			want: p("[Desktop Entry]\nIcon=folder-red\n")},
		// KConfig keeps or drops the marker when Dolphin saves the user's
		// icon; either way the icon isn't ours.
		{desc: "the user's, marker left", old: p("[Desktop Entry]\n" + marker + "folder-cloud\nIcon=folder-red\n"),
			name: "folder-remote", want: p("[Desktop Entry]\n" + marker + "folder-cloud\nIcon=folder-red\n")},
		{desc: "the user's not removed", old: p("[Desktop Entry]\nIcon=folder-red\n"), name: "",
			want: p("[Desktop Entry]\nIcon=folder-red\n")},
		{desc: "the user's, forced", old: p("[Desktop Entry]\nIcon=folder-red\n"), name: "folder-cloud", force: true,
			want: p(ours("folder-cloud")), write: true},
		{desc: "empty icon is not the user's", old: p("[Desktop Entry]\nIcon=\n"), name: "folder-cloud",
			want: p(ours("folder-cloud")), write: true},
		{desc: "other settings kept", old: p("[Desktop Entry]\nName=x\n\n[Dolphin]\nViewMode=1\n"), name: "folder-cloud",
			want:  p("[Desktop Entry]\n" + note + "\n" + marker + "folder-cloud\nIcon=folder-cloud\nName=x\n\n[Dolphin]\nViewMode=1\n"),
			write: true},
		{desc: "group added before others", old: p("[Dolphin]\nViewMode=1\n"), name: "folder-cloud",
			want: p(ours("folder-cloud") + "\n[Dolphin]\nViewMode=1\n"), write: true},
		{desc: "other settings kept on removal", old: p(ours("folder-cloud") + "Name=x\n"), name: "",
			want: p("[Desktop Entry]\nName=x\n"), write: true},
		{desc: "Icon in another group isn't the folder's", old: p("[Other]\nIcon=x\n"), name: "folder-cloud",
			want: p(ours("folder-cloud") + "\n[Other]\nIcon=x\n"), write: true},
		{desc: "a stub's emptiness", old: p(""), name: "", want: nil, write: true},
	} {
		var old []byte
		if tc.old != nil {
			old = []byte(*tc.old)
		}
		got, write := Directory(old, tc.name, tc.force)
		if write != tc.write {
			t.Errorf("%s: write = %v, want %v", tc.desc, write, tc.write)
		}
		switch {
		case tc.want == nil && got != nil:
			t.Errorf("%s: got\n%s\nwant removal", tc.desc, got)
		case tc.want != nil && string(got) != *tc.want:
			t.Errorf("%s: got\n%s\nwant\n%s", tc.desc, got, *tc.want)
		}
	}
}

func p(s string) *string { return &s }

func TestWatchKDE(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	changed := make(chan struct{}, 10)
	if err := WatchKDE(ctx, 50*time.Millisecond, func() { changed <- struct{}{} }); err != nil {
		t.Fatal(err)
	}
	// Other files don't count.
	os.WriteFile(filepath.Join(dir, "dolphinrc"), []byte("x"), 0o644)
	select {
	case <-changed:
		t.Fatal("called for another file")
	case <-time.After(300 * time.Millisecond):
	}
	// KConfig saves by renaming a new file into place.
	tmp := filepath.Join(dir, "kdeglobals.new")
	os.WriteFile(tmp, []byte("[Icons]\nTheme=other\n"), 0o644)
	if err := os.Rename(tmp, filepath.Join(dir, "kdeglobals")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	case <-time.After(5 * time.Second):
		t.Fatal("not called after kdeglobals changed")
	}
	if th := KDETheme(); th != "other" {
		t.Errorf("KDETheme = %q", th)
	}
}
