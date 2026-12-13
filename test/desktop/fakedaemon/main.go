// Command fakedaemon serves the daemon's D-Bus API (package dbusapi) with
// scripted state, for testing fetchmount-tray without a mount:
//
//	fakedaemon -profile work -root /home/u/Cloud
//
// It reads commands on stdin, one per line, and prints "ok" after each:
//
//	conflict <kind> <path> [copy]   add a conflict (signals ConflictDetected)
//	connectivity <state>            online | offline | degraded | throttled
//	syncing <n>                     n transfers in progress
//	pending <n>                     n queued changes
//	errors <n>                      n files in error
//	full <0|1>                      whether the account is full (quota_full)
//	event <kind> <path> [error…]    add an activity event
//	status <path> <status>          a file's status (signals StatusChanged)
//	pinned <path> <0|1>             whether a path is pinned (GetStatus flags)
//	kept <path> <reason>            Free leaves path downloaded, saying why
//	web <path> <url>                WebURL's answer for path (else an error)
//
// Calls it received are printed as "call <method> <args>".
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/PaulTrampert/fetchmount/internal/activity"
	"github.com/PaulTrampert/fetchmount/internal/dbusapi"
	"github.com/PaulTrampert/fetchmount/internal/node"
	"github.com/PaulTrampert/fetchmount/internal/status"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

type fake struct {
	mu        sync.Mutex
	profile   string
	root      string
	conflicts []*store.Conflict
	events    []activity.Event
	status    map[string]string
	pinned    map[string]bool
	kept      []node.Kept
	web       map[string]string // WebURL's answers
	info      map[string]any
	svc       *dbusapi.Service
}

func (f *fake) logCall(method string, args ...any) {
	fmt.Printf("call %s %v\n", method, args)
}

func (f *fake) Status(ctx context.Context, rel string) (string, status.Flags, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st, ok := f.status[rel]
	if !ok {
		return "", status.Flags{}, store.ErrNotFound
	}
	return st, status.Flags{Conflict: st == "conflict", Pinned: f.pinned[rel]}, nil
}

func (f *fake) Pin(ctx context.Context, rel string, pinned bool) error {
	f.logCall("Pin", rel, pinned)
	f.mu.Lock()
	f.pinned[rel] = pinned
	f.mu.Unlock()
	f.svc.StatusChanged(rel)
	return nil
}

func (f *fake) Free(ctx context.Context, rel string, unpin bool) (node.FreeResult, error) {
	f.logCall("Free", rel, unpin)
	f.mu.Lock()
	defer f.mu.Unlock()
	return node.FreeResult{Files: 1, Bytes: 1 << 10, Kept: f.kept}, nil
}

// Usage has nothing scripted yet: no client of the fake asks for it.
func (f *fake) Usage(ctx context.Context, rel string, localOnly bool) (store.UsageEntry, []store.UsageEntry, error) {
	f.logCall("GetUsage", rel, localOnly)
	return store.UsageEntry{}, nil, store.ErrNotFound
}

func (f *fake) Hydrate(ctx context.Context, rel string) error {
	f.logCall("Hydrate", rel)
	return nil
}

func (f *fake) Conflicts(ctx context.Context) ([]*store.Conflict, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*store.Conflict{}, f.conflicts...), nil
}

func (f *fake) Resolve(ctx context.Context, id int64, keep string) error {
	f.logCall("Resolve", id, keep)
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, c := range f.conflicts {
		if c.ID == id {
			f.conflicts = append(f.conflicts[:i], f.conflicts[i+1:]...)
			f.info["conflicts"] = int64(len(f.conflicts))
			f.svc.StatusChanged(c.Path)
			return nil
		}
	}
	return store.ErrNotFound
}

func (f *fake) Refresh(ctx context.Context) error {
	f.logCall("Refresh")
	return nil
}

func (f *fake) Info(ctx context.Context) (map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]any{}
	for k, v := range f.info {
		out[k] = v
	}
	return out, nil
}

func (f *fake) Pause(ctx context.Context, paused bool) error {
	f.logCall("Pause", paused)
	f.mu.Lock()
	f.info["paused"] = paused
	f.mu.Unlock()
	go f.svc.PauseChanged(paused)
	return nil
}

func (f *fake) ResetFolderIcon(ctx context.Context) error {
	f.logCall("ResetFolderIcon")
	return nil
}

func (f *fake) FolderMetadataChanged(ctx context.Context) error {
	f.logCall("FolderMetadataChanged")
	return nil
}

// WebURL gives the address set with "web", or the error for an item not
// uploaded yet.
func (f *fake) WebURL(ctx context.Context, rel string) (string, error) {
	f.logCall("WebURL", rel)
	f.mu.Lock()
	defer f.mu.Unlock()
	if u, ok := f.web[rel]; ok {
		return u, nil
	}
	return "", errors.New("it isn't in the cloud yet")
}

func (f *fake) Activity(ctx context.Context) ([]activity.Event, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]activity.Event, len(f.events))
	for i, e := range f.events {
		out[len(out)-1-i] = e
	}
	return out, nil
}

func (f *fake) command(line string) error {
	w := strings.Fields(line)
	if len(w) == 0 {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	num := func() (int64, error) {
		if len(w) < 2 {
			return 0, fmt.Errorf("%s: missing number", w[0])
		}
		return strconv.ParseInt(w[1], 10, 64)
	}
	switch w[0] {
	case "conflict":
		if len(w) < 3 {
			return fmt.Errorf("conflict <kind> <path> [copy]")
		}
		c := &store.Conflict{ID: int64(len(f.conflicts) + 100), Kind: store.ConflictKind(w[1]), Path: w[2], Created: time.Now()}
		if len(w) > 3 {
			c.CopyPath = strings.Join(w[3:], " ")
		}
		f.conflicts = append(f.conflicts, c)
		f.info["conflicts"] = int64(len(f.conflicts))
		go f.svc.ConflictDetected(c)
	case "connectivity":
		if len(w) < 2 {
			return fmt.Errorf("connectivity <state>")
		}
		f.info["connectivity"] = w[1]
		go f.svc.ConnectivityChanged(w[1])
	case "syncing", "pending", "errors":
		n, err := num()
		if err != nil {
			return err
		}
		key := map[string]string{"syncing": "syncing", "pending": "pending_ops", "errors": "errors"}[w[0]]
		f.info[key] = n
		f.svc.ActivityChanged()
	case "full":
		if len(w) < 2 {
			return fmt.Errorf("full <0|1>")
		}
		f.info["quota_full"] = w[1] == "1"
		f.svc.ActivityChanged()
	case "event":
		if len(w) < 3 {
			return fmt.Errorf("event <kind> <path> [error…]")
		}
		e := activity.Event{Time: time.Now(), Kind: activity.Kind(w[1]), Path: w[2]}
		if len(w) > 3 {
			e.Err = strings.Join(w[3:], " ")
		}
		f.events = append(f.events, e)
		f.svc.ActivityChanged()
	case "status":
		if len(w) < 3 {
			return fmt.Errorf("status <path> <status>")
		}
		f.status[w[1]] = w[2]
		f.svc.StatusChanged(w[1])
	case "pinned":
		if len(w) < 3 {
			return fmt.Errorf("pinned <path> <0|1>")
		}
		f.pinned[w[1]] = w[2] == "1"
		f.svc.StatusChanged(w[1])
	case "web":
		if len(w) < 3 {
			return fmt.Errorf("web <path> <url>")
		}
		f.web[w[1]] = w[2]
	case "kept":
		if len(w) < 3 {
			return fmt.Errorf("kept <path> <reason>")
		}
		f.kept = append(f.kept, node.Kept{Path: w[1], Reason: w[2]})
	default:
		return fmt.Errorf("unknown command %q", w[0])
	}
	return nil
}

func main() {
	profile := flag.String("profile", "work", "profile name")
	root := flag.String("root", "/tmp/Cloud", "the mount's path")
	flag.Parse()
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		log.Fatal(err)
	}
	f := &fake{profile: *profile, root: *root, status: map[string]string{}, pinned: map[string]bool{}, web: map[string]string{}, info: map[string]any{
		"name": *profile, "local": *root, "remote": "fake:", "connectivity": "online", "watching": "poll",
		"files": int64(10), "dirs": int64(2), "cloud_only": int64(8), "downloaded": int64(2),
		"total_size": int64(1 << 20), "local_size": int64(1 << 10), "pending_ops": int64(0),
		"conflicts": int64(0), "syncing": int64(0), "errors": int64(0), "paused": false,
	}}
	if f.svc, err = dbusapi.Serve(conn, *profile, *root, f); err != nil {
		log.Fatal(err)
	}
	fmt.Println("ready", dbusapi.BusName(*profile))
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		if err := f.command(sc.Text()); err != nil {
			fmt.Println("error", err)
			continue
		}
		fmt.Println("ok")
	}
	// stdin closed: keep serving until killed.
	select {}
}
