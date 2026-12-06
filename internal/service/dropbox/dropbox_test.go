package dropbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/lib/encoder"

	"github.com/PaulTrampert/fetchmount/internal/service"
	"github.com/PaulTrampert/fetchmount/internal/service/servicetest"
)

// fakeDropbox is the part of Dropbox's API the feed uses: metadata by
// path, recursive list_folder cursors that page and expire, and longpoll.
// Like Dropbox, it reports a move as the old path deleted and the item
// (with everything in a folder) at its new path, and it gives
// path_display the right case only in its last element.
type fakeDropbox struct {
	t     *testing.T
	mu    sync.Mutex
	items map[string]*fakeItem
	last  int
	log   []metadata
	epoch int
	// pageSize is how many entries a list_folder/continue reply holds.
	pageSize int
	// pathRoot is the Dropbox-API-Path-Root header of the last call.
	pathRoot string
	calls    map[string]int
	// fail, if set, answers a request instead of the fake.
	fail func(w http.ResponseWriter, r *http.Request) bool
}

type fakeItem struct {
	id, name, parent string
	folder           bool
}

func newFake(t *testing.T, root string) (*fakeDropbox, *Service) {
	d := &fakeDropbox{t: t, items: map[string]*fakeItem{"": {folder: true}}, pageSize: 2, calls: map[string]int{}}
	d.add("", "Profile", true)
	d.add("", "Elsewhere", true)
	srv := httptest.NewServer(d)
	t.Cleanup(srv.Close)
	s := &Service{client: srv.Client(), invalidate: func() {}, api: srv.URL + "/2",
		pollClient: srv.Client(), notify: srv.URL + "/notify/2", root: root, enc: encoder.Base}
	return d, s
}

// pathOf is the item's path: lower case but for the last element, as
// path_display may be.
func (d *fakeDropbox) pathOf(id string) (display, lower string) {
	it := d.items[id]
	if id == "" {
		return "", ""
	}
	pd, pl := d.pathOf(it.parent)
	return strings.ToLower(pd) + "/" + it.name, pl + "/" + strings.ToLower(it.name)
}

func (d *fakeDropbox) meta(id string) metadata {
	it := d.items[id]
	pd, pl := d.pathOf(id)
	tag := "file"
	if it.folder {
		tag = "folder"
	}
	return metadata{Tag: tag, Name: it.name, ID: id, PathLower: pl, PathDisplay: pd}
}

// logged adds the item, and everything in it, to the log at its path.
func (d *fakeDropbox) logged(id string) {
	d.log = append(d.log, d.meta(id))
	for kid, it := range d.items {
		if it.parent == id && kid != "" {
			d.logged(kid)
		}
	}
}

func (d *fakeDropbox) gone(id string) {
	pd, pl := d.pathOf(id)
	d.log = append(d.log, metadata{Tag: "deleted", Name: d.items[id].name, PathLower: pl, PathDisplay: pd})
}

func (d *fakeDropbox) add(parent, name string, folder bool) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.last++
	id := fmt.Sprintf("id:I%d", d.last)
	d.items[id] = &fakeItem{id: id, name: name, parent: parent, folder: folder}
	d.logged(id)
	return id
}

func (d *fakeDropbox) byPath(lower string) (string, bool) {
	if lower == "" {
		return "", true
	}
	for id := range d.items {
		if _, pl := d.pathOf(id); pl == lower && id != "" {
			return id, true
		}
	}
	return "", false
}

// cursor is "epoch.n.root": n entries of the log were reported.
func (d *fakeDropbox) cursor(root string) string {
	return fmt.Sprintf("%d.%d.%s", d.epoch, len(d.log), root)
}

func (d *fakeDropbox) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if d.fail != nil && d.fail(w, r) {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls[r.URL.Path]++
	if r.URL.Path == "/notify/2/files/list_folder/longpoll" {
		if r.Header.Get("Authorization") != "" {
			http.Error(w, "unexpected Authorization header", http.StatusBadRequest)
			return
		}
	} else {
		d.pathRoot = r.Header.Get("Dropbox-API-Path-Root")
	}
	var arg struct {
		Path    *string `json:"path"`
		Cursor  string  `json:"cursor"`
		Timeout int     `json:"timeout"`
	}
	json.NewDecoder(r.Body).Decode(&arg)
	reply := func(v any) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(v)
	}
	conflict := func(tag string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(map[string]any{"error_summary": tag + "/..", "error": map[string]any{".tag": strings.Split(tag, "/")[0]}})
	}
	switch r.URL.Path {
	case "/2/users/get_current_account":
		reply(map[string]any{"root_info": map[string]any{".tag": "team", "root_namespace_id": "100", "home_namespace_id": "200"}})
	case "/2/files/get_metadata":
		if arg.Path == nil || *arg.Path == "" {
			http.Error(w, "the root folder is unsupported", http.StatusBadRequest)
			return
		}
		id, ok := d.byPath(strings.ToLower(*arg.Path))
		if !ok {
			conflict("path/not_found")
			return
		}
		reply(d.meta(id))
	case "/2/files/list_folder/get_latest_cursor":
		reply(map[string]any{"cursor": d.cursor(strings.ToLower(*arg.Path))})
	case "/2/files/list_folder/continue", "/notify/2/files/list_folder/longpoll":
		var epoch, n int
		var root string
		if _, err := fmt.Sscanf(strings.Replace(arg.Cursor, ".", " ", 2), "%d %d %s", &epoch, &n, &root); err != nil {
			root = ""
			if _, err := fmt.Sscanf(arg.Cursor, "%d.%d.", &epoch, &n); err != nil {
				http.Error(w, "bad cursor "+arg.Cursor, http.StatusBadRequest)
				return
			}
		}
		if epoch != d.epoch || n > len(d.log) {
			conflict("reset")
			return
		}
		var entries []metadata
		for _, e := range d.log[n:] {
			if root == "" || strings.HasPrefix(e.PathLower, root+"/") {
				entries = append(entries, e)
			}
			n++
			if len(entries) == d.pageSize {
				break
			}
		}
		if r.URL.Path != "/2/files/list_folder/continue" {
			reply(map[string]any{"changes": len(entries) > 0})
			return
		}
		next := fmt.Sprintf("%d.%d.%s", epoch, n, root)
		reply(map[string]any{"entries": entries, "cursor": next, "has_more": n < len(d.log)})
	default:
		http.Error(w, "not found: "+r.URL.Path, http.StatusNotFound)
	}
}

func (d *fakeDropbox) update(t *testing.T, id string, f func(*fakeItem)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	it, ok := d.items[id]
	if !ok {
		t.Fatalf("no item %s", id)
	}
	if f == nil {
		d.logged(id)
		return
	}
	d.gone(id)
	f(it)
	d.logged(id)
}

func (d *fakeDropbox) remove(t *testing.T, id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.items[id]; !ok {
		t.Fatalf("no item %s", id)
	}
	d.gone(id)
	var drop func(id string)
	drop = func(id string) {
		for kid, it := range d.items {
			if it.parent == id && kid != "" {
				drop(kid)
			}
		}
		delete(d.items, id)
	}
	drop(id)
}

func (d *fakeDropbox) harness(s *Service) servicetest.FeedHarness {
	return servicetest.FeedHarness{
		Feed:          s,
		DeletesByPath: true,
		AddDir:        func(t *testing.T, parent, name string) string { return d.add(d.real(parent), name, true) },
		AddFile: func(t *testing.T, parent, name, content string) string {
			return d.add(d.real(parent), name, false)
		},
		SetContent: func(t *testing.T, id, content string) { d.update(t, id, nil) },
		Rename:     func(t *testing.T, id, name string) { d.update(t, id, func(it *fakeItem) { it.name = name }) },
		Move: func(t *testing.T, id, parent string) {
			d.update(t, id, func(it *fakeItem) { it.parent = d.real(parent) })
		},
		Delete: func(t *testing.T, id string) { d.remove(t, id) },
		Expire: func(t *testing.T) {
			d.mu.Lock()
			d.epoch++
			d.mu.Unlock()
		},
	}
}

// real maps the feed's ID for the top of the Dropbox to the fake's.
func (d *fakeDropbox) real(id string) string {
	if id == TopID {
		return ""
	}
	return id
}

func TestFeedConformance(t *testing.T) {
	d, s := newFake(t, "/Profile")
	servicetest.TestFeed(t, d.harness(s))
}

func TestFeedConformanceTop(t *testing.T) {
	d, s := newFake(t, "")
	servicetest.TestFeed(t, d.harness(s))
}

func TestRootID(t *testing.T) {
	_, s := newFake(t, "/Profile")
	id, err := s.RootID(context.Background())
	if err != nil || id != "id:I1" {
		t.Fatalf("RootID = %q, %v", id, err)
	}
	_, s = newFake(t, "")
	if id, err := s.RootID(context.Background()); err != nil || id != TopID {
		t.Fatalf("RootID of the top = %q, %v", id, err)
	}
	_, s = newFake(t, "/Missing")
	if _, err := s.RootID(context.Background()); err == nil {
		t.Fatal("RootID of a missing folder: no error")
	}
}

// A move out of the profile's tree is a delete at the old path.
func TestMoveOut(t *testing.T) {
	ctx := context.Background()
	d, s := newFake(t, "/Profile")
	f := d.add("id:I1", "leaving.txt", false)
	c, err := s.Cursor(ctx)
	if err != nil {
		t.Fatal(err)
	}
	d.update(t, f, func(it *fakeItem) { it.parent = "id:I2" })
	cs, _, err := s.Changes(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 1 || !cs[0].Deleted || cs[0].Path != "leaving.txt" {
		t.Fatalf("changes = %+v, want leaving.txt deleted", cs)
	}
}

// A file whose folder the read doesn't report has its parent looked up
// once per folder; one in a folder gone by now gets no parent.
func TestParentLookup(t *testing.T) {
	ctx := context.Background()
	d, s := newFake(t, "/Profile")
	dir := d.add("id:I1", "Docs", true)
	sub := d.add(dir, "Sub", true)
	c, err := s.Cursor(ctx)
	if err != nil {
		t.Fatal(err)
	}
	a := d.add(sub, "a.txt", false)
	b := d.add(sub, "b.txt", false)
	cs, _, err := s.Changes(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 2 || cs[0].ID != a || cs[1].ID != b || cs[0].ParentID != sub || cs[1].ParentID != sub {
		t.Fatalf("changes = %+v", cs)
	}
	if n := d.calls["/2/files/get_metadata"]; n != 2 { // the root, and Sub once
		t.Errorf("%d metadata calls, want 2", n)
	}

	c, _ = s.Cursor(ctx)
	x := d.add(sub, "x.txt", false)
	d.remove(t, dir)
	cs, _, err = s.Changes(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 2 || cs[0].ID != x || cs[0].ParentID != "" || !cs[1].Deleted || cs[1].Path != "Docs" {
		t.Fatalf("changes = %+v", cs)
	}
}

func TestPathRootHeader(t *testing.T) {
	d, s := newFake(t, "/Profile")
	s.ns = "100"
	if _, err := s.Cursor(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := `{".tag": "namespace_id", "namespace_id": "100"}`; d.pathRoot != want {
		t.Errorf("Dropbox-API-Path-Root = %q, want %q", d.pathRoot, want)
	}
	root, home, err := s.namespaces(context.Background())
	if err != nil || root != "100" || home != "200" {
		t.Errorf("namespaces = %q, %q, %v", root, home, err)
	}
}

func TestWait(t *testing.T) {
	ctx := context.Background()
	d, s := newFake(t, "/Profile")
	c, err := s.Cursor(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var timeouts []int
	d.fail = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/longpoll") {
			var arg struct {
				Timeout int `json:"timeout"`
			}
			json.NewDecoder(r.Body).Decode(&arg)
			timeouts = append(timeouts, arg.Timeout)
			reply := map[string]any{"changes": true}
			if len(timeouts) == 3 {
				reply["backoff"] = 1
			}
			json.NewEncoder(w).Encode(reply)
			return true
		}
		return false
	}
	if err := s.Wait(ctx, c, time.Second); err != nil {
		t.Fatal(err)
	}
	if err := s.Wait(ctx, c, time.Hour); err != nil {
		t.Fatal(err)
	}
	s.maxWait = 5 * time.Minute
	start := time.Now()
	if err := s.Wait(ctx, c, time.Hour); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < time.Second {
		t.Error("Wait didn't keep to the backoff Dropbox asked for")
	}
	if want := []int{30, 480, 210}; fmt.Sprint(timeouts) != fmt.Sprint(want) {
		t.Errorf("timeouts = %v, want %v", timeouts, want)
	}

	// Against the fake itself: longpoll says whether there are changes.
	d.fail = nil
	d.add("id:I1", "new.txt", false)
	if err := s.Wait(ctx, c, time.Second); err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	d.epoch++
	d.mu.Unlock()
	if err := s.Wait(ctx, c, time.Second); !errors.Is(err, service.ErrExpired) {
		t.Errorf("Wait on an expired cursor: %v, want ErrExpired", err)
	}
}

func TestThrottled(t *testing.T) {
	d, s := newFake(t, "/Profile")
	d.fail = func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		w.Write([]byte(`{"error_summary": "too_many_requests/.."}`))
		return true
	}
	_, err := s.Cursor(context.Background())
	var te *service.ThrottledError
	if !errors.As(err, &te) || te.RetryAfter != 7*time.Second {
		t.Fatalf("Cursor while throttled: %v", err)
	}
}

func TestUnauthorizedRetriesOnce(t *testing.T) {
	d, s := newFake(t, "/Profile")
	invalidated := 0
	s.invalidate = func() { invalidated++ }
	n := 0
	d.fail = func(w http.ResponseWriter, r *http.Request) bool {
		n++
		if n == 1 {
			http.Error(w, `{"error_summary": "expired_access_token/"}`, http.StatusUnauthorized)
			return true
		}
		return false
	}
	if _, err := s.Cursor(context.Background()); err != nil || invalidated != 1 {
		t.Fatalf("Cursor after a 401: %v, %d invalidations", err, invalidated)
	}
}

func TestLeadingSlash(t *testing.T) {
	for _, tc := range []struct {
		spec, fs     string
		slash, known bool
	}{
		{"db:/Team", "db", true, true},
		{"db:Docs", "db", false, true},
		{"db:", "db", false, true},
		{"db,chunk_size=8M:/x", "db{abc}", true, true},
		{"alias:x", "db", false, false},
		{"", "db", false, false},
	} {
		slash, known := leadingSlash(tc.spec, tc.fs)
		if slash != tc.slash || known != tc.known {
			t.Errorf("leadingSlash(%q, %q) = %v, %v", tc.spec, tc.fs, slash, known)
		}
	}
}

func TestRelative(t *testing.T) {
	s := &Service{root: "/Profile/Sub", enc: encoder.Base}
	for p, want := range map[string]string{
		"/profile/sub/a.txt":   "a.txt",
		"/PROFILE/sub/d/B.txt": "d/B.txt",
	} {
		if got, ok := s.relative(p); !ok || got != want {
			t.Errorf("relative(%q) = %q, %v, want %q", p, got, ok, want)
		}
	}
	if _, ok := s.relative("/profile/sub"); ok {
		t.Error("the root itself is below the root")
	}
}
