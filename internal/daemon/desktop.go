package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"path"
	"sync/atomic"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/PaulTrampert/fetchmount/internal/activity"
	"github.com/PaulTrampert/fetchmount/internal/config"
	"github.com/PaulTrampert/fetchmount/internal/conn"
	"github.com/PaulTrampert/fetchmount/internal/dbusapi"
	"github.com/PaulTrampert/fetchmount/internal/hydrate"
	"github.com/PaulTrampert/fetchmount/internal/node"
	"github.com/PaulTrampert/fetchmount/internal/notify"
	"github.com/PaulTrampert/fetchmount/internal/pause"
	"github.com/PaulTrampert/fetchmount/internal/remote"
	"github.com/PaulTrampert/fetchmount/internal/service"
	"github.com/PaulTrampert/fetchmount/internal/space"
	"github.com/PaulTrampert/fetchmount/internal/status"
	"github.com/PaulTrampert/fetchmount/internal/store"
	"github.com/PaulTrampert/fetchmount/internal/watch"
)

// desktop connects the daemon to the session bus: the D-Bus API (PLAN.md
// §10.1) and desktop notifications (§9). Every method is safe to call
// without a bus, and none blocks.
type desktop struct {
	p       *config.Profile
	log     *slog.Logger
	db      *store.DB
	nodes   *node.Manager
	h       *hydrate.Hydrator
	watcher *watch.Watcher
	mon     *conn.Monitor
	act     *activity.Tracker
	gate    *pause.Gate
	keeper  *space.Keeper
	// r is the remote, for View Online (WebURL).
	r remote.Remote
	// resumed is called after syncing is resumed (wakes the outbox).
	resumed func()
	// full and retryNow are the outbox's (set once it exists).
	full     func() bool
	retryNow func(context.Context) error
	// resetIcon writes the root .directory with force (set once mounted,
	// while the D-Bus API may already be called).
	resetIcon atomic.Pointer[func() error]
	// touchRoot is backing.Dir.Touch on the store under the mount (set
	// once mounted: before, the parent's entry is the store itself).
	touchRoot atomic.Pointer[func() error]

	bus *dbus.Conn
	svc *dbusapi.Service
	n   *notify.Notifier
	// kick wakes watchProfile (see profileChanged).
	kick chan struct{}
}

// SessionBus connects to the session bus (a variable for tests).
var SessionBus = func() (*dbus.Conn, error) { return dbus.ConnectSessionBus() }

func newDesktop(ctx context.Context, p *config.Profile, log *slog.Logger, db *store.DB, nodes *node.Manager,
	h *hydrate.Hydrator, watcher *watch.Watcher, mon *conn.Monitor, act *activity.Tracker, gate *pause.Gate,
	keeper *space.Keeper, r remote.Remote, resumed func()) *desktop {
	d := &desktop{p: p, log: log, db: db, nodes: nodes, h: h, watcher: watcher, mon: mon, act: act, gate: gate,
		keeper: keeper, r: r, resumed: resumed, kick: make(chan struct{}, 1)}
	act.OnChange = d.activityChanged
	act.OnEvent = func(activity.Event) {
		if d.svc != nil {
			d.svc.ActivityChanged()
		}
	}
	bus, err := SessionBus()
	if err != nil {
		log.Warn("no session bus: no D-Bus API or desktop notifications", "err", err)
		return d
	}
	d.bus = bus
	if d.svc, err = dbusapi.Serve(bus, p.Name, p.Local, d); err != nil {
		log.Warn("D-Bus API not available", "err", err)
	} else {
		go d.watchProfile(ctx)
	}
	d.n, err = notify.New(notify.Options{Conn: bus, Log: log, Profile: p.Name, Root: p.Local,
		Resolve: func(id int64, keep string) error { return nodes.Resolve(context.Background(), id, keep) }})
	if err != nil {
		log.Warn("desktop notifications not available", "err", err)
	}
	return d
}

func (d *desktop) close() {
	if d.n != nil {
		d.n.CloseAll()
	}
	if d.bus != nil {
		d.bus.Close()
	}
}

// changed is the node manager's OnChange (called with its lock held).
func (d *desktop) changed(c node.Change) {
	d.profileChanged() // the outbox, or a conflict copy
	if d.svc == nil {
		return
	}
	d.svc.StatusChanged(c.Path)
	if c.Name != "" { // an entry came or went
		dir := path.Dir(c.Path)
		if dir == "." {
			dir = ""
		}
		d.svc.DirChanged(dir)
	}
}

// folderIconChanged tells file managers that the mount root's icon
// changed.
func (d *desktop) folderIconChanged() {
	if d.svc != nil {
		d.svc.FolderIconChanged()
	}
}

// ResetFolderIcon implements dbusapi.Backend (fetchmount folder-icon
// reset): the root .directory gets the icon resolved now, over the
// user's. File managers are told even if the file didn't change: the CLI
// has cleared the GVfs metadata, which the GTK extension then sets again.
func (d *desktop) ResetFolderIcon(ctx context.Context) error {
	reset := d.resetIcon.Load()
	if reset == nil {
		return errors.New("the folder isn't mounted yet")
	}
	if err := (*reset)(); err != nil {
		return err
	}
	d.folderIconChanged()
	// The CLI has cleared the GVfs metadata: GNOME Files shows the
	// cleared icon only once it reads the folder again. The extension
	// sets its own icon after the StatusChanged above, and asks for the
	// same; this one matters when it sets none.
	if err := d.FolderMetadataChanged(ctx); err != nil {
		d.log.Warn("telling file managers the folder changed", "err", err)
	}
	return nil
}

// FolderMetadataChanged implements dbusapi.Backend. GNOME Files (and the
// other GTK file managers) keep a file's info, its GVfs metadata with
// it, until a file monitor event for it or a reload; setting metadata
// raises no event, and a change to the mount root reaches no inotify
// watch on its parent. Touching the directory underneath the mount does:
// it is the parent's entry for the folder.
func (d *desktop) FolderMetadataChanged(ctx context.Context) error {
	touch := d.touchRoot.Load()
	if touch == nil {
		return errors.New("the folder isn't mounted yet")
	}
	return (*touch)()
}

// conflict is the node manager's OnConflict (called with its lock held).
func (d *desktop) conflict(c *store.Conflict) {
	d.profileChanged()
	if d.n != nil {
		d.n.Conflict(c)
	}
	if d.svc != nil {
		go d.svc.ConflictDetected(c)
	}
}

// resolved is the node manager's OnResolved (called with its lock held).
func (d *desktop) resolved(id int64) {
	d.profileChanged()
	if d.n != nil {
		d.n.Resolved(id)
	}
}

// unavailable is called when a stub can't be read offline.
func (d *desktop) unavailable(id int64) {
	if d.n == nil {
		return
	}
	if p, err := d.db.LocalPath(context.Background(), id); err == nil {
		d.n.Offline(p)
	}
}

func (d *desktop) connectivity(s conn.State) {
	d.profileChanged()
	if d.n != nil {
		if s == conn.AuthFailed {
			d.n.AuthFailed()
		} else if s == conn.Online {
			d.n.AuthRestored()
		}
	}
	if d.svc != nil {
		go d.svc.ConnectivityChanged(s.String())
	}
}

// activityChanged is the tracker's OnChange: node id started or stopped
// syncing, or failed.
func (d *desktop) activityChanged(id int64) {
	d.profileChanged()
	if d.svc == nil {
		return
	}
	if rel, err := d.db.LocalPath(context.Background(), id); err == nil {
		d.svc.StatusChanged(rel)
	}
}

// Status implements dbusapi.Backend.
func (d *desktop) Status(ctx context.Context, rel string) (string, status.Flags, error) {
	n, err := d.db.LookupPath(ctx, rel)
	if err != nil {
		return "", status.Flags{}, err
	}
	return status.Lookup(ctx, d.db, d.act, n)
}

// Pin implements dbusapi.Backend. Pinned files are downloaded in the
// background (the space keeper); this returns at once.
func (d *desktop) Pin(ctx context.Context, rel string, pinned bool) error {
	n, err := d.db.LookupPath(ctx, rel)
	if err != nil {
		return err
	}
	return d.nodes.Pin(ctx, n.ID, pinned)
}

// Free implements dbusapi.Backend.
func (d *desktop) Free(ctx context.Context, rel string, unpin bool) (node.FreeResult, error) {
	n, err := d.db.LookupPath(ctx, rel)
	if err != nil {
		return node.FreeResult{}, err
	}
	return d.nodes.Free(ctx, n.ID, unpin)
}

// Usage implements dbusapi.Backend.
func (d *desktop) Usage(ctx context.Context, rel string, localOnly bool) (store.UsageEntry, []store.UsageEntry, error) {
	n, err := d.db.LookupPath(ctx, rel)
	if err != nil {
		return store.UsageEntry{}, nil, err
	}
	return d.nodes.UsageOf(ctx, n.ID, localOnly)
}

// WebURLTimeout bounds asking the service for an item's web address: the
// user is waiting for a browser to open.
var WebURLTimeout = 30 * time.Second

// WebURL implements dbusapi.Backend (View Online, #20). The address comes
// from the service, by the item's ID: one call, ahead of background work.
// Only a web address is returned, so a service's answer can't make the
// desktop open something else.
func (d *desktop) WebURL(ctx context.Context, rel string) (string, error) {
	n, err := d.db.LookupPath(ctx, rel)
	if err != nil {
		return "", err
	}
	id, err := d.nodes.WebID(n)
	if err != nil {
		return "", err
	}
	if d.mon != nil && d.mon.State().Down() {
		return "", conn.ErrOffline
	}
	ask := func(ctx context.Context) (string, error) {
		wl, ok := d.r.(remote.WebLinker)
		if !ok {
			return "", service.ErrNotSupported
		}
		return wl.WebURL(ctx, id)
	}
	if n.Locked {
		// The service refuses its ID; it is asked for by path (#158).
		p, err := d.db.RemotePath(ctx, n.ID)
		if err != nil {
			return "", err
		}
		ask = func(ctx context.Context) (string, error) {
			lf, ok := d.r.(remote.LockedFolders)
			if !ok {
				return "", service.ErrNotSupported
			}
			return lf.LockedURL(ctx, p)
		}
	}
	ctx, cancel := context.WithTimeout(remote.Foreground(ctx), WebURLTimeout)
	defer cancel()
	u, err := ask(ctx)
	if errors.Is(err, service.ErrNotSupported) {
		return "", node.ErrNoWebView
	}
	if err != nil {
		return "", err
	}
	if !isWebURL(u) {
		return "", fmt.Errorf("the service gave an address that isn't a web page: %q", u)
	}
	return u, nil
}

// isWebURL reports whether u is an http(s) address with a host.
func isWebURL(u string) bool {
	p, err := url.Parse(u)
	return err == nil && (p.Scheme == "https" || p.Scheme == "http") && p.Host != ""
}

// Hydrate implements dbusapi.Backend.
func (d *desktop) Hydrate(ctx context.Context, rel string) error {
	n, err := d.db.LookupPath(ctx, rel)
	if err != nil {
		return err
	}
	files := []*store.Node{n}
	if n.IsDir() {
		if files, err = d.db.Subtree(ctx, n.ID); err != nil {
			return err
		}
	}
	failed := 0
	var first error
	for _, f := range files {
		if f.IsDir() || f.State != store.StateStub {
			continue
		}
		if err := d.h.Ensure(ctx, f.ID); err != nil {
			failed++
			if first == nil {
				first = err
			}
			if errors.Is(err, conn.ErrOffline) || ctx.Err() != nil {
				break
			}
		}
	}
	if first != nil {
		return fmt.Errorf("%d file(s) not downloaded: %w", failed, first)
	}
	return nil
}

// Conflicts implements dbusapi.Backend.
func (d *desktop) Conflicts(ctx context.Context) ([]*store.Conflict, error) {
	return d.db.Conflicts(ctx, false)
}

// Resolve implements dbusapi.Backend.
func (d *desktop) Resolve(ctx context.Context, id int64, keep string) error {
	return d.nodes.Resolve(ctx, id, keep)
}

// Refresh implements dbusapi.Backend (Sync Now, fetchmount refresh). Offline,
// it also checks at once whether the remote is back; and changes waiting
// after a failure, or for space, are tried again at once.
func (d *desktop) Refresh(ctx context.Context) error {
	if d.mon.State() != conn.Online {
		d.mon.Retry()
	}
	if d.retryNow != nil {
		if err := d.retryNow(ctx); err != nil {
			return err
		}
	}
	return d.watcher.Refresh(ctx)
}

// Info implements dbusapi.Backend.
func (d *desktop) Info(ctx context.Context) (map[string]any, error) {
	st, err := d.db.Stats(ctx)
	if err != nil {
		return nil, err
	}
	ops, err := d.db.Outbox(ctx)
	if err != nil {
		return nil, err
	}
	cs, err := d.db.Conflicts(ctx, false)
	if err != nil {
		return nil, err
	}
	syncing, _ := d.act.Counts()
	errs, err := d.failedCount(ctx)
	if err != nil {
		return nil, err
	}
	watching := "poll"
	if d.watcher.Notifying() {
		watching = "notify"
	}
	u, err := d.db.Usage(ctx)
	if err != nil {
		return nil, err
	}
	// What the mount root's user.fetchmount.profile xattr says.
	state := profileState(profileFacts{conflicts: len(cs), errors: errs, syncing: syncing, pending: len(ops),
		paused: d.gate.Paused(), conn: d.mon.State()})
	return map[string]any{
		"name":          d.p.Name,
		"local":         d.p.Local,
		"remote":        d.p.Remote,
		"state":         state,
		"connectivity":  d.mon.State().String(),
		"auth_error":    d.mon.AuthError(),
		"watching":      watching,
		"poll_interval": d.p.PollInterval.String(),
		"files":         st.Files,
		"dirs":          st.Dirs,
		"cloud_only":    st.Stubs,
		"downloaded":    st.Hydrated,
		"total_size":    st.TotalSize,
		"local_size":    st.HydratedSize,
		"pending_ops":   int64(len(ops)),
		"conflicts":     int64(len(cs)),
		"syncing":       int64(syncing),
		"errors":        int64(errs),
		"paused":        d.gate.Paused(),
		"quota_full":    d.full != nil && d.full(),
		// Space (PLAN.md §8.8); limits of 0 are off.
		"pinned_size":    u.Pinned,
		"pinned_missing": u.PinnedMissing,
		"max_size":       int64(d.p.Cache.MaxSize),
		"min_free":       int64(d.p.Cache.MinFree),
		"space_warning":  d.keeper.Warning(),
	}, nil
}

// failedCount counts the files whose last transfer failed, forgetting
// failures of files that are gone.
func (d *desktop) failedCount(ctx context.Context) (int, error) {
	n := 0
	for _, id := range d.act.FailedIDs() {
		_, err := d.db.Get(ctx, id)
		switch {
		case errors.Is(err, store.ErrNotFound):
			d.act.Clear(id)
		case err != nil:
			return 0, err
		default:
			n++
		}
	}
	return n, nil
}

// MetaPaused is the meta key that keeps the pause switch across restarts.
const MetaPaused = "paused"

// Pause implements dbusapi.Backend.
func (d *desktop) Pause(ctx context.Context, paused bool) error {
	v := ""
	if paused {
		v = "1"
	}
	if err := d.db.SetMeta(ctx, MetaPaused, v); err != nil {
		return err
	}
	if !d.gate.Set(paused) {
		return nil
	}
	d.log.Info("syncing paused", "paused", paused)
	d.profileChanged()
	if !paused && d.resumed != nil {
		d.resumed()
	}
	if d.svc != nil {
		go d.svc.PauseChanged(paused)
	}
	return nil
}

// Activity implements dbusapi.Backend.
func (d *desktop) Activity(ctx context.Context) ([]activity.Event, error) {
	return d.act.Events(), nil
}
