package pcloud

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
	"sync/atomic"
	"testing"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/service"
	"github.com/PaulTrampert/fetchmount/internal/service/servicetest"
)

// fakePCloud is the part of pCloud's API the feed uses: /diff, with
// events as https://docs.pcloud.com/structures/event.html describes them
// (moves and renames are modify events; there is no move event).
type fakePCloud struct {
	t      *testing.T
	mu     sync.Mutex
	items  map[string]*fakeItem // by rclone's ID ("d1", "f2")
	events []map[string]any
	last   int64
	// fail, if set, answers a request instead of the fake.
	fail func(w http.ResponseWriter, r *http.Request) bool
	// changed is closed, and replaced, when an event is recorded.
	changed chan struct{}
	// blockFor is how long a blocked /diff waits for an event before it
	// replies with none, as pCloud does after about a minute.
	blockFor time.Duration
	// blocked records the query of every blocked /diff.
	blocked []url.Values
}

type fakeItem struct {
	id     string
	num    int64
	name   string
	parent int64
	folder bool
}

func newFakePCloud(t *testing.T) (*fakePCloud, *Service) {
	p := &fakePCloud{t: t, items: map[string]*fakeItem{"d0": {id: "d0", folder: true}},
		changed: make(chan struct{}), blockFor: time.Minute}
	p.add("d0", "Profile", true)
	p.add("d0", "Elsewhere", true)
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	s := &Service{client: srv.Client(), invalidate: func() {}, api: srv.URL, finder: p,
		root: "Profile", rootFolder: "d0", now: time.Now}
	return p, s
}

func number(id string) int64 {
	n, _ := strconv.ParseInt(id[1:], 10, 64)
	return n
}

func (p *fakePCloud) metadata(it *fakeItem) map[string]any {
	m := map[string]any{"id": it.id, "name": it.name, "isfolder": it.folder, "parentfolderid": it.parent}
	if it.folder {
		m["folderid"] = it.num
	} else {
		m["fileid"] = it.num
	}
	return m
}

// event records an event for it; extra is merged into its metadata.
func (p *fakePCloud) event(kind string, it *fakeItem, extra map[string]any) {
	p.last++
	e := map[string]any{"diffid": p.last, "event": kind, "time": "Sun, 16 Mar 2014 17:26:04 +0000"}
	if it != nil {
		m := p.metadata(it)
		for k, v := range extra {
			m[k] = v
		}
		e["metadata"] = m
	}
	p.events = append(p.events, e)
	close(p.changed)
	p.changed = make(chan struct{})
}

// add creates an item and returns its ID.
func (p *fakePCloud) add(parent, name string, folder bool) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.last++ // IDs and diff IDs from one counter: unique either way
	it := &fakeItem{num: p.last, name: name, parent: number(parent), folder: folder}
	kind := "createfile"
	it.id = "f" + strconv.FormatInt(it.num, 10)
	if folder {
		kind = "createfolder"
		it.id = "d" + strconv.FormatInt(it.num, 10)
	}
	p.items[it.id] = it
	p.event(kind, it, nil)
	return it.id
}

func (p *fakePCloud) modify(id string, f func(*fakeItem)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	it, ok := p.items[id]
	if !ok {
		p.t.Fatalf("no item %s", id)
	}
	f(it)
	kind := "modifyfile"
	if it.folder {
		kind = "modifyfolder"
	}
	p.event(kind, it, nil)
}

func (p *fakePCloud) remove(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var del func(id string)
	del = func(id string) {
		it := p.items[id]
		for _, c := range p.items {
			if it.folder && c.parent == it.num && c.id != "d0" {
				del(c.id)
			}
		}
		kind := "deletefile"
		if it.folder {
			kind = "deletefolder"
		}
		p.event(kind, it, map[string]any{"isdeleted": true})
		delete(p.items, id)
	}
	del(id)
}

// FindLeaf implements leafFinder.
func (p *fakePCloud) FindLeaf(_ context.Context, pathID, leaf string) (string, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, it := range p.items {
		if it.folder && it.id != "d0" && it.parent == number(pathID) && it.name == leaf {
			return it.id, true, nil
		}
	}
	return "", false, nil
}

func (p *fakePCloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if p.fail != nil && p.fail(w, r) {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	reply := func(v any) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(v)
	}
	if r.URL.Path != "/diff" {
		reply(map[string]any{"result": 2000, "error": "Unknown method " + r.URL.Path})
		return
	}
	q := r.URL.Query()
	if q.Get("last") == "0" {
		reply(map[string]any{"result": 0, "diffid": p.last, "entries": []any{}})
		return
	}
	from, err := strconv.ParseInt(q.Get("diffid"), 10, 64)
	if err != nil {
		reply(map[string]any{"result": 1013, "error": "bad diffid"})
		return
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	after := func() []map[string]any {
		var out []map[string]any
		for _, e := range p.events {
			if e["diffid"].(int64) > from && (limit == 0 || len(out) < limit) {
				out = append(out, e)
			}
		}
		return out
	}
	out := after()
	if q.Get("block") == "1" {
		p.blocked = append(p.blocked, q)
		if len(out) == 0 {
			// Wait for an event, until blockFor or the client gives up.
			ch, t := p.changed, time.NewTimer(p.blockFor)
			p.mu.Unlock()
			select {
			case <-ch:
			case <-t.C:
			case <-r.Context().Done():
			}
			t.Stop()
			p.mu.Lock()
			out = after()
		}
	}
	// The reply's diffid is the latest one, whatever the limit.
	reply(map[string]any{"result": 0, "diffid": p.last, "entries": out})
}

func TestFeedConformance(t *testing.T) {
	p, s := newFakePCloud(t)
	servicetest.TestFeed(t, servicetest.FeedHarness{
		Feed:       s,
		AddDir:     func(t *testing.T, parent, name string) string { return p.add(parent, name, true) },
		AddFile:    func(t *testing.T, parent, name, _ string) string { return p.add(parent, name, false) },
		SetContent: func(t *testing.T, id, _ string) { p.modify(id, func(*fakeItem) {}) },
		Rename:     func(t *testing.T, id, name string) { p.modify(id, func(it *fakeItem) { it.name = name }) },
		Move:       func(t *testing.T, id, parent string) { p.modify(id, func(it *fakeItem) { it.parent = number(parent) }) },
		Delete:     func(t *testing.T, id string) { p.remove(id) },
		Outside: func(t *testing.T) string {
			id, ok, _ := p.FindLeaf(context.Background(), "d0", "Elsewhere")
			if !ok {
				t.Fatal("no Elsewhere")
			}
			return id
		},
		Expire: func(*testing.T) {
			p.mu.Lock()
			p.event("reset", nil, nil)
			p.mu.Unlock()
		},
	})
}

func TestRootID(t *testing.T) {
	_, s := newFakePCloud(t)
	s.root = ""
	if id, err := s.RootID(context.Background()); err != nil || id != "d0" {
		t.Fatalf("RootID of the account's root = %q, %v", id, err)
	}

	_, s = newFakePCloud(t)
	s.root = "Missing"
	if _, err := s.RootID(context.Background()); err == nil {
		t.Fatal("RootID of a folder that isn't there: no error")
	}
}

// changesFrom reads the feed from a fresh cursor after do has run.
func changesFrom(t *testing.T, s *Service, do func()) []service.Change {
	t.Helper()
	ctx := context.Background()
	c, err := s.Cursor(ctx)
	if err != nil {
		t.Fatal(err)
	}
	do()
	cs, _, err := s.Changes(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

func TestReplacedFile(t *testing.T) {
	p, s := newFakePCloud(t)
	old := p.add("d1", "a.txt", false)
	var replacement string
	cs := changesFrom(t, s, func() {
		// An upload that replaces a file in one step: a new file ID, and
		// the old one in deletedfileid.
		p.mu.Lock()
		p.last++
		it := &fakeItem{id: "f" + strconv.FormatInt(p.last, 10), num: p.last, name: "a.txt", parent: 1}
		replacement = it.id
		delete(p.items, old)
		p.items[it.id] = it
		p.event("createfile", it, map[string]any{"deletedfileid": number(old)})
		p.mu.Unlock()
	})
	if len(cs) != 2 || cs[0].ID != old || !cs[0].Deleted || cs[1].ID != replacement || cs[1].ParentID != "d1" || cs[1].Deleted {
		t.Fatalf("changes for a replaced file: %+v", cs)
	}
}

func TestIgnoredAndShareEvents(t *testing.T) {
	p, s := newFakePCloud(t)
	cs := changesFrom(t, s, func() {
		p.mu.Lock()
		p.event("modifyuserinfo", nil, nil)
		p.event("somethingnew", nil, nil)
		p.last++
		p.events = append(p.events, map[string]any{"diffid": p.last, "event": "removedsharein",
			"share": map[string]any{"folderid": 42, "shareid": 7}})
		p.mu.Unlock()
	})
	if len(cs) != 1 || cs[0].ID != "d42" || !cs[0].Deleted || !cs[0].Dir {
		t.Fatalf("changes for account and share events: %+v", cs)
	}
}

func TestPaging(t *testing.T) {
	old := diffPageSize
	diffPageSize = 2
	t.Cleanup(func() { diffPageSize = old })
	p, s := newFakePCloud(t)
	var ids []string
	cs := changesFrom(t, s, func() {
		for i := range 5 {
			ids = append(ids, p.add("d1", fmt.Sprintf("%d.txt", i), false))
		}
	})
	if len(cs) != len(ids) {
		t.Fatalf("got %d changes over pages of 2, want %d: %+v", len(cs), len(ids), cs)
	}
	for i, c := range cs {
		if c.ID != ids[i] {
			t.Fatalf("change %d is %s, want %s (oldest first)", i, c.ID, ids[i])
		}
	}
}

func TestCursorAge(t *testing.T) {
	p, s := newFakePCloud(t)
	ctx := context.Background()
	now := time.Unix(1_800_000_000, 0)
	s.now = func() time.Time { return now }
	c, err := s.Cursor(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Nothing new within a day: the same cursor, so nothing is stored.
	now = now.Add(time.Hour)
	if _, next, err := s.Changes(ctx, c); err != nil || next != c {
		t.Fatalf("quiet feed: cursor %q → %q, %v", c, next, err)
	}

	// A day on, the time is renewed even with nothing new.
	now = now.Add(renewEvery)
	_, next, err := s.Changes(ctx, c)
	if err != nil || next == c {
		t.Fatalf("a day later: cursor %q → %q, %v", c, next, err)
	}

	// Something new: a new cursor at once.
	p.add("d1", "x", false)
	_, after, err := s.Changes(ctx, next)
	if err != nil || after == next {
		t.Fatalf("after a change: cursor %q → %q, %v", next, after, err)
	}

	// Not read for over six months: pCloud may have compacted the diffs
	// since, so everything is listed again.
	now = now.Add(maxAge + time.Hour)
	if _, _, err := s.Changes(ctx, after); !errors.Is(err, service.ErrExpired) {
		t.Fatalf("a cursor last read over six months ago: %v, want ErrExpired", err)
	}

	for _, bad := range []string{"", "12", "x.1", "-1.5"} {
		if _, _, err := s.Changes(ctx, bad); !errors.Is(err, service.ErrExpired) {
			t.Fatalf("cursor %q: %v, want ErrExpired", bad, err)
		}
	}
}

func TestErrors(t *testing.T) {
	p, s := newFakePCloud(t)
	ctx := context.Background()
	cursor, err := s.Cursor(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// A refused token (pCloud answers 200 with a result code) is
	// invalidated and the request tried once more.
	refusedOnce, invalidated := false, 0
	s.invalidate = func() { invalidated++ }
	p.fail = func(w http.ResponseWriter, r *http.Request) bool {
		if !refusedOnce {
			refusedOnce = true
			fmt.Fprint(w, `{"result":2094,"error":"Invalid 'access_token' provided."}`)
			return true
		}
		return false
	}
	if _, _, err := s.Changes(ctx, cursor); err != nil || invalidated != 1 {
		t.Fatalf("after a refused token: %v, invalidated %d times", err, invalidated)
	}

	// Refused twice: the error is returned.
	p.fail = func(w http.ResponseWriter, r *http.Request) bool {
		http.Error(w, `{"result":1000,"error":"Log in required."}`, http.StatusUnauthorized)
		return true
	}
	var ae *apiError
	if _, _, err := s.Changes(ctx, cursor); !errors.As(err, &ae) || ae.Result != 1000 || invalidated != 2 {
		t.Fatalf("token refused twice: %v, invalidated %d times", err, invalidated)
	}

	// Throttling is reported as such: by HTTP status with the delay asked
	// for, and by pCloud's 4xxx result codes.
	p.fail = func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		return true
	}
	var te *service.ThrottledError
	if _, _, err := s.Changes(ctx, cursor); !errors.As(err, &te) || te.RetryAfter != 7*time.Second {
		t.Fatalf("HTTP 429: %v", err)
	}
	p.fail = func(w http.ResponseWriter, r *http.Request) bool {
		fmt.Fprint(w, `{"result":4000,"error":"Too many login tries from this IP address."}`)
		return true
	}
	if _, _, err := s.Changes(ctx, cursor); !errors.As(err, &te) {
		t.Fatalf("result 4000: %v", err)
	}

	// Other errors are returned as they are, and the cursor stays valid.
	p.fail = func(w http.ResponseWriter, r *http.Request) bool {
		fmt.Fprint(w, `{"result":5000,"error":"Internal error. Try again later."}`)
		return true
	}
	if _, _, err := s.Changes(ctx, cursor); !errors.As(err, &ae) || ae.Result != 5000 || errors.Is(err, service.ErrExpired) {
		t.Fatalf("result 5000: %v", err)
	}
	p.fail = nil
	if _, _, err := s.Changes(ctx, cursor); err != nil {
		t.Fatalf("the cursor after errors: %v", err)
	}
}

// blockedCalls returns the queries of the blocked /diff calls so far.
func (p *fakePCloud) blockedCalls() []url.Values {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]url.Values(nil), p.blocked...)
}

func setVar[T any](t *testing.T, v *T, to T) {
	old := *v
	*v = to
	t.Cleanup(func() { *v = old })
}

func TestWait(t *testing.T) {
	setVar(t, &minBlock, 20*time.Millisecond)
	p, s := newFakePCloud(t)
	ctx := context.Background()
	c, err := s.Cursor(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// A change while waiting ends the wait.
	go func() {
		time.Sleep(100 * time.Millisecond)
		p.add("d1", "new.txt", false)
	}()
	start := time.Now()
	if err := s.Wait(ctx, c, time.Hour); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("Wait returned %s after the change", d)
	}
	calls := p.blockedCalls()
	if len(calls) == 0 {
		t.Fatal("Wait made no blocked /diff call")
	}
	for _, q := range calls {
		if q.Get("limit") != "1" || q.Get("diffid") != strings.Split(c, ".")[0] {
			t.Fatalf("blocked call %v: want limit=1 from the cursor's diff ID", q)
		}
	}

	// A change already there: at once, with no wait.
	p.blockFor = time.Hour
	start = time.Now()
	if err := s.Wait(ctx, c, time.Hour); err != nil || time.Since(start) > 5*time.Second {
		t.Fatalf("Wait with a change already there: %v after %s", err, time.Since(start))
	}

	// pCloud ends blocked calls with nothing new: Wait blocks again, from
	// the reply's diff ID, until its timeout.
	c, err = s.Cursor(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	p.blockFor = 50 * time.Millisecond
	p.last += 5 // a gap in the diff IDs
	p.blocked = nil
	p.mu.Unlock()
	start = time.Now()
	if err := s.Wait(ctx, c, 300*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d < 300*time.Millisecond {
		t.Fatalf("Wait returned after %s with nothing new, before its timeout", d)
	}
	calls = p.blockedCalls()
	if len(calls) < 3 || calls[len(calls)-1].Get("diffid") != strconv.FormatInt(p.last, 10) {
		t.Fatalf("blocked calls with nothing new: %v", calls)
	}

	// A blocked call that comes back at once with nothing new but a newer
	// diff ID (the cursor was behind, across a gap): Wait blocks again
	// from that ID rather than giving up.
	p.mu.Lock()
	p.blockFor = time.Hour
	p.blocked = nil
	behind := p.last
	p.last += 5
	p.mu.Unlock()
	var instant atomic.Bool
	p.fail = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Query().Get("block") != "1" || instant.Swap(true) {
			return false
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		p.blocked = append(p.blocked, r.URL.Query())
		fmt.Fprintf(w, `{"result":0,"diffid":%d,"entries":[]}`, p.last)
		return true
	}
	if err := s.Wait(ctx, makeCursor(behind, time.Now()), 200*time.Millisecond); err != nil {
		t.Fatalf("Wait after an instant reply with a newer diff ID: %v", err)
	}
	// p.fail stays: the call Wait gave up on may still be in ServeHTTP,
	// and the hook does nothing from now on.
	calls = p.blockedCalls()
	if len(calls) < 2 || calls[0].Get("diffid") != strconv.FormatInt(behind, 10) ||
		calls[1].Get("diffid") != strconv.FormatInt(p.last, 10) {
		t.Fatalf("blocked calls after an instant reply: %v", calls)
	}

	// Each blocked call ends before rclone's --timeout would cut it off.
	p.mu.Lock()
	p.blockFor = time.Hour
	p.blocked = nil
	p.mu.Unlock()
	s.maxWait = 100 * time.Millisecond
	if err := s.Wait(ctx, c, 400*time.Millisecond); err != nil {
		t.Fatalf("Wait with calls cut short: %v", err)
	}
	if n := len(p.blockedCalls()); n < 3 {
		t.Fatalf("%d blocked calls in 400 ms of at most 75 ms each", n)
	}
	s.maxWait = 0

	// The context ends the wait.
	cctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if err := s.Wait(cctx, c, time.Hour); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Wait after its context ended: %v", err)
	}

	if err := s.Wait(ctx, "x", time.Second); !errors.Is(err, service.ErrExpired) {
		t.Fatalf("Wait on an unreadable cursor: %v, want ErrExpired", err)
	}
}

func TestWaitErrors(t *testing.T) {
	setVar(t, &minBlock, time.Second)
	p, s := newFakePCloud(t)
	ctx := context.Background()
	c, err := s.Cursor(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// A /diff that doesn't block: an error, so the watcher reads the feed
	// at the check interval instead of spinning.
	p.fail = func(w http.ResponseWriter, r *http.Request) bool {
		fmt.Fprint(w, `{"result":0,"diffid":1,"entries":[]}`)
		return true
	}
	start := time.Now()
	if err := s.Wait(ctx, c, time.Hour); err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("Wait on a /diff that doesn't block: %v after %s", err, time.Since(start))
	}

	// Nor one that doesn't block but moves the diff ID on every time.
	var id atomic.Int64
	id.Store(1000)
	p.fail = func(w http.ResponseWriter, r *http.Request) bool {
		fmt.Fprintf(w, `{"result":0,"diffid":%d,"entries":[]}`, id.Add(1))
		return true
	}
	start = time.Now()
	if err := s.Wait(ctx, c, time.Hour); err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("Wait on a /diff that doesn't block, with newer diff IDs: %v after %s", err, time.Since(start))
	}
	if n := id.Load() - 1000; n != int64(maxQuick)+1 {
		t.Fatalf("%d instant replies before giving up, want %d", n, maxQuick+1)
	}

	// Errors are returned.
	p.fail = func(w http.ResponseWriter, r *http.Request) bool {
		fmt.Fprint(w, `{"result":5000,"error":"Internal error. Try again later."}`)
		return true
	}
	var ae *apiError
	if err := s.Wait(ctx, c, time.Hour); !errors.As(err, &ae) || ae.Result != 5000 {
		t.Fatalf("Wait on result 5000: %v", err)
	}
}
