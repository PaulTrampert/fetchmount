package remote

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/fs/hash"
)

func TestLazy(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o644)
	tries := 0
	up := false
	l := NewLazy(dir)
	l.RetryAfter = time.Hour
	l.Connect = func(ctx context.Context, spec string) (Remote, error) {
		tries++
		if !up {
			return nil, errors.New("no route to host")
		}
		return New(ctx, spec)
	}
	if l.HashType() != hash.None {
		t.Error("hash type before connecting")
	}
	if _, err := l.List(ctx, ""); err == nil {
		t.Fatal("List succeeded while down")
	}
	// Within RetryAfter, the cached error is returned without a new attempt.
	if _, _, err := l.Open(ctx, "f"); err == nil || tries != 1 {
		t.Fatalf("Open err=%v tries=%d", err, tries)
	}
	// Past RetryAfter, a new attempt. It is shortened here, not waited
	// out: the cached error must still be there for Open above, however
	// slow the machine (#86).
	up = true
	l.mu.Lock()
	l.RetryAfter = time.Millisecond
	l.mu.Unlock()
	time.Sleep(2 * time.Millisecond)
	es, err := l.List(ctx, "")
	if err != nil || len(es) != 1 || tries != 2 {
		t.Fatalf("List = %v, %v, tries %d", es, err, tries)
	}
	if err := l.Dial(ctx); err != nil || tries != 2 {
		t.Errorf("Dial err=%v tries=%d", err, tries)
	}
	if l.HashType() == hash.None {
		t.Error("no hash type after connecting")
	}
}

func TestLazySlowConnectDoesNotBlockCallers(t *testing.T) {
	release := make(chan struct{})
	l := NewLazy("x:")
	l.Connect = func(ctx context.Context, spec string) (Remote, error) {
		<-release
		return nil, errors.New("timed out")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := l.List(ctx, ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v", err)
	}
	if time.Since(start) > time.Second {
		t.Error("caller waited for the connection attempt")
	}
	close(release)
}

type shutdownRemote struct {
	Remote
	shut chan struct{}
}

func (s *shutdownRemote) Shutdown(context.Context) error { close(s.shut); return nil }

func TestLazyResetAndProbe(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	tries := 0
	up := false
	var last *shutdownRemote
	l := NewLazy(dir)
	l.RetryAfter = time.Hour
	l.Connect = func(ctx context.Context, spec string) (Remote, error) {
		tries++
		if !up {
			return nil, errors.New("connection refused")
		}
		r, err := New(ctx, spec)
		if err != nil {
			return nil, err
		}
		last = &shutdownRemote{Remote: r, shut: make(chan struct{})}
		return last, nil
	}
	if err := l.Probe(ctx); err == nil {
		t.Fatal("probe succeeded while down")
	}
	up = true
	// Probe ignores the RetryAfter cache that other calls honour.
	if _, err := l.List(ctx, ""); err == nil {
		t.Error("List should return the cached error")
	}
	if err := l.Probe(ctx); err != nil || tries != 2 {
		t.Fatalf("probe: %v, tries %d", err, tries)
	}
	first := last
	l.Reset()
	select {
	case <-first.shut:
	case <-time.After(time.Second):
		t.Error("old remote not shut down")
	}
	if _, err := l.List(ctx, ""); err != nil || tries != 3 {
		t.Errorf("after reset: %v, tries %d", err, tries)
	}
}

// A probe doesn't wait behind a connection attempt that is stuck (made
// while the network was down); it starts a new one.
func TestProbeAbandonsStuckAttempt(t *testing.T) {
	dir := t.TempDir()
	stuck := make(chan struct{})
	defer close(stuck)
	var mu sync.Mutex
	calls := 0
	l := NewLazy(dir)
	l.Connect = func(ctx context.Context, spec string) (Remote, error) {
		mu.Lock()
		calls++
		first := calls == 1
		mu.Unlock()
		if first {
			<-stuck
			return nil, errors.New("too late")
		}
		return New(ctx, spec)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := l.Probe(ctx); err == nil {
		t.Fatal("first probe succeeded")
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
	defer cancel2()
	if err := l.Probe(ctx2); err != nil {
		t.Errorf("second probe: %v", err)
	}
}

func TestLazyStatPrecisionNotify(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o644)
	up := false
	l := NewLazy(dir)
	l.RetryAfter = time.Millisecond
	l.Connect = func(ctx context.Context, spec string) (Remote, error) {
		if !up {
			return nil, errors.New("no route to host")
		}
		return New(ctx, spec)
	}
	if p := l.Precision(); p != time.Second {
		t.Errorf("Precision before connecting = %v", p)
	}
	if _, err := l.Stat(ctx, "f"); err == nil {
		t.Error("Stat succeeded while down")
	}
	if ok, err := l.ChangeNotify(ctx, func(string, bool) {}, time.Minute); ok || err == nil {
		t.Errorf("ChangeNotify while down = %v, %v", ok, err)
	}
	up = true
	time.Sleep(5 * time.Millisecond)
	if e, err := l.Stat(ctx, "f"); err != nil || e.Size != 1 {
		t.Errorf("Stat = %+v, %v", e, err)
	}
	if p := l.Precision(); p >= time.Second {
		t.Errorf("Precision after connecting = %v (local is finer)", p)
	}
	if ok, err := l.ChangeNotify(ctx, func(string, bool) {}, time.Minute); ok || err != nil {
		t.Errorf("ChangeNotify on local = %v, %v", ok, err)
	}
}

// An attempt that fails after being abandoned is thrown away without
// shutting anything down, even when its Connect hands back a Remote that
// holds a nil pointer (issue #106: this crashed the daemon).
func TestAbandonedFailedAttemptWithTypedNil(t *testing.T) {
	stuck := make(chan struct{})
	done := make(chan struct{})
	var mu sync.Mutex
	calls := 0
	l := NewLazy("x:")
	l.Connect = func(ctx context.Context, spec string) (Remote, error) {
		mu.Lock()
		calls++
		first := calls == 1
		mu.Unlock()
		if first {
			<-stuck
			defer close(done)
			var r *Rclone
			return r, errors.New("connection refused")
		}
		return nil, errors.New("connection refused")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := l.Probe(ctx); err == nil {
		t.Fatal("first probe succeeded")
	}
	// Abandon the stuck attempt, then let it fail.
	l.Reset()
	close(stuck)
	<-done
	// A shutdown goroutine panicking would crash the test binary; give
	// one the chance to run.
	time.Sleep(50 * time.Millisecond)
}

// The default Connect returns an untyped nil when the remote can't be
// opened, so a nil check on its result means what it says.
func TestDefaultConnectFailureIsUntypedNil(t *testing.T) {
	f := filepath.Join(t.TempDir(), "f")
	os.WriteFile(f, []byte("x"), 0o644)
	l := NewLazy(f)
	r, err := l.open(context.Background(), f)
	if err == nil {
		t.Fatal("opened a file as a remote")
	}
	if r != nil {
		t.Errorf("open returned %#v with error %v", r, err)
	}
}
