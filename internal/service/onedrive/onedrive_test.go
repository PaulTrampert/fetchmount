package onedrive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/service"
	"github.com/PaulTrampert/fetchmount/internal/service/servicetest"
)

// fakeGraph is the part of Microsoft Graph the feed uses: items by path
// and the drive's delta query, with tokens that page and expire.
type fakeGraph struct {
	t     *testing.T
	mu    sync.Mutex
	items map[string]*fakeItem
	seq   int
	epoch int
	last  int
	// fail, if set, answers a request instead of the fake.
	fail func(w http.ResponseWriter, r *http.Request) bool
}

type fakeItem struct {
	id, name, parent string
	folder, deleted  bool
	seq              int
}

const drive = "D1"

func newFakeGraph(t *testing.T) (*fakeGraph, *Service) {
	g := &fakeGraph{t: t, items: map[string]*fakeItem{"root": {id: "root", folder: true}}}
	g.add("root", "Profile", true)
	g.add("root", "Elsewhere", true)
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)
	s := &Service{client: srv.Client(), invalidate: func() {}, drive: srv.URL + "/v1.0/drives/" + drive,
		driveID: drive, rootPath: "Profile"}
	return g, s
}

// add creates an item and returns its (Graph) ID.
func (g *fakeGraph) add(parent, name string, folder bool) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.last++
	id := fmt.Sprintf("I%d", g.last)
	g.items[id] = &fakeItem{id: id, name: name, parent: parent, folder: folder}
	g.touch(id)
	return id
}

func (g *fakeGraph) touch(id string) {
	g.seq++
	g.items[id].seq = g.seq
}

func (g *fakeGraph) update(id string, f func(*fakeItem)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	it, ok := g.items[strings.TrimPrefix(id, drive+"#")]
	if !ok {
		g.t.Fatalf("no item %s", id)
	}
	f(it)
	g.touch(it.id)
}

func (g *fakeGraph) json(it *fakeItem) map[string]any {
	m := map[string]any{"id": it.id, "name": it.name}
	if it.id == "root" {
		m["root"] = map[string]any{}
		m["parentReference"] = map[string]any{"driveId": drive}
	} else if !it.deleted {
		m["parentReference"] = map[string]any{"driveId": drive, "id": it.parent}
	}
	switch {
	case it.deleted:
		m["deleted"] = map[string]any{"state": "deleted"}
	case it.folder:
		m["folder"] = map[string]any{"childCount": 0}
	default:
		m["file"] = map[string]any{}
	}
	return m
}

func (g *fakeGraph) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if g.fail != nil && g.fail(w, r) {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	prefix := "/v1.0/drives/" + drive
	p := strings.TrimPrefix(r.URL.EscapedPath(), prefix)
	reply := func(v any) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(v)
	}
	switch {
	case p == "/root":
		reply(g.json(g.items["root"]))
	case strings.HasPrefix(p, "/root:/") && strings.HasSuffix(p, ":"):
		cur := g.items["root"]
	segs:
		for _, seg := range strings.Split(strings.TrimSuffix(strings.TrimPrefix(p, "/root:/"), ":"), "/") {
			name, _ := url.PathUnescape(seg)
			for _, it := range g.items {
				if it.parent == cur.id && it.name == name && !it.deleted {
					cur = it
					continue segs
				}
			}
			http.Error(w, `{"error":{"code":"itemNotFound"}}`, http.StatusNotFound)
			return
		}
		reply(g.json(cur))
	case p == "/root/delta":
		q := r.URL.Query()
		tok := q.Get("token")
		base := "http://" + r.Host + prefix + "/root/delta"
		if tok == "latest" {
			reply(map[string]any{"value": []any{}, "@odata.deltaLink": fmt.Sprintf("%s?token=%d.%d", base, g.epoch, g.seq)})
			return
		}
		var epoch, from int
		if _, err := fmt.Sscanf(tok, "%d.%d", &epoch, &from); err != nil || epoch != g.epoch {
			w.WriteHeader(http.StatusGone)
			reply(map[string]any{"error": map[string]any{"code": "resyncRequired"}})
			return
		}
		var changed []*fakeItem
		for _, it := range g.items {
			if it.seq > from {
				changed = append(changed, it)
			}
		}
		// Oldest first, two to a page.
		for i := range changed {
			for j := i + 1; j < len(changed); j++ {
				if changed[j].seq < changed[i].seq {
					changed[i], changed[j] = changed[j], changed[i]
				}
			}
		}
		skip, _ := strconv.Atoi(q.Get("skip"))
		page := changed[min(skip, len(changed)):]
		var vals []any
		for _, it := range page[:min(2, len(page))] {
			vals = append(vals, g.json(it))
		}
		out := map[string]any{"value": vals}
		if len(page) > 2 {
			out["@odata.nextLink"] = fmt.Sprintf("%s?token=%s&skip=%d", base, tok, skip+2)
		} else {
			out["@odata.deltaLink"] = fmt.Sprintf("%s?token=%d.%d", base, g.epoch, g.seq)
		}
		reply(out)
	default:
		http.Error(w, `{"error":{"code":"invalidRequest","message":"`+p+`"}}`, http.StatusBadRequest)
	}
}

func TestFeedConformance(t *testing.T) {
	g, s := newFakeGraph(t)
	strip := func(id string) string { return strings.TrimPrefix(id, drive+"#") }
	full := func(id string) string { return drive + "#" + id }
	servicetest.TestFeed(t, servicetest.FeedHarness{
		Feed: s,
		AddDir: func(t *testing.T, parent, name string) string {
			return full(g.add(strip(parent), name, true))
		},
		AddFile: func(t *testing.T, parent, name, _ string) string {
			return full(g.add(strip(parent), name, false))
		},
		SetContent: func(t *testing.T, id, _ string) { g.update(id, func(*fakeItem) {}) },
		Rename:     func(t *testing.T, id, name string) { g.update(id, func(it *fakeItem) { it.name = name }) },
		Move:       func(t *testing.T, id, parent string) { g.update(id, func(it *fakeItem) { it.parent = strip(parent) }) },
		Delete:     func(t *testing.T, id string) { g.update(id, func(it *fakeItem) { it.deleted = true }) },
		Outside: func(t *testing.T) string {
			for _, it := range g.items {
				if it.name == "Elsewhere" {
					return full(it.id)
				}
			}
			t.Fatal("no Elsewhere")
			return ""
		},
		Expire: func(*testing.T) {
			g.mu.Lock()
			g.epoch++
			g.mu.Unlock()
		},
	})
}

func TestRootIDOfDrive(t *testing.T) {
	_, s := newFakeGraph(t)
	s.rootPath = ""
	id, err := s.RootID(context.Background())
	if err != nil || id != drive+"#root" {
		t.Fatalf("RootID = %q, %v", id, err)
	}
}

func TestErrors(t *testing.T) {
	g, s := newFakeGraph(t)
	ctx := context.Background()
	cursor, err := s.Cursor(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// A refused token is invalidated and the request tried once more.
	refused, invalidated := 0, 0
	s.invalidate = func() { invalidated++ }
	g.fail = func(w http.ResponseWriter, r *http.Request) bool {
		if refused == 0 {
			refused++
			http.Error(w, `{"error":{"code":"InvalidAuthenticationToken"}}`, http.StatusUnauthorized)
			return true
		}
		return false
	}
	if _, _, err := s.Changes(ctx, cursor); err != nil || invalidated != 1 {
		t.Fatalf("after a 401: %v, invalidated %d times", err, invalidated)
	}

	// Throttling is reported as such, with the delay asked for.
	g.fail = func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Retry-After", "7")
		http.Error(w, `{"error":{"code":"activityLimitReached"}}`, http.StatusTooManyRequests)
		return true
	}
	_, _, err = s.Changes(ctx, cursor)
	var te *service.ThrottledError
	if !errors.As(err, &te) || te.RetryAfter != 7*time.Second {
		t.Fatalf("throttled: %v", err)
	}
	g.fail = nil

	// An unusable cursor.
	if _, _, err := s.Changes(ctx, ""); !errors.Is(err, service.ErrExpired) {
		t.Fatalf("empty cursor: %v", err)
	}
}
