package gdrive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/service"
	"github.com/PaulTrampert/fetchmount/internal/service/servicetest"
)

// fakeDrive is the part of Drive's API the feed uses: the root, and
// changes.list with page tokens that page and expire.
type fakeDrive struct {
	t     *testing.T
	mu    sync.Mutex
	files map[string]*fakeFile
	log   []string // file IDs, in order of change
	epoch int
	last  int
	fail  func(w http.ResponseWriter, r *http.Request) bool
}

type fakeFile struct {
	id, name, parent string
	folder, trashed  bool
}

func newFakeDrive(t *testing.T) (*fakeDrive, *Service) {
	d := &fakeDrive{t: t, files: map[string]*fakeFile{"ROOT": {id: "ROOT", folder: true}}}
	d.add("ROOT", "Profile", true)
	d.add("ROOT", "Elsewhere", true)
	srv := httptest.NewServer(d)
	t.Cleanup(srv.Close)
	s := &Service{client: srv.Client(), invalidate: func() {}, api: srv.URL + "/drive/v3", finder: d, root: "Profile"}
	return d, s
}

func (d *fakeDrive) add(parent, name string, folder bool) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.last++
	id := fmt.Sprintf("F%d", d.last)
	d.files[id] = &fakeFile{id: id, name: name, parent: parent, folder: folder}
	d.log = append(d.log, id)
	return id
}

func (d *fakeDrive) update(id string, f func(*fakeFile)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	f(d.files[id])
	d.log = append(d.log, id)
}

// FindLeaf implements leafFinder.
func (d *fakeDrive) FindLeaf(_ context.Context, pathID, leaf string) (string, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, f := range d.files {
		if f.parent == pathID && f.name == leaf && !f.trashed {
			return f.id, true, nil
		}
	}
	return "", false, nil
}

func (d *fakeDrive) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if d.fail != nil && d.fail(w, r) {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	reply := func(v any) { json.NewEncoder(w).Encode(v) }
	token := func(n int) string { return fmt.Sprintf("%d-%d", d.epoch, n) }
	switch strings.TrimPrefix(r.URL.Path, "/drive/v3") {
	case "/files/root":
		reply(map[string]any{"id": "ROOT"})
	case "/changes/startPageToken":
		reply(map[string]any{"startPageToken": token(len(d.log))})
	case "/changes":
		var epoch, from int
		if _, err := fmt.Sscanf(r.URL.Query().Get("pageToken"), "%d-%d", &epoch, &from); err != nil || epoch != d.epoch {
			w.WriteHeader(http.StatusNotFound)
			reply(map[string]any{"error": map[string]any{"code": 404, "message": "Page token is not valid"}})
			return
		}
		// Two to a page; the latest state of each file, like Drive.
		end := min(from+2, len(d.log))
		var changes []any
		for _, id := range d.log[from:end] {
			f := d.files[id]
			file := map[string]any{"name": f.name, "parents": []string{f.parent}, "trashed": f.trashed,
				"mimeType": "text/plain"}
			if f.folder {
				file["mimeType"] = folderType
			}
			changes = append(changes, map[string]any{"fileId": id, "removed": false, "file": file})
		}
		out := map[string]any{"changes": changes}
		if end < len(d.log) {
			out["nextPageToken"] = token(end)
		} else {
			out["newStartPageToken"] = token(end)
		}
		reply(out)
	default:
		w.WriteHeader(http.StatusBadRequest)
		reply(map[string]any{"error": map[string]any{"code": 400, "message": r.URL.Path}})
	}
}

func TestFeedConformance(t *testing.T) {
	d, s := newFakeDrive(t)
	servicetest.TestFeed(t, servicetest.FeedHarness{
		Feed:       s,
		AddDir:     func(t *testing.T, parent, name string) string { return d.add(parent, name, true) },
		AddFile:    func(t *testing.T, parent, name, _ string) string { return d.add(parent, name, false) },
		SetContent: func(t *testing.T, id, _ string) { d.update(id, func(*fakeFile) {}) },
		Rename:     func(t *testing.T, id, name string) { d.update(id, func(f *fakeFile) { f.name = name }) },
		Move:       func(t *testing.T, id, parent string) { d.update(id, func(f *fakeFile) { f.parent = parent }) },
		Delete:     func(t *testing.T, id string) { d.update(id, func(f *fakeFile) { f.trashed = true }) },
		Outside: func(t *testing.T) string {
			id, _, _ := d.FindLeaf(context.Background(), "ROOT", "Elsewhere")
			return id
		},
		Expire: func(*testing.T) {
			d.mu.Lock()
			d.epoch++
			d.mu.Unlock()
		},
	})
}

func TestRootIDs(t *testing.T) {
	ctx := context.Background()
	_, s := newFakeDrive(t)
	s.root = ""
	if id, err := s.RootID(ctx); err != nil || id != "ROOT" {
		t.Errorf("drive root: %q, %v", id, err)
	}
	// A shared drive's root folder has the drive's ID.
	_, s = newFakeDrive(t)
	s.root, s.teamDrive = "", "TD"
	if id, err := s.RootID(ctx); err != nil || id != "TD" {
		t.Errorf("shared drive root: %q, %v", id, err)
	}
	_, s = newFakeDrive(t)
	s.root = "Missing"
	if _, err := s.RootID(ctx); err == nil {
		t.Error("a missing root folder was found")
	}
	if got := actualID("A\tB"); got != "A" {
		t.Errorf("actualID = %q", got)
	}
}

func TestErrors(t *testing.T) {
	d, s := newFakeDrive(t)
	ctx := context.Background()
	cursor, err := s.Cursor(ctx)
	if err != nil {
		t.Fatal(err)
	}
	invalidated := 0
	s.invalidate = func() { invalidated++ }
	refused := false
	d.fail = func(w http.ResponseWriter, r *http.Request) bool {
		if !refused {
			refused = true
			w.WriteHeader(http.StatusUnauthorized)
			return true
		}
		return false
	}
	if _, _, err := s.Changes(ctx, cursor); err != nil || invalidated != 1 {
		t.Fatalf("after a 401: %v, invalidated %d", err, invalidated)
	}
	for _, code := range []int{http.StatusTooManyRequests, http.StatusForbidden} {
		d.fail = func(w http.ResponseWriter, r *http.Request) bool {
			w.Header().Set("Retry-After", strconv.Itoa(3))
			w.WriteHeader(code)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code,
				"errors": []any{map[string]any{"reason": "userRateLimitExceeded"}}}})
			return true
		}
		_, _, err := s.Changes(ctx, cursor)
		var te *service.ThrottledError
		if !errors.As(err, &te) || te.RetryAfter != 3*time.Second {
			t.Errorf("%d: %v", code, err)
		}
	}
}
