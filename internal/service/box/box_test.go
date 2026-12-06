package box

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

// fakeBox is the part of Box's API the feed uses: the user event stream,
// with positions that page and expire, and duplicate events as Box sends
// them.
type fakeBox struct {
	t     *testing.T
	mu    sync.Mutex
	items map[string]*fakeItem
	log   []fakeEvent
	epoch int
	last  int
	// dup, if set, sends every event twice.
	dup  bool
	fail func(w http.ResponseWriter, r *http.Request) bool
	// asUser is the as-user header of the last request.
	asUser string
}

type fakeItem struct {
	id, name, parent string
	folder           bool
	kind             string // the source's type, if neither file nor folder
	status           string
	seq              int
}

type fakeEvent struct {
	id, typ string
	item    fakeItem // as the event left it
}

// Positions are large numbers, as Box's are, beyond a float64's precision.
const base = 1152922976252290000

func newFakeBox(t *testing.T) (*fakeBox, *Service) {
	b := &fakeBox{t: t, items: map[string]*fakeItem{"0": {id: "0", folder: true, status: "active"}}}
	b.add("0", "Profile", true)
	b.add("0", "Elsewhere", true)
	srv := httptest.NewServer(b)
	t.Cleanup(srv.Close)
	s := &Service{client: srv.Client(), invalidate: func() {}, api: srv.URL + "/2.0", finder: b,
		root: "Profile", rootFolder: "0"}
	return b, s
}

func (b *fakeBox) add(parent, name string, folder bool) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.last++
	id := strconv.Itoa(100 + b.last)
	b.items[id] = &fakeItem{id: id, name: name, parent: parent, folder: folder, status: "active"}
	b.event("ITEM_CREATE", id)
	return id
}

func (b *fakeBox) event(typ, id string) {
	it := b.items[id]
	it.seq++
	b.log = append(b.log, fakeEvent{id: fmt.Sprintf("E%d", len(b.log)), typ: typ, item: *it})
}

func (b *fakeBox) update(typ, id string, f func(*fakeItem)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	it, ok := b.items[id]
	if !ok {
		b.t.Fatalf("no item %s", id)
	}
	f(it)
	b.event(typ, id)
}

// FindLeaf implements leafFinder.
func (b *fakeBox) FindLeaf(_ context.Context, pathID, leaf string) (string, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, it := range b.items {
		if it.parent == pathID && it.folder && strings.EqualFold(it.name, leaf) && it.status == "active" {
			return it.id, true, nil
		}
	}
	return "", false, nil
}

func (b *fakeBox) json(ev fakeEvent) map[string]any {
	it := ev.item
	typ := "file"
	if it.folder {
		typ = "folder"
	}
	if it.kind != "" {
		typ = it.kind
	}
	src := map[string]any{
		"type": typ, "id": it.id, "name": it.name, "sequence_id": strconv.Itoa(it.seq),
		"item_status": it.status,
		"parent":      map[string]any{"type": "folder", "id": it.parent},
	}
	return map[string]any{"type": "event", "event_id": ev.id, "event_type": ev.typ, "source": src}
}

func (b *fakeBox) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if b.fail != nil && b.fail(w, r) {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.asUser = r.Header.Get("as-user")
	reply := func(v any) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(v)
	}
	if r.URL.Path != "/2.0/events" {
		w.WriteHeader(http.StatusNotFound)
		reply(map[string]any{"type": "error", "status": 404, "code": "not_found"})
		return
	}
	q := r.URL.Query()
	if q.Get("stream_type") != "changes" {
		b.t.Errorf("stream_type = %q", q.Get("stream_type"))
	}
	// A position is base + epoch*1e6 + the index of the next event.
	pos := func(i int) string { return strconv.Itoa(base + b.epoch*1_000_000 + i) }
	if q.Get("stream_position") == "now" {
		reply(map[string]any{"chunk_size": 0, "next_stream_position": json.Number(pos(len(b.log))), "entries": []any{}})
		return
	}
	p, err := strconv.Atoi(q.Get("stream_position"))
	from := p - base - b.epoch*1_000_000
	if err != nil || from < 0 || from > len(b.log) {
		w.WriteHeader(http.StatusBadRequest)
		reply(map[string]any{"type": "error", "status": 400, "code": "bad_request", "message": "Invalid stream_position"})
		return
	}
	// Two events to a page, fewer than the limit asked for, as Box may.
	end := min(from+2, len(b.log))
	var entries []any
	for _, ev := range b.log[from:end] {
		entries = append(entries, b.json(ev))
		if b.dup {
			entries = append(entries, b.json(ev))
		}
	}
	if entries == nil {
		entries = []any{}
	}
	reply(map[string]any{"chunk_size": len(entries), "next_stream_position": json.Number(pos(end)), "entries": entries})
}

func TestFeedConformance(t *testing.T) {
	b, s := newFakeBox(t)
	servicetest.TestFeed(t, servicetest.FeedHarness{
		Feed: s,
		AddDir: func(t *testing.T, parent, name string) string {
			return b.add(parent, name, true)
		},
		AddFile: func(t *testing.T, parent, name, _ string) string {
			return b.add(parent, name, false)
		},
		SetContent: func(t *testing.T, id, _ string) { b.update("ITEM_UPLOAD", id, func(*fakeItem) {}) },
		Rename: func(t *testing.T, id, name string) {
			b.update("ITEM_RENAME", id, func(it *fakeItem) { it.name = name })
		},
		Move: func(t *testing.T, id, parent string) {
			b.update("ITEM_MOVE", id, func(it *fakeItem) { it.parent = parent })
		},
		Delete: func(t *testing.T, id string) {
			b.update("ITEM_TRASH", id, func(it *fakeItem) { it.status = "trashed" })
		},
		Outside: func(t *testing.T) string {
			id, ok, _ := b.FindLeaf(context.Background(), "0", "Elsewhere")
			if !ok {
				t.Fatal("no Elsewhere")
			}
			return id
		},
		Expire: func(*testing.T) {
			b.mu.Lock()
			b.epoch++
			b.mu.Unlock()
		},
	})
}

func TestRootID(t *testing.T) {
	_, s := newFakeBox(t)
	id, err := s.RootID(context.Background())
	if err != nil || id != "101" {
		t.Fatalf("RootID = %q, %v; want Profile's ID 101", id, err)
	}

	_, s = newFakeBox(t)
	s.root = ""
	if id, err := s.RootID(context.Background()); err != nil || id != "0" {
		t.Fatalf("RootID of All Files = %q, %v", id, err)
	}

	_, s = newFakeBox(t)
	s.root = "Missing"
	if _, err := s.RootID(context.Background()); err == nil {
		t.Fatal("RootID of a missing folder succeeded")
	}
}

// Each item is reported once, as its newest event left it, even when Box
// sends events twice or an older one after a newer.
func TestChangesNewestPerItem(t *testing.T) {
	b, s := newFakeBox(t)
	ctx := context.Background()
	b.dup = true
	cursor, err := s.Cursor(ctx)
	if err != nil {
		t.Fatal(err)
	}
	f := b.add("101", "a.txt", false)
	b.update("ITEM_MOVE", f, func(it *fakeItem) { it.parent = "102" })
	b.update("ITEM_TRASH", f, func(it *fakeItem) { it.status = "trashed" })
	b.mu.Lock()
	// The move again, after the trash.
	b.log = append(b.log, b.log[len(b.log)-2])
	b.log[len(b.log)-1].id = "late"
	b.mu.Unlock()

	got, next, err := s.Changes(ctx, cursor)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != f || !got[0].Deleted || got[0].ParentID != "" {
		t.Fatalf("changes = %+v, want one delete of %s", got, f)
	}
	if again, _, err := s.Changes(ctx, next); err != nil || len(again) != 0 {
		t.Fatalf("after the new cursor: %+v, %v", again, err)
	}
}

// Comments and other events without a file or folder are left out, and
// a restore from the trash reports the item where it is.
func TestChangesKinds(t *testing.T) {
	b, s := newFakeBox(t)
	ctx := context.Background()
	f := b.add("101", "a.txt", false)
	b.update("ITEM_TRASH", f, func(it *fakeItem) { it.status = "trashed" })
	cursor, err := s.Cursor(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	b.log = append(b.log, fakeEvent{id: "c", typ: "COMMENT_CREATE", item: fakeItem{id: "9", name: "hi", kind: "comment"}})
	b.mu.Unlock()
	b.update("ITEM_UNDELETE_VIA_TRASH", f, func(it *fakeItem) { it.status = "active" })
	got, _, err := s.Changes(ctx, cursor)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != f || got[0].Deleted || got[0].ParentID != "101" || got[0].Dir {
		t.Fatalf("changes = %+v, want %s restored into 101", got, f)
	}
}

func TestErrors(t *testing.T) {
	b, s := newFakeBox(t)
	ctx := context.Background()
	cursor, err := s.Cursor(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Requests act as the impersonated user, as rclone's do.
	s.asUser = "4242"
	if _, _, err := s.Changes(ctx, cursor); err != nil || b.asUser != "4242" {
		t.Fatalf("impersonating: %v, as-user %q", err, b.asUser)
	}
	s.asUser = ""

	// A refused token is invalidated and the request tried once more.
	refused, invalidated := 0, 0
	s.invalidate = func() { invalidated++ }
	b.fail = func(w http.ResponseWriter, r *http.Request) bool {
		if refused == 0 {
			refused++
			http.Error(w, `{"type":"error","status":401,"code":"unauthorized"}`, http.StatusUnauthorized)
			return true
		}
		return false
	}
	if _, _, err := s.Changes(ctx, cursor); err != nil || invalidated != 1 {
		t.Fatalf("after a 401: %v, invalidated %d times", err, invalidated)
	}

	// Throttling is reported as such, with the delay asked for.
	b.fail = func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Retry-After", "7")
		http.Error(w, `{"type":"error","status":429,"code":"rate_limit_exceeded"}`, http.StatusTooManyRequests)
		return true
	}
	_, _, err = s.Changes(ctx, cursor)
	var te *service.ThrottledError
	if !errors.As(err, &te) || te.RetryAfter != 7*time.Second {
		t.Fatalf("throttled: %v", err)
	}

	// Other refusals carry their status.
	b.fail = func(w http.ResponseWriter, r *http.Request) bool {
		http.Error(w, `{"type":"error","status":403,"code":"access_denied_insufficient_permissions","message":"no"}`, http.StatusForbidden)
		return true
	}
	_, _, err = s.Changes(ctx, cursor)
	var se interface{ HTTPStatus() int }
	if !errors.As(err, &se) || se.HTTPStatus() != http.StatusForbidden || errors.Is(err, service.ErrExpired) {
		t.Fatalf("forbidden: %v", err)
	}
	b.fail = nil

	// An unusable cursor.
	if _, _, err := s.Changes(ctx, ""); !errors.Is(err, service.ErrExpired) {
		t.Fatalf("empty cursor: %v", err)
	}
}

// Only Box remotes get the extension.
func TestOpenOtherBackend(t *testing.T) {
	s, err := open(context.Background(), service.Env{})
	if err != nil || s != nil {
		t.Fatalf("open without a Box Fs = %v, %v", s, err)
	}
}
