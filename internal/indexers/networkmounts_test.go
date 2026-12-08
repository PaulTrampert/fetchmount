package indexers

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAddToList(t *testing.T) {
	const entry, value = "/home/u/Cloud/", "/home/u/Cloud/"
	for _, tc := range []struct{ name, in, want string }{
		{"no file", "", "[General]\nNfsPaths=/home/u/Cloud/\n"},
		{"other sections only", "[Other]\na=1\n",
			"[General]\nNfsPaths=/home/u/Cloud/\n\n[Other]\na=1\n"},
		{"General without the key", "[General]\nEnableOptimizations=false\n\n[X]\nb=2\n",
			"[General]\nNfsPaths=/home/u/Cloud/\nEnableOptimizations=false\n\n[X]\nb=2\n"},
		{"one entry", "[General]\nNfsPaths=/mnt/nfs/\nSmbPaths=/mnt/smb/\n",
			"[General]\nNfsPaths=/mnt/nfs/, /home/u/Cloud/\nSmbPaths=/mnt/smb/\n"},
		{"two entries, one quoted", "[General]\nNfsPaths=/a/, \"/b,c/\"\n",
			"[General]\nNfsPaths=/a/, \"/b,c/\", /home/u/Cloud/\n"},
		{"empty list", "[General]\nNfsPaths=@Invalid()\n", "[General]\nNfsPaths=/home/u/Cloud/\n"},
		{"empty value, no newline", "[General]\nNfsPaths=", "[General]\nNfsPaths=/home/u/Cloud/\n"},
		{"CRLF", "[General]\r\nNfsPaths = /a/\r\n", "[General]\r\nNfsPaths = /a/, /home/u/Cloud/\r\n"},
		{"key in another section", "[X]\nNfsPaths=/a/\n",
			"[General]\nNfsPaths=/home/u/Cloud/\n\n[X]\nNfsPaths=/a/\n"},
		{"already there", "[General]\nNfsPaths=/a/, /home/u/Cloud/\n", ""},
		{"already there, alone", "[General]\nNfsPaths=/home/u/Cloud/\n", ""},
		{"already there, quoted", "[General]\nNfsPaths=\"/home/u/Cloud/\" , /a/\n", ""},
		{"already there, escaped", "[General]\nNfsPaths=/home/u/\\x43loud/\n", ""},
	} {
		got, err := addToList([]byte(tc.in), "NfsPaths", entry, value)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if tc.want == "" {
			if got != nil {
				t.Errorf("%s: changed to %q", tc.name, got)
			}
			continue
		}
		if string(got) != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}
	for _, in := range []string{
		"[General]\nNfsPaths=@Variant(\\0)\n",
		"[General]\nNfsPaths=/a/, \\\n /b/\n",
	} {
		if _, err := addToList([]byte(in), "NfsPaths", entry, value); err == nil {
			t.Errorf("%q: no error", in)
		}
	}
}

// The values are what QSettings writes for these strings (Qt 6.10).
func TestINIEscape(t *testing.T) {
	for in, want := range map[string]string{
		"/home/u/Cloud/":    "/home/u/Cloud/",
		"/home/u/My Cloud/": "/home/u/My Cloud/",
		"/home/u/a,b/":      `"/home/u/a,b/"`,
		"/home/u/a;b=c/":    `"/home/u/a;b=c/"`,
		`/home/u/"q"\x/`:    `/home/u/\"q\"\\x/`,
		"/home/u/é/":        "/home/u/é/",
		"/home/u/end /":     "/home/u/end /",
	} {
		got, err := iniEscape(in)
		if err != nil || got != want {
			t.Errorf("iniEscape(%q) = %q, %v; want %q", in, got, err, want)
		}
		if l := iniUnescapeList(got); !reflect.DeepEqual(l, []string{in}) {
			t.Errorf("round trip of %q: %q", in, l)
		}
	}
	if _, err := iniEscape("/home/u/a\nb/"); err == nil {
		t.Error("a newline was accepted")
	}
}

func TestINIUnescapeList(t *testing.T) {
	for in, want := range map[string][]string{
		"/a/":                   {"/a/"},
		"/a/, /b/":              {"/a/", "/b/"},
		"  /a/  ,/b/ ":          {"/a/", "/b/"},
		`" /a/ ", /b/`:          {" /a/ ", "/b/"},
		`"/a,b/", "c;d"`:        {"/a,b/", "c;d"},
		`/a\\b/, /c\"d/, /e\t/`: {`/a\b/`, `/c"d/`, "/e\t/"},
		`/x\x41/, /o\101/`:      {"/xA/", "/oA/"},
		`/big\xffffffff/`:       {"/big\uFFFD/"}, // past Unicode: no wrap-around
		`/end\x20 `:             {"/end "},       // escaped spaces stay
		`/a\ b/`:                {"/ab/"},        // an unknown escape is dropped
		"@@at":                  {"@at"},
		"/a/,":                  {"/a/", ""},
	} {
		if got := iniUnescapeList(in); !reflect.DeepEqual(got, want) {
			t.Errorf("iniUnescapeList(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMarkSlow(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	file := filepath.Join(cfg, "network_mounts")

	added, err := markSlow("/home/u/Cloud")
	if err != nil || !added {
		t.Fatalf("first: %v %v", added, err)
	}
	if got, _ := os.ReadFile(file); string(got) != "[General]\nNfsPaths=/home/u/Cloud/\n" {
		t.Errorf("file %q", got)
	}
	if added, err := markSlow("/home/u/Cloud/"); err != nil || added {
		t.Errorf("again: %v %v", added, err)
	}
	if _, err := os.Stat(file + ".lock"); !os.IsNotExist(err) {
		t.Errorf("lock left behind: %v", err)
	}
	os.Chmod(file, 0o600)
	if added, err := markSlow("/home/u/Other"); err != nil || !added {
		t.Errorf("second mount: %v %v", added, err)
	}
	if got, _ := os.ReadFile(file); string(got) != "[General]\nNfsPaths=/home/u/Cloud/, /home/u/Other/\n" {
		t.Errorf("file %q", got)
	}
	if st, _ := os.Stat(file); st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", st.Mode())
	}
	if _, err := markSlow("Cloud"); err == nil {
		t.Error("a relative path was accepted")
	}
}

// Daemons of several profiles start together at login.
func TestMarkSlowConcurrent(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := markSlow(fmt.Sprintf("/m/%d", i)); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	got, _ := os.ReadFile(filepath.Join(cfg, "network_mounts"))
	for i := range 8 {
		if !strings.Contains(string(got), fmt.Sprintf("/m/%d/", i)) {
			t.Errorf("/m/%d/ lost: %q", i, got)
		}
	}
}

func TestQSettingsLock(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	lock := filepath.Join(cfg, "network_mounts.lock")
	oldWait := lockWait
	t.Cleanup(func() { lockWait = oldWait })
	lockWait = 300 * time.Millisecond
	host, _ := os.Hostname()

	// Held by a live process (this one): we wait, then give up.
	os.WriteFile(lock, fmt.Appendf(nil, "%d\ndolphin\n%s\n", os.Getpid(), host), 0o644)
	if _, err := markSlow("/home/u/Cloud"); err == nil {
		t.Error("took a live lock")
	}
	// Its owner has gone: taken over.
	os.WriteFile(lock, fmt.Appendf(nil, "%d\ndolphin\n%s\n", 1<<30, host), 0o644)
	if _, err := markSlow("/home/u/Cloud"); err != nil {
		t.Errorf("dead owner: %v", err)
	}
	// Old: taken over too.
	os.WriteFile(lock, fmt.Appendf(nil, "%d\ndolphin\n%s\n", os.Getpid(), host), 0o644)
	old := time.Now().Add(-time.Minute)
	os.Chtimes(lock, old, old)
	if _, err := markSlow("/home/u/Other"); err != nil {
		t.Errorf("stale lock: %v", err)
	}
}
