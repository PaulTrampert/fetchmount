package daemon

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/PaulTrampert/fetchmount/internal/config"
)

// Never the real session's KDE Places (Run): a name that isn't on PATH,
// unless a test puts it there.
func TestMain(m *testing.M) {
	PlacesHelper = "fetchmount-places-test"
	os.Exit(m.Run())
}

// fakePlaces puts a fetchmount-places on PATH that logs its arguments, one
// run a line, and prints the content of the file reply (KDE's answer). It
// returns the log and reply's path.
func fakePlaces(t *testing.T) (logFile, reply string) {
	t.Helper()
	bin := t.TempDir()
	logFile, reply = filepath.Join(bin, "log"), filepath.Join(bin, "reply")
	script := "#!/bin/sh\necho \"$*\" >> " + logFile + "\ncat " + reply + "\n"
	if err := os.WriteFile(filepath.Join(bin, PlacesHelper), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	return logFile, reply
}

func TestPlacesSync(t *testing.T) {
	iconEnv(t)
	ctx := context.Background()
	logFile, reply := fakePlaces(t)
	p := &config.Profile{Name: "work", Local: "/home/u/Work", Remote: "srv:x"}
	db, err := OpenDB(ctx, filepath.Join(t.TempDir(), "state"), p)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pl := &places{p: p, db: db, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	run := func(answer string) (args string) {
		t.Helper()
		os.WriteFile(reply, []byte(answer+"\n"), 0o644)
		os.Remove(logFile)
		pl.start(ctx)
		pl.wait()
		b, _ := os.ReadFile(logFile)
		return strings.TrimSpace(string(b))
	}
	seen := func() string {
		v, _ := db.GetMeta(ctx, MetaPlace)
		return v
	}

	// Not added (the helper failed to): asked to add again next time.
	if got, want := run("absent"), "sync --profile work --path /home/u/Work --icon folder-cloud --add"; got != want {
		t.Errorf("first run: %q, want %q", got, want)
	}
	if seen() != "" {
		t.Error("marked as added")
	}
	if got := run("added"); !strings.HasSuffix(got, " --add") {
		t.Errorf("second run: %q", got)
	}
	if seen() == "" {
		t.Error("not marked as added")
	}
	// From then on, never added again: the user may have removed it.
	if got := run("absent"); strings.Contains(got, "--add") {
		t.Errorf("asked to add again: %q", got)
	}

	// There already (left from an earlier profile of that name): kept, and
	// not added again once the user removes it.
	db.SetMeta(ctx, MetaPlace, "")
	run("present")
	if seen() == "" {
		t.Error("an entry that was there isn't marked")
	}
}

// Without the helper (no Dolphin integration), nothing happens.
func TestPlacesWithoutHelper(t *testing.T) {
	iconEnv(t)
	t.Setenv("PATH", t.TempDir())
	ctx := context.Background()
	p := &config.Profile{Name: "work", Local: "/home/u/Work", Remote: "srv:x"}
	db, err := OpenDB(ctx, filepath.Join(t.TempDir(), "state"), p)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pl := &places{p: p, db: db, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	pl.sync(ctx)
	if v, _ := db.GetMeta(ctx, MetaPlace); v != "" {
		t.Errorf("marked %q", v)
	}
	if err := RemovePlace(ctx, p); err != nil {
		t.Errorf("remove: %v", err)
	}
}

func TestRemovePlace(t *testing.T) {
	logFile, reply := fakePlaces(t)
	os.WriteFile(reply, []byte("removed\n"), 0o644)
	if err := RemovePlace(context.Background(), &config.Profile{Name: "work", Local: "/home/u/My Work"}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(logFile)
	if got, want := strings.TrimSpace(string(b)), "remove --profile work --path /home/u/My Work"; got != want {
		t.Errorf("ran %q, want %q", got, want)
	}
}
