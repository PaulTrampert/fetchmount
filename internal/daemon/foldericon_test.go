package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/PaulTrampert/fetchmount/internal/backing"
	"github.com/PaulTrampert/fetchmount/internal/config"
)

// iconEnv sets up the user's icon themes: "cloudy" has folder-cloud,
// "plain" only folder-remote. KDE's theme is cloudy.
func iconEnv(t *testing.T) (setTheme func(string)) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	t.Setenv("XDG_DATA_DIRS", filepath.Join(dir, "none"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("XDG_CONFIG_DIRS", filepath.Join(dir, "none"))
	for th, icon := range map[string]string{"cloudy": "folder-cloud", "plain": "folder-remote"} {
		d := filepath.Join(dir, "data", "icons", th)
		os.MkdirAll(filepath.Join(d, "places"), 0o755)
		os.WriteFile(filepath.Join(d, "index.theme"), []byte("[Icon Theme]\nDirectories=places\n\n[places]\nSize=64\n"), 0o644)
		os.WriteFile(filepath.Join(d, "places", icon+".svg"), nil, 0o644)
	}
	os.MkdirAll(filepath.Join(dir, "config"), 0o755)
	setTheme = func(th string) {
		os.WriteFile(filepath.Join(dir, "config", "kdeglobals"), []byte("[Icons]\nTheme="+th+"\n"), 0o644)
	}
	setTheme("cloudy")
	return setTheme
}

func readIcon(t *testing.T, local string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(local, ".directory"))
	if err != nil {
		return ""
	}
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, "Icon="); ok {
			return v
		}
	}
	return ""
}

func TestUpdateFolderIcon(t *testing.T) {
	setTheme := iconEnv(t)
	local := t.TempDir()
	back, err := backing.Open(local)
	if err != nil {
		t.Fatal(err)
	}
	defer back.Close()
	p := &config.Profile{Name: "p", Remote: "srv:x"}

	// Written.
	if changed, err := UpdateFolderIcon(back, FolderIcon(p), false); err != nil || !changed {
		t.Fatalf("first write: %v %v", changed, err)
	}
	if got := readIcon(t, local); got != "folder-cloud" {
		t.Errorf("icon %q, want folder-cloud", got)
	}
	if changed, _ := UpdateFolderIcon(back, FolderIcon(p), false); changed {
		t.Error("rewritten with nothing changed")
	}
	// Nothing left behind in the store's temporary directory.
	if ents, _ := os.ReadDir(filepath.Join(local, backing.TmpDir)); len(ents) > 0 {
		t.Errorf("left in tmp: %v", ents)
	}

	// Rewritten when KDE's theme changes.
	setTheme("plain")
	if changed, err := UpdateFolderIcon(back, FolderIcon(p), false); err != nil || !changed {
		t.Fatalf("theme change: %v %v", changed, err)
	}
	if got := readIcon(t, local); got != "folder-remote" {
		t.Errorf("icon %q after the theme change, want folder-remote", got)
	}

	// The user's icon is kept, unless forced.
	os.WriteFile(filepath.Join(local, ".directory"), []byte("[Desktop Entry]\nIcon=folder-red\n"), 0o644)
	setTheme("cloudy")
	if changed, _ := UpdateFolderIcon(back, FolderIcon(p), false); changed {
		t.Error("the user's icon replaced")
	}
	if got := readIcon(t, local); got != "folder-red" {
		t.Errorf("icon %q, want the user's folder-red", got)
	}
	if changed, err := UpdateFolderIcon(back, FolderIcon(p), true); err != nil || !changed {
		t.Fatalf("forced: %v %v", changed, err)
	}
	if got := readIcon(t, local); got != "folder-cloud" {
		t.Errorf("icon %q after forcing, want folder-cloud", got)
	}

	// A stub left from when .directory synced is replaced.
	os.Remove(filepath.Join(local, ".directory"))
	if err := back.MakeStub(".directory"); err != nil {
		t.Fatal(err)
	}
	if changed, err := UpdateFolderIcon(back, FolderIcon(p), false); err != nil || !changed {
		t.Fatalf("over a stub: %v %v", changed, err)
	}
	if got := readIcon(t, local); got != "folder-cloud" {
		t.Errorf("icon %q over a stub, want folder-cloud", got)
	}

	// A directory of that name is left alone.
	os.Remove(filepath.Join(local, ".directory"))
	os.Mkdir(filepath.Join(local, ".directory"), 0o755)
	if changed, err := UpdateFolderIcon(back, FolderIcon(p), false); err != nil || changed {
		t.Errorf("over a directory: %v %v", changed, err)
	}
}
