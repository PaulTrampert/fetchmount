package remote

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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
	l.RetryAfter = 50 * time.Millisecond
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
	up = true
	time.Sleep(60 * time.Millisecond)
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
