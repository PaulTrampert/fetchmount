package activity

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

func TestSyncingAndErrors(t *testing.T) {
	tr := New()
	var changed []int64
	var events int
	tr.OnChange = func(id int64) { changed = append(changed, id) }
	tr.OnEvent = func(Event) { events++ }

	tr.Start(7)
	tr.Start(7) // a refresh while a download runs: one change, not two
	if !tr.Syncing(7) || tr.Syncing(8) {
		t.Fatal("7 should be syncing, 8 not")
	}
	if n, _ := tr.Counts(); n != 2 {
		t.Errorf("syncing count = %d, want 2", n)
	}
	tr.Finish(7, Event{Kind: Download, Path: "a", Err: "hash mismatch"}, true)
	if !tr.Syncing(7) {
		t.Error("7 has a second transfer running")
	}
	tr.Finish(7, Event{Kind: Download, Path: "a", Err: "offline"}, false)
	if tr.Syncing(7) {
		t.Error("7 still syncing")
	}
	if e, ok := tr.Failed(7); !ok || e != "hash mismatch" {
		t.Errorf("Failed(7) = %q, %v; an unmarked failure must not replace the marked one", e, ok)
	}
	if !slices.Equal(changed, []int64{7, 7, 7}) {
		t.Errorf("changes %v, want [7 7 7] (started, failed, stopped)", changed)
	}

	changed = nil
	tr.Start(7)
	tr.Finish(7, Event{Kind: Upload, Path: "a"}, false)
	if _, ok := tr.Failed(7); ok {
		t.Error("a success clears the error")
	}
	if _, f := tr.Counts(); f != 0 {
		t.Errorf("failed count = %d", f)
	}
	if events != 3 {
		t.Errorf("events = %d, want 3", events)
	}

	// Abandon: no event, no error change.
	tr.Start(9)
	tr.Abandon(9)
	if tr.Syncing(9) || events != 3 || len(tr.Events()) != 3 {
		t.Error("abandon must only stop the transfer")
	}

	// Node 0 (a delete, no node) counts but never fails or signals.
	changed = nil
	tr.Start(0)
	tr.Finish(0, Event{Kind: Delete, Path: "gone", Err: "denied"}, true)
	if len(changed) != 0 || len(tr.FailedIDs()) != 0 {
		t.Errorf("node 0: changes %v, failed %v", changed, tr.FailedIDs())
	}

	tr.Start(3)
	tr.Finish(3, Event{Kind: Upload, Err: "denied"}, true)
	tr.Clear(3)
	if _, ok := tr.Failed(3); ok {
		t.Error("Clear")
	}
}

func TestRecentIsBoundedNewestFirst(t *testing.T) {
	tr := New()
	base := time.Unix(1800000000, 0)
	for i := range Recent + 5 {
		tr.Start(1)
		tr.Finish(1, Event{Time: base.Add(time.Duration(i) * time.Second), Kind: Upload, Path: fmt.Sprint(i)}, false)
	}
	evs := tr.Events()
	if len(evs) != Recent {
		t.Fatalf("%d events, want %d", len(evs), Recent)
	}
	if evs[0].Path != fmt.Sprint(Recent+4) || evs[len(evs)-1].Path != "5" {
		t.Errorf("newest %s, oldest %s", evs[0].Path, evs[len(evs)-1].Path)
	}
}

func TestNilTracker(t *testing.T) {
	var tr *Tracker
	tr.Start(1)
	tr.Finish(1, Event{}, true)
	tr.Abandon(1)
	tr.Clear(1)
	if tr.Syncing(1) || tr.Events() != nil {
		t.Error("nil tracker")
	}
}
