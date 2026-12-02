package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/godbus/dbus/v5"

	"github.com/PaulTrampert/cloud-fs/internal/config"
	"github.com/PaulTrampert/cloud-fs/internal/conn"
	"github.com/PaulTrampert/cloud-fs/internal/dbusapi"
	"github.com/PaulTrampert/cloud-fs/internal/hydrate"
	"github.com/PaulTrampert/cloud-fs/internal/node"
	"github.com/PaulTrampert/cloud-fs/internal/notify"
	"github.com/PaulTrampert/cloud-fs/internal/status"
	"github.com/PaulTrampert/cloud-fs/internal/store"
	"github.com/PaulTrampert/cloud-fs/internal/watch"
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

	bus *dbus.Conn
	svc *dbusapi.Service
	n   *notify.Notifier
}

// SessionBus connects to the session bus (a variable for tests).
var SessionBus = func() (*dbus.Conn, error) { return dbus.ConnectSessionBus() }

func newDesktop(ctx context.Context, p *config.Profile, log *slog.Logger, db *store.DB, nodes *node.Manager,
	h *hydrate.Hydrator, watcher *watch.Watcher, mon *conn.Monitor) *desktop {
	d := &desktop{p: p, log: log, db: db, nodes: nodes, h: h, watcher: watcher, mon: mon}
	bus, err := SessionBus()
	if err != nil {
		log.Warn("no session bus: no D-Bus API or desktop notifications", "err", err)
		return d
	}
	d.bus = bus
	if d.svc, err = dbusapi.Serve(bus, p.Name, p.Local, d); err != nil {
		log.Warn("D-Bus API not available", "err", err)
	}
	d.n, err = notify.New(notify.Options{Conn: bus, Log: log, Profile: p.Name, Root: p.Local,
		Resolve: func(id int64, keep string) error { return nodes.Resolve(context.Background(), id, keep) }})
	if err != nil {
		log.Warn("desktop notifications not available", "err", err)
	}
	return d
}

func (d *desktop) close() {
	if d.bus != nil {
		d.bus.Close()
	}
}

// changed is the node manager's OnChange (called with its lock held).
func (d *desktop) changed(c node.Change) {
	if d.svc != nil {
		d.svc.StatusChanged(c.Path)
	}
}

// conflict is the node manager's OnConflict (called with its lock held).
func (d *desktop) conflict(c *store.Conflict) {
	if d.n != nil {
		d.n.Conflict(c)
	}
	if d.svc != nil {
		go d.svc.ConflictDetected(c)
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
	if d.svc != nil {
		go d.svc.ConnectivityChanged(s.String())
	}
}

// Status implements dbusapi.Backend.
func (d *desktop) Status(ctx context.Context, rel string) (string, bool, error) {
	n, err := d.db.LookupPath(ctx, rel)
	if err != nil {
		return "", false, err
	}
	in := false
	if !n.IsDir() {
		if in, err = d.db.InConflict(ctx, n.ID); err != nil {
			return "", false, err
		}
	}
	return status.Of(n, in), in, nil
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

// Refresh implements dbusapi.Backend.
func (d *desktop) Refresh(ctx context.Context) error { return d.watcher.Refresh(ctx) }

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
	watching := "poll"
	if d.watcher.Notifying() {
		watching = "notify"
	}
	return map[string]any{
		"name":          d.p.Name,
		"local":         d.p.Local,
		"remote":        d.p.Remote,
		"connectivity":  d.mon.State().String(),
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
	}, nil
}
