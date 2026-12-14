package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/store"
)

// usageDaemon serves a profile with photos (some pinned, downloaded),
// docs (some downloaded), an archive with nothing downloaded and a file
// whose last use isn't known.
func usageDaemon() *fakeDaemon {
	const K, M, G = 1 << 10, 1 << 20, 1 << 30
	t1, t2 := time.Date(2026, 12, 10, 14, 3, 0, 0, time.UTC), time.Date(2026, 12, 12, 9, 30, 0, 0, time.UTC)
	dir := func(name string, size, local, pinned, freeable, files, localFiles int64, last time.Time) store.UsageEntry {
		return store.UsageEntry{Name: name, Dir: true, Size: size, Local: local, Pinned: pinned, Freeable: freeable,
			Files: files, LocalFiles: localFiles, LastAccess: last}
	}
	photos := dir("Photos", 8*G, 1*G, 1*G, 0, 1203, 14, t1)
	docs := dir("docs", 1*G, 512*M, 0, 500*M, 20, 5, t2)
	archive := dir("archive", 1*G, 0, 0, 0, 3000, 0, time.Time{})
	notes := store.UsageEntry{Name: "notes.txt", Size: 1536, Local: 1536, Freeable: 1536, Files: 1, LocalFiles: 1}
	root := store.UsageEntry{Dir: true, Size: 10*G + 1536, Local: G + 512*M + 1536, Pinned: G, Freeable: 500*M + 1536,
		PinnedMissing: 2 * M, Files: 4224, LocalFiles: 20, LastAccess: t2}
	return &fakeDaemon{usage: map[string]fakeUsage{
		"": {root, []store.UsageEntry{photos, docs, notes, archive}},
		"Photos": {photos, []store.UsageEntry{
			dir("2025", 2*G, 1*G, 1*G, 0, 1000, 14, t1),
			dir("old", 6*G, 0, 0, 0, 203, 0, time.Time{}),
		}},
		"Photos/2025": {dir("2025", 2*G, 1*G, 1*G, 0, 1000, 14, t1), nil},
		"docs": {docs, []store.UsageEntry{
			{Name: "a.txt", Size: 500 * M, Local: 500 * M, Freeable: 500 * M, Files: 1, LocalFiles: 1, LastAccess: t2},
			dir("drafts", 524*M, 12*M, 0, 0, 19, 4, t1),
		}},
		"archive": {archive, []store.UsageEntry{
			dir("2019", 512*M, 0, 0, 0, 1000, 0, time.Time{}),
			dir("2020", 512*M, 0, 0, 0, 2000, 0, time.Time{}),
		}},
		"notes.txt": {notes, nil},
	}}
}

func (f *fakeDaemon) takeUsageCalls() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := strings.Join(f.usageCalls, ",")
	f.usageCalls = nil
	return s
}

func utcTimes(t *testing.T) {
	old := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = old })
}

func TestUsageDefault(t *testing.T) {
	utcTimes(t)
	d := usageDaemon()
	run, _ := cli(t, d)
	out, err := run("usage")
	if err != nil {
		t.Fatal(err)
	}
	want := `LOCAL  PINNED  FREEABLE     FILES  LAST USED         NAME
   1G      1G         0  14/1,203  2026-12-10 14:03  Photos/
 512M       0      500M      5/20  2026-12-12 09:30  docs/
 1.5K       0      1.5K       1/1  -                 notes.txt
 1.5G      1G      500M  20/4,224  2026-12-12 09:30  .
In the cloud: 10G. Pinned, not downloaded yet: 2M. Not listed: 3,000 cloud-only files (--all lists them).
`
	if out != want {
		t.Errorf("got\n%s\nwant\n%s", out, want)
	}
	if c := d.takeUsageCalls(); c != " true" {
		t.Errorf("calls %q", c)
	}
}

func TestUsageAll(t *testing.T) {
	d := usageDaemon()
	run, _ := cli(t, d)
	out, err := run("usage", "--all")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "0/3,000  -                 archive/") || strings.Contains(out, "Not listed") {
		t.Errorf("--all:\n%s", out)
	}
	if c := d.takeUsageCalls(); c != " false" {
		t.Errorf("calls %q", c)
	}
}

// -d 2 lists each folder's contents, indented below it, and asks about
// the folders with something local only.
func TestUsageDepth(t *testing.T) {
	utcTimes(t)
	d := usageDaemon()
	run, _ := cli(t, d)
	out, err := run("usage", "-d", "2")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	col := strings.Index(lines[0], "NAME")
	var names []string
	for _, l := range lines[1 : len(lines)-1] {
		names = append(names, l[col:])
	}
	if got := strings.Join(names, "|"); got != "Photos/|  2025/|docs/|  a.txt|  drafts/|notes.txt|." {
		t.Errorf("rows %q:\n%s", got, out)
	}
	// Photos/old is left out too.
	if !strings.HasSuffix(out, "Not listed: 3,203 cloud-only files (--all lists them).\n") {
		t.Errorf("not listed:\n%s", out)
	}
	if c := d.takeUsageCalls(); c != " true,Photos true,docs true" {
		t.Errorf("calls %q", c)
	}
	// -d 0: only the total.
	out, err = run("usage", "-d", "0")
	if err != nil || strings.Count(out, "\n") != 3 || !strings.Contains(out, "  .\n") || !strings.Contains(out, "In the cloud: 10G.") {
		t.Errorf("-d 0: %v\n%s", err, out)
	}
	if _, err := run("usage", "-d", "-1"); err == nil {
		t.Error("-d -1 accepted")
	}
}

// A folder with nothing downloaded has only its total row, and says what
// isn't listed.
func TestUsageNothingLocal(t *testing.T) {
	d := usageDaemon()
	run, _ := cli(t, d)
	out, err := run("usage", "archive")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 3 || !strings.HasSuffix(lines[1], "0/3,000  -          archive") ||
		lines[2] != "In the cloud: 1G. Not listed: 3,000 cloud-only files (--all lists them)." {
		t.Errorf("got\n%s", out)
	}
	if c := d.takeUsageCalls(); c != "archive true" {
		t.Errorf("calls %q", c)
	}
	// A file: its own row only.
	out, err = run("usage", "notes.txt")
	if lines := strings.Split(strings.TrimSpace(out), "\n"); err != nil || len(lines) != 3 ||
		!strings.HasSuffix(lines[1], "notes.txt") || lines[2] != "In the cloud: 1.5K." {
		t.Errorf("file: %v\n%s", err, out)
	}
	if _, err := run("usage", "missing"); err == nil {
		t.Error("a missing path accepted")
	}
}

func TestUsageJSON(t *testing.T) {
	d := usageDaemon()
	run, local := cli(t, d)
	out, err := run("usage", "--json", "-d", "2")
	if err != nil {
		t.Fatal(err)
	}
	var root usageNode
	if err := json.Unmarshal([]byte(out), &root); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if root.Path != local || !root.Dir || root.Files != 4224 || root.PinnedMissing != 2<<20 || len(root.Children) != 3 {
		t.Fatalf("root %+v", root)
	}
	p, n := root.Children[0], root.Children[2]
	if p.Path != filepath.Join(local, "Photos") || len(p.Children) != 1 || p.Children[0].Path != filepath.Join(local, "Photos/2025") ||
		p.LastAccess == nil || *p.LastAccess != time.Date(2026, 12, 10, 14, 3, 0, 0, time.UTC).Unix() {
		t.Errorf("Photos %+v", p)
	}
	if p.Children[0].Children != nil {
		t.Errorf("below -d 2: %+v", p.Children[0].Children)
	}
	if n.Path != filepath.Join(local, "notes.txt") || n.Dir || n.LastAccess != nil || n.Children != nil {
		t.Errorf("notes.txt %+v", n)
	}
	if !strings.Contains(out, `"last_access":null`) {
		t.Errorf("unknown last use isn't null: %s", out)
	}
}

// Outside the profile's folder, usage reports on all of it.
func TestUsageOutsideMount(t *testing.T) {
	d := usageDaemon()
	run, local := cli(t, d)
	os.Chdir(t.TempDir())
	out, err := run("usage")
	if err != nil || !strings.Contains(out, "  "+local+"\n") {
		t.Errorf("%v\n%s", err, out)
	}
	if c := d.takeUsageCalls(); c != " true" {
		t.Errorf("calls %q", c)
	}
	// Inside a folder of it: that folder.
	os.Chdir(filepath.Join(local, "docs"))
	if out, err := run("usage"); err != nil || !strings.Contains(out, "a.txt") {
		t.Errorf("in docs: %v\n%s", err, out)
	}
	if c := d.takeUsageCalls(); c != "docs true" {
		t.Errorf("calls %q", c)
	}
}
