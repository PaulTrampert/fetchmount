package dbusapi

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/PaulTrampert/fetchmount/internal/activity"
	"github.com/PaulTrampert/fetchmount/internal/dbustest"
	"github.com/PaulTrampert/fetchmount/internal/node"
	"github.com/PaulTrampert/fetchmount/internal/status"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

type fake struct {
	mu       sync.Mutex
	hydrated []string
	resolved []string
	paused   []bool
	pins     []string
	freed    []string
	// iconResets counts ResetFolderIcon calls.
	iconResets int
	// metadataChanges counts FolderMetadataChanged calls.
	metadataChanges int
}

func (f *fake) Pin(ctx context.Context, rel string, pinned bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pins = append(f.pins, fmt.Sprintf("%s=%v", rel, pinned))
	return nil
}

func (f *fake) Free(ctx context.Context, rel string, unpin bool) (node.FreeResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.freed = append(f.freed, fmt.Sprintf("%s/%v", rel, unpin))
	if rel == "d" {
		return node.FreeResult{Files: 2, Bytes: 300, Kept: []node.Kept{{Path: "d/open.txt", Reason: node.KeptOpen}}}, nil
	}
	return node.FreeResult{Files: 1, Bytes: 5}, nil
}

func (f *fake) Usage(ctx context.Context, rel string, localOnly bool) (store.UsageEntry, []store.UsageEntry, error) {
	switch rel {
	case "a.txt":
		return store.UsageEntry{Name: "a.txt", Size: 5, Local: 5, Freeable: 5, Files: 1, LocalFiles: 1,
			LastAccess: time.Unix(1800000000, 5e8)}, nil, nil
	case "d":
		kids := []store.UsageEntry{
			{Name: "e", Dir: true, Size: 7, Local: 7, Pinned: 7, Files: 2, LocalFiles: 2, LastAccess: time.Unix(1800000100, 0)},
			{Name: "c", Dir: true, Size: 100, PinnedMissing: 100, Files: 1},
		}
		if localOnly {
			kids = kids[:1]
		}
		return store.UsageEntry{Name: "d", Dir: true, Size: 107, Local: 7, Pinned: 7, PinnedMissing: 100, Files: 3, LocalFiles: 2,
			LastAccess: time.Unix(1800000100, 0)}, kids, nil
	}
	return store.UsageEntry{}, nil, store.ErrNotFound
}

// WebURL gives an address for a.txt, an error for d/c.txt, and NotFound
// for anything else.
func (f *fake) WebURL(ctx context.Context, rel string) (string, error) {
	switch rel {
	case "a.txt":
		return "https://web.example/a", nil
	case "d/c.txt":
		return "", errors.New("it isn't in the cloud yet")
	}
	return "", store.ErrNotFound
}

func (f *fake) Pause(ctx context.Context, paused bool) error {
	f.mu.Lock()
	f.paused = append(f.paused, paused)
	f.mu.Unlock()
	return nil
}

func (f *fake) ResetFolderIcon(ctx context.Context) error {
	f.mu.Lock()
	f.iconResets++
	f.mu.Unlock()
	return nil
}

func (f *fake) FolderMetadataChanged(ctx context.Context) error {
	f.mu.Lock()
	f.metadataChanges++
	f.mu.Unlock()
	return nil
}

func (f *fake) Activity(ctx context.Context) ([]activity.Event, error) {
	return []activity.Event{
		{Time: time.Unix(1800000100, 0), Kind: activity.Move, Path: "a.txt", To: "d/a.txt"},
		{Time: time.Unix(1800000000, 0), Kind: activity.Upload, Path: "a.txt", Err: "quota exceeded"},
	}, nil
}

func (f *fake) Status(ctx context.Context, rel string) (string, status.Flags, error) {
	switch rel {
	case "a.txt":
		return "local", status.Flags{}, nil
	case "d/c.txt":
		return "conflict", status.Flags{Conflict: true}, nil
	case "p.txt":
		return "pinned", status.Flags{Pinned: true}, nil
	case "":
		return "dir", status.Flags{}, nil
	}
	return "", status.Flags{}, store.ErrNotFound
}

func (f *fake) Hydrate(ctx context.Context, rel string) error {
	if rel == "bad" {
		return errors.New("remote is offline")
	}
	f.mu.Lock()
	f.hydrated = append(f.hydrated, rel)
	f.mu.Unlock()
	return nil
}

func (f *fake) Conflicts(ctx context.Context) ([]*store.Conflict, error) {
	return []*store.Conflict{{ID: 3, Kind: store.ConflictBothChanged, Path: "d/c.txt", CopyPath: "d/c (conflict).txt",
		Created: time.Unix(1800000000, 0)}}, nil
}

func (f *fake) Resolve(ctx context.Context, id int64, keep string) error {
	f.mu.Lock()
	f.resolved = append(f.resolved, keep)
	f.mu.Unlock()
	return nil
}

func (f *fake) Refresh(ctx context.Context) error { return errors.New("remote is offline") }

func (f *fake) Info(ctx context.Context) (map[string]any, error) {
	return map[string]any{"remote": "srv:data", "files": int64(3)}, nil
}

func setup(t *testing.T) (*Service, *Client, *fake, *dbus.Conn) {
	t.Helper()
	addr := dbustest.Bus(t)
	f := &fake{}
	s, err := Serve(dbustest.Conn(t, addr), "work-1", "/home/u/Cloud", f)
	if err != nil {
		t.Fatal(err)
	}
	cc := dbustest.Conn(t, addr)
	return s, NewClient(cc, "work-1"), f, cc
}

func TestBusName(t *testing.T) {
	for in, want := range map[string]string{
		"work":   "org.fetchmount.Daemon.work",
		"work-1": "org.fetchmount.Daemon.work_2d1",
		"a.b_c":  "org.fetchmount.Daemon.a_2eb_5fc",
		"2nd":    "org.fetchmount.Daemon._32nd",
	} {
		if got := BusName(in); got != want {
			t.Errorf("BusName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestProfileOf(t *testing.T) {
	for _, p := range []string{"work", "work-1", "a.b_c", "2nd", "Ünï"} {
		if got, ok := ProfileOf(BusName(p)); !ok || got != p {
			t.Errorf("ProfileOf(BusName(%q)) = %q, %v", p, got, ok)
		}
	}
	for _, name := range []string{"org.fetchmount.Daemon", "org.fetchmount.Daemon.", "org.fetchmount.Tray",
		"org.fetchmount.DaemonX.work", "org.fetchmount.Daemon.a_2", "org.fetchmount.Daemon.a_zz", ":1.42"} {
		if got, ok := ProfileOf(name); ok {
			t.Errorf("ProfileOf(%q) = %q, want not a daemon", name, got)
		}
	}
}

// oldAPI is a daemon's API from before GetVersion.
type oldAPI struct{}

func (oldAPI) Refresh() *dbus.Error { return nil }

// The running daemons are found by their bus names, and each says which
// build it is; one from before GetVersion says nothing, without an error.
func TestRunningAndVersion(t *testing.T) {
	addr := dbustest.Bus(t)
	for _, p := range []string{"work-1", "home"} {
		if _, err := Serve(dbustest.Conn(t, addr), p, "/home/u/"+p, &fake{}); err != nil {
			t.Fatal(err)
		}
	}
	// A daemon that predates GetVersion: the interface without it.
	old := dbustest.Conn(t, addr)
	if err := old.Export(oldAPI{}, Path, Iface); err != nil {
		t.Fatal(err)
	}
	if _, err := old.RequestName(BusName("old"), dbus.NameFlagDoNotQueue); err != nil {
		t.Fatal(err)
	}
	other := dbustest.Conn(t, addr)
	if _, err := other.RequestName("org.fetchmount.Tray", dbus.NameFlagDoNotQueue); err != nil {
		t.Fatal(err)
	}
	cc := dbustest.Conn(t, addr)
	ctx := context.Background()
	got, err := Running(ctx, cc)
	if err != nil || !slices.Equal(got, []string{"home", "old", "work-1"}) {
		t.Fatalf("Running = %v, %v", got, err)
	}
	v, c, err := NewClient(cc, "work-1").Version(ctx)
	if err != nil || v != "dev" || c != "" {
		t.Errorf("Version = %q, %q, %v; want the test binary's (dev, no commit)", v, c, err)
	}
	if v, c, err := NewClient(cc, "old").Version(ctx); err != nil || v != "" || c != "" {
		t.Errorf("old daemon's Version = %q, %q, %v; want nothing and no error", v, c, err)
	}
	if _, _, err := NewClient(cc, "gone").Version(ctx); !errors.Is(err, ErrNotRunning) {
		t.Errorf("Version of a daemon that isn't running: %v", err)
	}
}

func TestMethods(t *testing.T) {
	_, c, f, _ := setup(t)
	ctx := context.Background()
	st, err := c.Status(ctx, []string{"/home/u/Cloud/a.txt", "d/c.txt", "/home/u/Cloud", "/elsewhere/x", "missing", "p.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if len(st) != 4 || st["/home/u/Cloud/a.txt"].Status != "local" || st["d/c.txt"].Flags != FlagConflict ||
		st["/home/u/Cloud"].Status != "dir" || st["p.txt"].Flags != FlagPinned {
		t.Errorf("status %+v", st)
	}
	if err := c.Pin(ctx, []string{"/home/u/Cloud/d", "a.txt"}, true); err != nil {
		t.Fatal(err)
	}
	if err := c.Pin(ctx, []string{"/elsewhere"}, false); err == nil {
		t.Error("pin outside the mount accepted")
	}
	n, kept, err := c.Free(ctx, []string{"/home/u/Cloud/d", "a.txt"}, true)
	if err != nil || n != 305 || len(kept) != 1 || kept[0] != (KeptEntry{"/home/u/Cloud/d/open.txt", "open"}) {
		t.Errorf("free: %d %+v %v", n, kept, err)
	}
	f.mu.Lock()
	if got := strings.Join(f.pins, ","); got != "d=true,a.txt=true" {
		t.Errorf("pins %s", got)
	}
	if got := strings.Join(f.freed, ","); got != "d/true,a.txt/true" {
		t.Errorf("freed %s", got)
	}
	f.mu.Unlock()
	if err := c.Hydrate(ctx, []string{"/home/u/Cloud/d", "x.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Hydrate(ctx, []string{"bad"}); err == nil || !strings.Contains(err.Error(), "offline") {
		t.Errorf("hydrate error %v", err)
	}
	if err := c.Hydrate(ctx, []string{"/etc/passwd"}); err == nil {
		t.Error("path outside the mount accepted")
	}
	f.mu.Lock()
	if got := strings.Join(f.hydrated, ","); got != "d,x.txt" {
		t.Errorf("hydrated %s", got)
	}
	f.mu.Unlock()

	cs, err := c.Conflicts(ctx)
	if err != nil || len(cs) != 1 || cs[0].Path != "/home/u/Cloud/d/c.txt" || cs[0].CopyPath != "/home/u/Cloud/d/c (conflict).txt" ||
		cs[0].Kind != "both-changed" || cs[0].Created != 1800000000 {
		t.Errorf("conflicts %+v, %v", cs, err)
	}
	if err := c.Resolve(ctx, "/home/u/Cloud/d/c (conflict).txt", "local"); err != nil {
		t.Fatal(err)
	}
	if err := c.Resolve(ctx, "a.txt", "local"); err == nil || !strings.Contains(err.Error(), "no unresolved conflict") {
		t.Errorf("resolve without conflict: %v", err)
	}
	if err := c.Refresh(ctx); err == nil || !strings.Contains(err.Error(), "offline") {
		t.Errorf("refresh %v", err)
	}
	info, err := c.Info(ctx)
	if err != nil || info["remote"] != "srv:data" || info["files"] != int64(3) {
		t.Errorf("info %v, %v", info, err)
	}
}

func TestUsage(t *testing.T) {
	if sig := dbus.SignatureOf(UsageEntry{}).String(); sig != "(sbtttttuux)" {
		t.Errorf("UsageEntry is %s", sig)
	}
	_, c, _, _ := setup(t)
	ctx := context.Background()
	self, kids, err := c.Usage(ctx, "/home/u/Cloud/d", false)
	if err != nil {
		t.Fatal(err)
	}
	want := UsageEntry{"/home/u/Cloud/d", true, 107, 7, 7, 0, 100, 3, 2, 1800000100}
	if self != want {
		t.Errorf("self %+v", self)
	}
	if len(kids) != 2 || kids[0] != (UsageEntry{"/home/u/Cloud/d/e", true, 7, 7, 7, 0, 0, 2, 2, 1800000100}) ||
		kids[1] != (UsageEntry{"/home/u/Cloud/d/c", true, 100, 0, 0, 0, 100, 1, 0, 0}) {
		t.Errorf("children %+v", kids)
	}
	if _, kids, err := c.Usage(ctx, "d", true); err != nil || len(kids) != 1 {
		t.Errorf("local only: %+v %v", kids, err)
	}
	// A file: no children (an empty array, not an error).
	self, kids, err = c.Usage(ctx, "/home/u/Cloud/a.txt", false)
	if err != nil || len(kids) != 0 || self != (UsageEntry{"/home/u/Cloud/a.txt", false, 5, 5, 0, 5, 0, 1, 1, 1800000000}) {
		t.Errorf("file: %+v %+v %v", self, kids, err)
	}
	if _, _, err := c.Usage(ctx, "/elsewhere/x", false); err == nil || !strings.Contains(err.Error(), "is not in /home/u/Cloud") {
		t.Errorf("outside the mount: %v", err)
	}
	if _, _, err := c.Usage(ctx, "missing", false); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("missing: %v", err)
	}
}

func TestWebURL(t *testing.T) {
	_, c, _, cc := setup(t)
	ctx := context.Background()
	if u, err := c.WebURL(ctx, "/home/u/Cloud/a.txt"); err != nil || u != "https://web.example/a" {
		t.Errorf("WebURL = %q, %v", u, err)
	}
	// The GTK extensions and the Dolphin plugin call it by name.
	var u string
	if err := cc.Object(BusName("work-1"), Path).Call(Iface+".WebURL", 0, "a.txt").Store(&u); err != nil || u != "https://web.example/a" {
		t.Errorf("WebURL(s) → s: %q, %v", u, err)
	}
	if _, err := c.WebURL(ctx, "/home/u/Cloud/d/c.txt"); err == nil || !strings.Contains(err.Error(), "/home/u/Cloud/d/c.txt: it isn't in the cloud yet") {
		t.Errorf("not uploaded: %v", err)
	}
	if _, err := c.WebURL(ctx, "/elsewhere/x"); err == nil || !strings.Contains(err.Error(), "is not in /home/u/Cloud") {
		t.Errorf("outside the mount: %v", err)
	}
}

func TestNotRunning(t *testing.T) {
	addr := dbustest.Bus(t)
	c := NewClient(dbustest.Conn(t, addr), "nope")
	if _, err := c.Conflicts(context.Background()); !errors.Is(err, ErrNotRunning) && !strings.Contains(err.Error(), ErrNotRunning.Error()) {
		t.Errorf("err = %v", err)
	}
}

func TestFolderIconChanged(t *testing.T) {
	s, _, _, cc := setup(t)
	cc.AddMatchSignal(dbus.WithMatchInterface(KDirNotify))
	cc.AddMatchSignal(dbus.WithMatchInterface(Iface), dbus.WithMatchMember("StatusChanged"))
	ch := make(chan *dbus.Signal, 10)
	cc.Signal(ch)
	s.FolderIconChanged()
	got := map[string]any{}
	timeout := time.After(2 * time.Second)
	for len(got) < 2 {
		select {
		case sig := <-ch:
			got[sig.Name] = sig.Body[0]
		case <-timeout:
			t.Fatalf("signals %v", got)
		}
	}
	if v, _ := got[KDirNotify+".FilesChanged"].([]string); len(v) != 1 || v[0] != "file:///home/u/Cloud" {
		t.Errorf("FilesChanged %v", got[KDirNotify+".FilesChanged"])
	}
	if v, _ := got[Iface+".StatusChanged"].([]string); len(v) != 1 || v[0] != "/home/u/Cloud" {
		t.Errorf("StatusChanged %v", got[Iface+".StatusChanged"])
	}
}

// holdBatches makes batched signals wait for the test to call flush,
// rather than Interval: calls spread over longer than that, on a busy
// machine, would be two batches (#86).
func holdBatches(t *testing.T) {
	old := Interval
	Interval = time.Hour
	t.Cleanup(func() { Interval = old })
}

// next returns the next signal on ch.
func next(t *testing.T, ch <-chan *dbus.Signal) *dbus.Signal {
	t.Helper()
	select {
	case sig := <-ch:
		return sig
	case <-time.After(2 * time.Second):
		t.Fatal("no signal")
		return nil
	}
}

func TestDirChanged(t *testing.T) {
	holdBatches(t)
	s, _, _, cc := setup(t)
	cc.AddMatchSignal(dbus.WithMatchInterface(KDirNotify))
	ch := make(chan *dbus.Signal, 10)
	cc.Signal(ch)
	for range 5 {
		s.DirChanged("Photos")
	}
	s.DirChanged("My Docs")
	s.DirChanged("")
	s.flush()
	var urls []string
	timeout := time.After(2 * time.Second)
	for len(urls) < 3 {
		select {
		case sig := <-ch:
			if sig.Name != KDirNotify+".FilesAdded" {
				t.Fatalf("signal %s", sig.Name)
			}
			urls = append(urls, sig.Body[0].(string))
		case <-timeout:
			t.Fatalf("signals %v", urls)
		}
	}
	sort.Strings(urls)
	if got := strings.Join(urls, " "); got != "file:///home/u/Cloud file:///home/u/Cloud/My%20Docs file:///home/u/Cloud/Photos" {
		t.Errorf("FilesAdded for %s", got)
	}
	// The next batch has only what came after: signals arrive in order.
	s.DirChanged("next")
	s.flush()
	if sig := next(t, ch); sig.Body[0] != "file:///home/u/Cloud/next" {
		t.Errorf("extra %v (should be one batch)", sig.Body)
	}
}

func TestOneDaemonPerProfile(t *testing.T) {
	addr := dbustest.Bus(t)
	if _, err := Serve(dbustest.Conn(t, addr), "p", "/m", &fake{}); err != nil {
		t.Fatal(err)
	}
	if _, err := Serve(dbustest.Conn(t, addr), "p", "/m", &fake{}); err == nil {
		t.Error("second daemon for the same profile accepted")
	}
}

func TestSignals(t *testing.T) {
	holdBatches(t)
	s, _, _, cc := setup(t)
	cc.AddMatchSignal(dbus.WithMatchInterface(Iface))
	ch := make(chan *dbus.Signal, 10)
	cc.Signal(ch)
	for range 20 {
		s.StatusChanged("a.txt")
	}
	s.StatusChanged("d/b.txt")
	s.ConflictDetected(&store.Conflict{Kind: store.ConflictLocalDeleted, Path: "x.txt"})
	s.ConnectivityChanged("offline")
	s.PauseChanged(true)
	for range 5 {
		s.ActivityChanged()
	}
	s.flush()
	got := map[string][]any{}
	count := map[string]int{}
	timeout := time.After(2 * time.Second)
	for len(got) < 5 {
		select {
		case sig := <-ch:
			got[sig.Name] = sig.Body
			count[sig.Name]++
		case <-timeout:
			t.Fatalf("signals %v", got)
		}
	}
	paths := got[Iface+".StatusChanged"][0].([]string)
	sort.Strings(paths)
	if strings.Join(paths, ",") != "/home/u/Cloud/a.txt,/home/u/Cloud/d/b.txt" {
		t.Errorf("StatusChanged %v (should be one batch)", paths)
	}
	if b := got[Iface+".ConflictDetected"]; b[0] != "/home/u/Cloud/x.txt" || b[1] != "local-deleted" {
		t.Errorf("ConflictDetected %v", b)
	}
	if b := got[Iface+".ConnectivityChanged"]; b[0] != "offline" {
		t.Errorf("ConnectivityChanged %v", b)
	}
	if b := got[Iface+".PauseChanged"]; b[0] != true {
		t.Errorf("PauseChanged %v", b)
	}
	// Up to the next batch, which signals arrive in order before.
	s.StatusChanged("next")
	s.flush()
	for sig := next(t, ch); sig.Name != Iface+".StatusChanged"; sig = next(t, ch) {
		count[sig.Name]++
	}
	if n := count[Iface+".ActivityChanged"]; n != 1 {
		t.Errorf("%d ActivityChanged signals, want one batch", n)
	}
}

func TestPauseAndActivity(t *testing.T) {
	_, c, f, _ := setup(t)
	ctx := context.Background()
	if err := c.Pause(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := c.Pause(ctx, false); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	if len(f.paused) != 2 || !f.paused[0] || f.paused[1] {
		t.Errorf("paused %v", f.paused)
	}
	f.mu.Unlock()
	if err := c.ResetFolderIcon(ctx); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	if f.iconResets != 1 {
		t.Errorf("ResetFolderIcon called %d times", f.iconResets)
	}
	f.mu.Unlock()
	if err := c.FolderMetadataChanged(ctx); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	if f.metadataChanges != 1 {
		t.Errorf("FolderMetadataChanged called %d times", f.metadataChanges)
	}
	f.mu.Unlock()
	evs, err := c.Activity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []ActivityEntry{
		{Time: 1800000100, Kind: "move", Path: "/home/u/Cloud/a.txt", To: "/home/u/Cloud/d/a.txt"},
		{Time: 1800000000, Kind: "upload", Path: "/home/u/Cloud/a.txt", Error: "quota exceeded"},
	}
	if !slices.Equal(evs, want) {
		t.Errorf("activity %+v", evs)
	}
}
