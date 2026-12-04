package remotetest

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/remote"
)

func TestFakeStat(t *testing.T) {
	ctx := context.Background()
	f := New()
	mt := time.Unix(1800000000, 0)
	f.SetFile("d/a.txt", "abc", mt)
	if e, err := f.Stat(ctx, "d/a.txt"); err != nil || e.Size != 3 || !e.MTime.Equal(mt) || e.Hash != MD5("abc") {
		t.Errorf("Stat = %+v, %v", e, err)
	}
	if e, err := f.Stat(ctx, "d"); err != nil || !(e.Kind == "dir") {
		t.Errorf("Stat(dir) = %+v, %v", e, err)
	}
	if _, err := f.Stat(ctx, "nope"); !errors.Is(err, remote.ErrNotFound) {
		t.Errorf("Stat(missing) = %v", err)
	}
	if f.Precision() != time.Nanosecond {
		t.Error("default precision")
	}
}

func TestFakeChangeNotify(t *testing.T) {
	f := New()
	ctx, cancel := context.WithCancel(context.Background())
	if ok, _ := f.ChangeNotify(ctx, func(string, bool) {}, 0); ok {
		t.Fatal("notifications without f.Notify")
	}
	f.Notify = true
	var mu sync.Mutex
	var got []string
	ok, err := f.ChangeNotify(ctx, func(p string, dir bool) {
		mu.Lock()
		defer mu.Unlock()
		if dir {
			p += "/"
		}
		got = append(got, p)
	}, 0)
	if !ok || err != nil {
		t.Fatal(ok, err)
	}
	f.AddFile("a.txt", "x")
	f.AddDir("d")
	f.Put(context.Background(), "d/b.txt", strings.NewReader("y"), 1, time.Now())
	f.Move(context.Background(), "a.txt", "c.txt", false)
	f.Delete(context.Background(), "c.txt")
	f.Remove("d")
	cancel()
	f.AddFile("after.txt", "z")
	mu.Lock()
	defer mu.Unlock()
	want := "a.txt d/ d/b.txt a.txt c.txt c.txt d/"
	if s := strings.Join(got, " "); s != want {
		t.Errorf("notifications %q, want %q", s, want)
	}
}
