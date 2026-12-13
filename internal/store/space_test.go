package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"
)

// usageTree lists dirs × subs × files clean files, d<i>/s<j>/f<k>, and
// returns the ID of each path.
func usageTree(t testing.TB, d *DB, dirs, subs, files int) map[string]int64 {
	t.Helper()
	ctx := context.Background()
	ids := map[string]int64{"": RootID}
	list := func(parent string, es []Entry) {
		if err := d.ApplyListing(ctx, ids[parent], es); err != nil {
			t.Fatal(err)
		}
		for _, e := range es {
			p := e.Name
			if parent != "" {
				p = parent + "/" + e.Name
			}
			n, err := d.Lookup(ctx, ids[parent], e.Name)
			if err != nil {
				t.Fatal(err)
			}
			ids[p] = n.ID
		}
	}
	var es []Entry
	for i := range dirs {
		es = append(es, Entry{Name: fmt.Sprintf("d%d", i), Kind: KindDir})
	}
	list("", es)
	for i := range dirs {
		dp := fmt.Sprintf("d%d", i)
		es = nil
		for j := range subs {
			es = append(es, Entry{Name: fmt.Sprintf("s%d", j), Kind: KindDir})
		}
		list(dp, es)
		for j := range subs {
			es = nil
			for k := range files {
				es = append(es, Entry{Name: fmt.Sprintf("f%d", k), Kind: KindFile, Size: 1})
			}
			list(fmt.Sprintf("%s/s%d", dp, j), es)
		}
	}
	err := d.Update(ctx, func(tx *Tx) error {
		for p, id := range ids {
			if strings.Contains(p, "/f") {
				if err := tx.MarkHydrated(id, Version{Size: 1}, ""); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

// UsageOf's freeable leaves out exactly the files Tx.Touching reports,
// whether the op is at the file, above it (in or above the folder asked
// about) or below it, and for either end of a move.
func TestUsageOfFreeableMatchesTouching(t *testing.T) {
	ctx := context.Background()
	d := openTest(t)
	ids := usageTree(t, d, 4, 3, 5)
	for _, o := range []Op{
		{Kind: OpUpload, Path: "d0/s0/f0"},
		{Kind: OpRmdir, Path: "d1/s1", IsDir: true},
		{Kind: OpMove, Path: "elsewhere", Path2: "d2/s2"},
		{Kind: OpMove, Path: "d3/s0/f1", Path2: "gone"},
		{Kind: OpDelete, Path: "d3/s1/f2/old"}, // a file that replaced a folder
		{Kind: OpMkdir, Path: "d3", IsDir: true},
		{Kind: OpUpload, Path: "d0/s1/f1x"}, // a name that starts like f1
		{Kind: OpUpload, Path: "d0/s"},
	} {
		enqueue(t, d, o)
	}

	// What Free would release, file by file, below p.
	want := func(p string) int64 {
		var n int64
		d.Update(ctx, func(tx *Tx) error {
			for q := range ids {
				if !strings.Contains(q, "/f") || (p != "" && q != p && !strings.HasPrefix(q, p+"/")) {
					continue
				}
				busy, err := tx.Touching(q)
				if err != nil {
					t.Fatal(err)
				}
				if !busy {
					n++
				}
			}
			return nil
		})
		return n
	}
	for _, p := range []string{"", "d0", "d0/s0", "d0/s1", "d1", "d2", "d3", "d3/s0", "d3/s1", "d3/s1/f2", "d0/s1/f1"} {
		self, kids, err := d.UsageOf(ctx, ids[p], nil, false)
		if err != nil {
			t.Fatal(err)
		}
		if w := want(p); self.Freeable != w {
			t.Errorf("%q: freeable %d, want %d", p, self.Freeable, w)
		}
		for _, k := range kids {
			q := k.Name
			if p != "" {
				q = p + "/" + k.Name
			}
			if w := want(q); k.Freeable != w {
				t.Errorf("%q: freeable %d, want %d", q, k.Freeable, w)
			}
		}
	}
	if self, _, _ := d.UsageOf(ctx, RootID, nil, false); self.Freeable == 0 || self.Freeable == self.Local {
		t.Errorf("root: freeable %d of %d: the ops should keep some files, not all", self.Freeable, self.Local)
	}
}

// The outbox is read once per call, not once per file: GetUsage on a big
// tree stays fast while many changes wait to upload. In the query plan,
// no read of the outbox may sit in a correlated subquery (run per row)
// unless a MATERIALIZE between them makes it run once.
func TestUsageOfReadsOutboxOnce(t *testing.T) {
	d := openTest(t)
	rows, err := d.db.QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+usageOf,
		sql.Named("id", RootID), sql.Named("root", RootID), sql.Named("touched", "{}"), sql.Named("lo", false))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type step struct {
		parent int
		detail string
	}
	plan := map[int]step{}
	var all []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		plan[id] = step{parent, detail}
		all = append(all, detail)
	}
	reads := 0
	for _, s := range plan {
		if !strings.HasSuffix(s.detail, " outbox") && !strings.Contains(s.detail, " outbox ") {
			continue
		}
		reads++
		for p := s.parent; p != 0; p = plan[p].parent {
			up := plan[p].detail
			if strings.HasPrefix(up, "MATERIALIZE") {
				break
			}
			if strings.Contains(up, "CORRELATED") {
				t.Errorf("the outbox is read once per row (%q under %q):\n%s", s.detail, up, strings.Join(all, "\n"))
			}
		}
	}
	if reads == 0 {
		t.Errorf("no read of the outbox in the plan:\n%s", strings.Join(all, "\n"))
	}
}

// 50k clean files below the root, 5000 uses not written yet, and 0 or
// 2000 new files waiting to upload, spread over the folders.
func BenchmarkUsageOf(b *testing.B) {
	for _, nops := range []int{0, 2000} {
		b.Run(fmt.Sprintf("ops=%d", nops), func(b *testing.B) {
			d := openTest(b)
			ids := usageTree(b, d, 50, 20, 50)
			touched := map[int64]time.Time{}
			for p, id := range ids {
				if len(touched) < 5000 && strings.Contains(p, "/f") {
					touched[id] = time.Now()
				}
			}
			for i := range nops {
				enqueue(b, d, Op{Kind: OpUpload, Path: fmt.Sprintf("d%d/s%d/new%d.jpg", i%50, i%20, i)})
			}
			ctx := context.Background()
			for b.Loop() {
				if _, _, err := d.UsageOf(ctx, RootID, touched, false); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// localOnly keeps a folder whose only downloaded files are empty: it has
// local files, if no local bytes.
func TestUsageOfLocalOnlyEmptyFiles(t *testing.T) {
	ctx := context.Background()
	d := openTest(t)
	d.ApplyListing(ctx, RootID, []Entry{{Name: "empty", Kind: KindDir}, {Name: "stubs", Kind: KindDir}})
	e, _ := d.Lookup(ctx, RootID, "empty")
	s, _ := d.Lookup(ctx, RootID, "stubs")
	d.ApplyListing(ctx, e.ID, []Entry{{Name: ".keep", Kind: KindFile}})
	d.ApplyListing(ctx, s.ID, []Entry{{Name: "x", Kind: KindFile, Size: 3}})
	keep, _ := d.Lookup(ctx, e.ID, ".keep")
	if err := d.Update(ctx, func(tx *Tx) error { return tx.MarkHydrated(keep.ID, Version{}, "") }); err != nil {
		t.Fatal(err)
	}
	_, kids, err := d.UsageOf(ctx, RootID, nil, true)
	if err != nil || len(kids) != 1 || kids[0].Name != "empty" || kids[0].LocalFiles != 1 {
		t.Errorf("local only: %+v, %v", kids, err)
	}
}
