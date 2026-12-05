package foldericon

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCandidates(t *testing.T) {
	for _, tc := range []struct {
		typ, vendor string
		want        string
	}{
		{"onedrive", "", "folder-onedrive folder-cloud folder-remote"},
		{"drive", "", "folder-gdrive folder-cloud folder-remote"},
		{"dropbox", "", "folder-dropbox folder-cloud folder-remote"},
		{"webdav", "nextcloud", "folder-nextcloud folder-cloud folder-remote"},
		{"webdav", "owncloud", "folder-owncloud folder-cloud folder-remote"},
		{"webdav", "other", "folder-cloud folder-remote"},
		{"sftp", "", "folder-cloud folder-remote"},
		// A wrapper gets no branded name, whatever it wraps.
		{"crypt", "", "folder-cloud folder-remote"},
		{"", "", "folder-cloud folder-remote"},
	} {
		if got := strings.Join(Candidates(tc.typ, tc.vendor), " "); got != tc.want {
			t.Errorf("%s/%s: %s, want %s", tc.typ, tc.vendor, got, tc.want)
		}
	}
}

// theme writes a fake icon theme under base: its index.theme and an empty
// icon file for each name, in places/<size>.
func theme(t *testing.T, base, name, inherits string, icons ...string) {
	t.Helper()
	dir := filepath.Join(base, name)
	idx := "[Icon Theme]\nName=" + name + "\nDirectories=places/16,places/scalable\n"
	if inherits != "" {
		idx += "Inherits=" + inherits + "\n"
	}
	idx += "\n[places/16]\nSize=16\n\n[places/scalable]\nSize=64\nType=Scalable\n"
	if err := os.MkdirAll(filepath.Join(dir, "places", "16"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(dir, "places", "scalable"), 0o755)
	if err := os.WriteFile(filepath.Join(dir, "index.theme"), []byte(idx), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, ic := range icons {
		os.WriteFile(filepath.Join(dir, "places", "scalable", ic+".svg"), nil, 0o644)
	}
}

func TestResolve(t *testing.T) {
	sys, user := t.TempDir(), t.TempDir()
	// Breeze-like: branded and generic names; its folder-nextcloud is missing.
	theme(t, sys, "breezy", "hicolor", "folder", "folder-onedrive", "folder-cloud", "folder-remote")
	// Adwaita-like: only folder-remote.
	theme(t, sys, "adwaitish", "hicolor", "folder", "folder-remote")
	// A theme of its own that inherits from the Breeze-like one, in the
	// user's directory.
	theme(t, user, "mine", "breezy", "folder")
	// Nothing at all, not even the generic names.
	theme(t, sys, "bare", "", "folder")
	theme(t, sys, "hicolor", "")
	th := Theme{Dirs: []string{user, sys}}

	nc := Candidates("webdav", "nextcloud")
	for _, tc := range []struct {
		theme string
		names []string
		want  string
	}{
		{"breezy", Candidates("onedrive", ""), "folder-onedrive"},
		{"breezy", nc, "folder-cloud"}, // branded missing
		{"mine", Candidates("onedrive", ""), "folder-onedrive"},
		{"mine", nc, "folder-cloud"},
		{"adwaitish", Candidates("onedrive", ""), "folder-remote"},
		{"bare", nc, ""},
		{"no-such-theme", nc, ""},
	} {
		if got := th.Resolve(tc.theme, tc.names); got != tc.want {
			t.Errorf("%s %v: %q, want %q", tc.theme, tc.names, got, tc.want)
		}
	}
	// No dash-stripping: "folder" exists everywhere, but isn't a candidate.
	if got := th.Resolve("bare", []string{"folder-onedrive"}); got != "" {
		t.Errorf("fell back to %q", got)
	}

	// A theme change: hicolor gains folder-cloud (an app installed one),
	// so a theme with nothing of its own now finds it through hicolor.
	os.WriteFile(filepath.Join(sys, "hicolor", "places", "scalable", "folder-cloud.svg"), nil, 0o644)
	if got := th.Resolve("bare", nc); got != "folder-cloud" {
		t.Errorf("after hicolor gained folder-cloud: %q", got)
	}
}

func TestInheritanceCycle(t *testing.T) {
	sys := t.TempDir()
	theme(t, sys, "a", "b")
	theme(t, sys, "b", "a", "folder-remote")
	theme(t, sys, "hicolor", "")
	th := Theme{Dirs: []string{sys}}
	if got := th.chain("a"); !slices.Equal(got, []string{"a", "b", "hicolor"}) {
		t.Errorf("chain %v", got)
	}
	if got := th.Resolve("a", Candidates("sftp", "")); got != "folder-remote" {
		t.Errorf("resolve %q", got)
	}
}

func TestKDETheme(t *testing.T) {
	home, sys := t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("XDG_CONFIG_DIRS", sys)
	if got := KDETheme(); got != "breeze" {
		t.Errorf("default %q", got)
	}
	os.WriteFile(filepath.Join(sys, "kdeglobals"), []byte("[General]\nTheme=x\n[Icons]\nTheme=breeze-dark\n"), 0o644)
	if got := KDETheme(); got != "breeze-dark" {
		t.Errorf("system %q", got)
	}
	os.WriteFile(filepath.Join(home, "kdeglobals"), []byte("[Icons]\nTheme=Papirus\n"), 0o644)
	if got := KDETheme(); got != "Papirus" {
		t.Errorf("user %q", got)
	}
}
