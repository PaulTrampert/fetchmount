// Package daemon wires one profile's components together (PLAN.md §5, §8.10).
package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/activity"
	"github.com/PaulTrampert/fetchmount/internal/backing"
	"github.com/PaulTrampert/fetchmount/internal/config"
	"github.com/PaulTrampert/fetchmount/internal/conn"
	"github.com/PaulTrampert/fetchmount/internal/foldericon"
	"github.com/PaulTrampert/fetchmount/internal/frontend/fuse"
	"github.com/PaulTrampert/fetchmount/internal/hydrate"
	"github.com/PaulTrampert/fetchmount/internal/indexers"
	"github.com/PaulTrampert/fetchmount/internal/node"
	"github.com/PaulTrampert/fetchmount/internal/nohydrate"
	"github.com/PaulTrampert/fetchmount/internal/outbox"
	"github.com/PaulTrampert/fetchmount/internal/pause"
	"github.com/PaulTrampert/fetchmount/internal/remote"
	"github.com/PaulTrampert/fetchmount/internal/remotecfg"
	"github.com/PaulTrampert/fetchmount/internal/service"
	"github.com/PaulTrampert/fetchmount/internal/space"
	"github.com/PaulTrampert/fetchmount/internal/store"
	"github.com/PaulTrampert/fetchmount/internal/walker"
	"github.com/PaulTrampert/fetchmount/internal/watch"
)

// MetaRemote records which remote a DB was built from.
const MetaRemote = "remote"

// MetaNetworkMount is set once the daemon has added the profile's folder to
// KDE's network_mounts (indexers.Exclude): profile remove takes the entry
// out only then, since the user may have listed the folder themselves.
const MetaNetworkMount = "kde_network_mount"

// MetaTraits keeps the remote's traits (remote.Traits, as JSON) from the
// last connection.
const MetaTraits = "remote_traits"

// TrashKeep is how long local files deleted on the remote stay in
// .fetchmount/trash (PLAN.md §8.7).
const TrashKeep = 7 * 24 * time.Hour

// Options configures a daemon run.
type Options struct {
	Profile   *config.Profile
	StateDir  string
	Log       *slog.Logger
	FuseDebug bool
	// Remote overrides the rclone remote (tests).
	Remote remote.Remote
}

// OpenDB opens the profile's metadata DB, creating it (with its root node)
// if needed, and checks it belongs to the profile's remote.
func OpenDB(ctx context.Context, stateDir string, p *config.Profile) (*store.DB, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	db, err := store.Open(filepath.Join(stateDir, "meta.db"))
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*store.DB, error) { db.Close(); return nil, err }
	if err := db.EnsureRoot(ctx, time.Now()); err != nil {
		return fail(err)
	}
	got, err := db.GetMeta(ctx, MetaRemote)
	if err != nil {
		return fail(err)
	}
	switch got {
	case "":
		if err := db.SetMeta(ctx, MetaRemote, p.Remote); err != nil {
			return fail(err)
		}
	case p.Remote:
	default:
		return fail(fmt.Errorf("state in %s belongs to remote %q, but profile %q now says %q; "+
			"move that directory away to start afresh", stateDir, got, p.Name, p.Remote))
	}
	return db, nil
}

// Run serves the profile until ctx is cancelled.
// Start-up order follows §8.10: DB → reconcile the local directory (it
// holds the content, underneath the mount) → mount → walk.
func Run(ctx context.Context, o Options) error {
	p, log := o.Profile, o.Log
	db, err := OpenDB(ctx, o.StateDir, p)
	if err != nil {
		return err
	}
	defer db.Close()

	if err := prepareMountpoint(p.Local, log); err != nil {
		return err
	}
	// Before the mount, so an indexer never starts on it (PLAN.md §8.3).
	if indexers.Exclude(ctx, p.Local, log) {
		if err := db.SetMeta(ctx, MetaNetworkMount, "1"); err != nil {
			log.Warn("could not record the network_mounts entry (profile remove will leave it)", "err", err)
		}
	}
	back, err := backing.Open(p.Local)
	if err != nil {
		return err
	}
	defer back.Close()
	ignore, err := node.NewIgnore(p.Ignore)
	if err != nil {
		return err
	}
	noHydrate, err := nohydrate.New(p.NoHydrate)
	if err != nil {
		return err
	}
	nodes := node.New(db, back, log)
	nodes.SetWriteOptions(node.WriteOptions{Debounce: p.UploadDelay.Duration, MaxDirtyAge: time.Minute, Ignore: ignore})
	if err := nodes.Recover(ctx); err != nil {
		return fmt.Errorf("recover: %w", err)
	}
	// After Recover, which forgets a .directory synced before the name
	// was reserved.
	writeFolderIcon(back, p, log)
	// M0 kept content in a cache under the state directory; it has been
	// reconciled away (those files are stubs again).
	if err := os.RemoveAll(filepath.Join(o.StateDir, "cache")); err != nil {
		log.Warn("removing the old content cache", "err", err)
	}
	r := o.Remote
	if r == nil {
		lazy := remote.NewLazy(p.Remote)
		lazy.Known, lazy.OnConnect = loadTraits(ctx, db, log)
		lazy.Env = service.Env{Log: log, Setting: p.Setting}
		r = lazy
	}
	nodes.Traits = r.Traits
	// The probe uses the remote as it is: limited, it could queue behind
	// long downloads and make the remote look offline.
	mon := newMonitor(r, p, log)
	// Everything else shares one limit on operations in flight (#109), if
	// the profile or the backend has one.
	backend, _ := remotecfg.Kind(p.Remote)
	if n := p.RemoteOps(backend); n > 0 {
		r = remote.NewLimited(r, n)
		log.Info("remote operations at once", "max", n, "backend", backend)
	} else {
		log.Info("remote operations at once", "max", "unlimited", "backend", backend)
	}
	if lf, ok := r.(remote.LockedFolders); ok {
		nodes.LockedBy = lf.Locked
	}
	act := activity.New()
	paused, err := db.GetMeta(ctx, MetaPaused)
	if err != nil {
		return err
	}
	gate := pause.New(paused != "")
	if gate.Paused() {
		log.Info("syncing is paused (resume with: fetchmount resume)")
	}
	h := hydrate.New(db, r, nodes, p.HydrateTimeout.Duration, log)
	h.Conn, h.Activity, h.Pause = mon, act, gate
	ob := outbox.New(db, r, nodes, mon, p.HydrateTimeout.Duration, log)
	ob.Activity, ob.Pause = act, gate
	nodes.OnEnqueue = ob.Wake

	w := walker.New(db, r, p.WalkWorkers, log)
	w.OnListed = nodes.Materialize
	w.OnRefused = nodes.ListRefused
	watcher := watch.New(watch.Options{
		DB: db, R: r, Nodes: nodes, Conn: mon, Pause: gate, Log: log,
		PollInterval: p.PollInterval.Duration, FullInterval: p.FullReconcileInterval.Duration,
		Workers: p.WalkWorkers, ListTimeout: p.HydrateTimeout.Duration,
		AfterPoll: func(err error) {
			if err := back.CleanTrash(time.Now().Add(-TrashKeep)); err != nil {
				log.Warn("emptying the trash", "err", err)
			}
		},
	})
	ob.Relist = watcher.Relist
	h.Relist = watcher.Relist

	keeper := space.New(space.Options{
		DB: db, Nodes: nodes, Hydrator: h, Conn: mon, Pause: gate, Log: log,
		MaxSize: int64(p.Cache.MaxSize), MinFree: int64(p.Cache.MinFree), KeepRecent: p.Cache.KeepRecent.Duration,
		DiskFree: func() (int64, error) {
			var st syscall.Statfs_t
			if err := back.Statfs(&st); err != nil {
				return 0, err
			}
			return int64(st.Bavail) * st.Bsize, nil
		},
	})
	nodes.OnSpace = keeper.Wake

	// The desktop side is optional: without a session bus (a server, a
	// system without D-Bus) the daemon works the same, just silently.
	desk := newDesktop(ctx, p, log, db, nodes, h, watcher, mon, act, gate, keeper, r, func() {
		ob.Wake()
		keeper.Wake()
	})
	defer desk.close()
	desk.full, desk.retryNow = ob.Full, ob.RetryNow

	f, err := fuse.Mount(p.Local, fuse.Options{
		DB: db, Lister: w, Hydrator: h, Nodes: nodes, Conn: mon, Activity: act, NoHydrate: noHydrate, Log: log,
		FsName: "fetchmount:" + p.Name, Debug: o.FuseDebug, OnUnavailable: desk.unavailable, Profile: desk.ProfileState,
		FolderIcons: strings.Join(foldericon.Candidates(remotecfg.Kind(p.Remote)), " "),
	})
	if err != nil {
		return fmt.Errorf("mount %s: %w", p.Local, err)
	}
	nodes.OnStale = h.Refresh
	nodes.OnChange = func(c node.Change) {
		f.Invalidate(c)
		desk.changed(c)
	}
	resetIcon := func() error {
		if _, err := UpdateFolderIcon(back, FolderIcon(p), true); err != nil {
			return err
		}
		f.FolderIconChanged()
		return nil
	}
	desk.resetIcon.Store(&resetIcon)
	touchRoot := back.Touch
	desk.touchRoot.Store(&touchRoot)
	nodes.OnConflict = desk.conflict
	nodes.OnResolved = desk.resolved
	log.Info("mounted", "local", p.Local, "remote", p.Remote)
	notifySystemd("READY=1\nSTATUS=mounted " + p.Local)

	wctx, stopWalk := context.WithCancel(ctx)
	defer stopWalk()
	if err := w.Start(wctx); err != nil {
		f.Unmount()
		return err
	}
	mon.Subscribe(func(s conn.State) {
		if s == conn.Online {
			go w.Retry()
			keeper.Wake() // pinned files that couldn't be downloaded
		}
		desk.connectivity(s)
	})
	go mon.Run(wctx)
	// The folder in KDE's Places, with its icon. Before the database is
	// closed, the runs started are waited for; stopWalk kills a helper
	// still running.
	pl := &places{p: p, db: db, log: log}
	defer pl.wait()
	pl.start(wctx)
	// KDE's icon theme may change while the daemon runs.
	if err := foldericon.WatchKDE(wctx, time.Second, func() {
		if writeFolderIcon(back, p, log) {
			f.FolderIconChanged()
			desk.folderIconChanged()
		}
		pl.start(wctx)
	}); err != nil {
		log.Warn("not watching KDE's icon theme", "err", err)
	}
	// rclone waits out throttling inside its calls; its responses say so.
	go remote.ThrottleWatch(2*time.Second, wctx.Done(), func() { mon.Throttled(0) })
	go watcher.Run(wctx, w.Done())
	obDone := make(chan struct{})
	go func() { ob.Run(wctx); close(obDone) }()
	keeperDone := make(chan struct{})
	go func() { keeper.Run(wctx); close(keeperDone) }()
	keeper.Wake()
	go func() {
		if err := conn.WatchNetwork(wctx, mon.NetworkChanged); err != nil {
			log.Warn("not watching network changes", "err", err)
		}
	}()

	unmounted := make(chan struct{})
	go func() { f.Wait(); close(unmounted) }()
	select {
	case <-ctx.Done():
	case <-unmounted:
		log.Warn("filesystem unmounted externally")
		stopWalk()
		<-obDone
		<-keeperDone
		return nil
	}

	notifySystemd("STOPPING=1")
	stopWalk()
	<-obDone
	<-keeperDone
	for i := 0; ; i++ {
		err := f.Unmount()
		if err == nil {
			break
		}
		if i == 20 {
			log.Warn("mount busy; detaching lazily", "err", err)
			if err := f.Detach(); err != nil {
				log.Warn("detaching", "err", err)
			}
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	log.Info("unmounted", "local", p.Local)
	return nil
}

// newMonitor returns the connectivity monitor for remote r.
func newMonitor(r remote.Remote, p *config.Profile, log *slog.Logger) *conn.Monitor {
	o := conn.Options{
		ProbeTimeout: p.ProbeTimeout.Duration,
		Log:          log,
		IsAuth:       remote.IsAuthError,
		Throttle:     remote.ThrottleOf,
		Refused:      remote.IsRefusal,
		Probe: func(ctx context.Context) error {
			_, err := r.List(ctx, "")
			return err
		},
	}
	if l, ok := r.(*remote.Lazy); ok {
		o.Probe = l.Probe
		o.OnOffline = l.Reset
		o.OnOnline = l.Reset
	}
	return conn.New(o)
}

// prepareMountpoint creates the mount directory and clears a dead mount
// left behind by a crashed daemon (ENOTCONN).
func prepareMountpoint(dir string, log *slog.Logger) error {
	_, err := os.Stat(dir)
	if errors.Is(err, syscall.ENOTCONN) {
		log.Warn("clearing stale mount", "local", dir)
		if out, err := exec.Command("fusermount3", "-u", "-z", dir).CombinedOutput(); err != nil {
			return fmt.Errorf("clearing stale mount on %s: %v: %s", dir, err, out)
		}
		_, err = os.Stat(dir)
	}
	if errors.Is(err, os.ErrNotExist) {
		return os.MkdirAll(dir, 0o755)
	}
	return err
}

// notifySystemd sends an sd_notify message if running under Type=notify.
func notifySystemd(state string) {
	addr := os.Getenv("NOTIFY_SOCKET")
	if addr == "" {
		return
	}
	if addr[0] == '@' {
		addr = "\x00" + addr[1:]
	}
	c, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: addr, Net: "unixgram"})
	if err != nil {
		return
	}
	defer c.Close()
	c.Write([]byte(state))
}

// loadTraits returns the remote's traits stored by an earlier connection
// (the zero value if there was none), and a function that stores new ones.
// They are stored so that case-insensitivity is known while offline.
func loadTraits(ctx context.Context, db *store.DB, log *slog.Logger) (remote.Traits, func(remote.Traits)) {
	var known remote.Traits
	if v, err := db.GetMeta(ctx, MetaTraits); err != nil {
		log.Warn("reading the remote's traits", "err", err)
	} else if v != "" {
		if err := json.Unmarshal([]byte(v), &known); err != nil {
			log.Warn("reading the remote's traits", "err", err)
		}
	}
	var mu sync.Mutex
	stored := known
	return known, func(t remote.Traits) {
		mu.Lock()
		defer mu.Unlock()
		if t == stored {
			return
		}
		stored = t
		log.Info("remote traits", "case_insensitive", t.CaseInsensitive, "no_empty_dirs", t.NoEmptyDirs)
		b, _ := json.Marshal(t)
		if err := db.SetMeta(context.Background(), MetaTraits, string(b)); err != nil {
			log.Warn("storing the remote's traits", "err", err)
		}
	}
}
