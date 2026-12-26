package dbusapi

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/godbus/dbus/v5"
)

// ErrNotRunning is returned when no daemon serves the profile.
var ErrNotRunning = errors.New("the profile's daemon is not running")

// NotRunningError is ErrNotRunning for a named profile.
type NotRunningError struct{ Profile string }

func (e *NotRunningError) Error() string {
	return fmt.Sprintf("%v (profile %q)", ErrNotRunning, e.Profile)
}

// Is makes errors.Is(err, ErrNotRunning) true.
func (e *NotRunningError) Is(target error) bool { return target == ErrNotRunning }

// Client calls one profile's daemon.
type Client struct {
	obj     dbus.BusObject
	profile string
}

// NewClient returns a client for profile's daemon on conn.
func NewClient(conn *dbus.Conn, profile string) *Client {
	return &Client{obj: conn.Object(BusName(profile), Path), profile: profile}
}

func (c *Client) call(ctx context.Context, method string, args ...any) *dbus.Call {
	call := c.obj.CallWithContext(ctx, Iface+"."+method, 0, args...)
	call.Err = c.convert(call.Err)
	return call
}

// convert turns a D-Bus error into NotRunningError, or the error's
// message.
func (c *Client) convert(err error) error {
	var de dbus.Error
	if errors.As(err, &de) && de.Name == "org.freedesktop.DBus.Error.ServiceUnknown" {
		return &NotRunningError{Profile: c.profile}
	} else if errors.As(err, &de) && len(de.Body) > 0 {
		return fmt.Errorf("%v", de.Body[0])
	}
	return err
}

// Status returns the status of each path the daemon knows.
func (c *Client) Status(ctx context.Context, paths []string) (map[string]StatusEntry, error) {
	var out map[string]StatusEntry
	err := c.call(ctx, "GetStatus", paths).Store(&out)
	return out, err
}

// Hydrate downloads paths now.
func (c *Client) Hydrate(ctx context.Context, paths []string) error {
	return c.call(ctx, "Hydrate", paths).Err
}

// Pin sets whether paths are pinned: downloaded, and kept on this device.
func (c *Client) Pin(ctx context.Context, paths []string, pinned bool) error {
	return c.call(ctx, "Pin", paths, pinned).Err
}

// WebURL returns the address of the page that shows path in the
// service's web interface.
func (c *Client) WebURL(ctx context.Context, path string) (string, error) {
	var out string
	err := c.call(ctx, "WebURL", path).Store(&out)
	return out, err
}

// Free makes paths cloud-only, returning the bytes freed and the files
// kept.
func (c *Client) Free(ctx context.Context, paths []string, unpin bool) (uint64, []KeptEntry, error) {
	var bytes uint64
	var kept []KeptEntry
	err := c.call(ctx, "Free", paths, unpin).Store(&bytes, &kept)
	return bytes, kept, err
}

// Usage returns the space path takes on this device, and each of its
// direct children (only those with something local, if localOnly).
func (c *Client) Usage(ctx context.Context, path string, localOnly bool) (UsageEntry, []UsageEntry, error) {
	var self UsageEntry
	var children []UsageEntry
	err := c.call(ctx, "GetUsage", path, localOnly).Store(&self, &children)
	return self, children, err
}

// Conflicts lists the unresolved conflicts.
func (c *Client) Conflicts(ctx context.Context) ([]ConflictEntry, error) {
	var out []ConflictEntry
	err := c.call(ctx, "ListConflicts").Store(&out)
	return out, err
}

// Resolve settles the conflict involving path.
func (c *Client) Resolve(ctx context.Context, path, keep string) error {
	return c.call(ctx, "Resolve", path, keep).Err
}

// Refresh lists the remote now and waits for the changes to be applied.
func (c *Client) Refresh(ctx context.Context) error {
	return c.call(ctx, "Refresh").Err
}

// Info describes the profile.
func (c *Client) Info(ctx context.Context) (map[string]any, error) {
	var raw map[string]dbus.Variant
	if err := c.call(ctx, "GetProfileInfo").Store(&raw); err != nil {
		return nil, err
	}
	out := make(map[string]any, len(raw))
	for k, v := range raw {
		out[k] = v.Value()
	}
	return out, nil
}

// Version returns the version and commit the running daemon was built
// as. A daemon from before GetVersion existed answers with neither, and
// no error: all that is known is that it is older.
func (c *Client) Version(ctx context.Context) (ver, commit string, err error) {
	call := c.obj.CallWithContext(ctx, Iface+".GetVersion", 0)
	var de dbus.Error
	if errors.As(call.Err, &de) && de.Name == "org.freedesktop.DBus.Error.UnknownMethod" {
		return "", "", nil
	}
	if err := c.convert(call.Err); err != nil {
		return "", "", err
	}
	err = call.Store(&ver, &commit)
	return ver, commit, err
}

// Running returns the profiles whose daemons are on the bus, sorted.
func Running(ctx context.Context, conn *dbus.Conn) ([]string, error) {
	var names []string
	if err := conn.BusObject().CallWithContext(ctx, "org.freedesktop.DBus.ListNames", 0).Store(&names); err != nil {
		return nil, err
	}
	var out []string
	for _, n := range names {
		if p, ok := ProfileOf(n); ok {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out, nil
}

// Pause pauses (or resumes) syncing.
func (c *Client) Pause(ctx context.Context, paused bool) error {
	return c.call(ctx, "Pause", paused).Err
}

// ResetFolderIcon sets the folder's icon again, over one the user set.
func (c *Client) ResetFolderIcon(ctx context.Context) error {
	return c.call(ctx, "ResetFolderIcon").Err
}

// FolderMetadataChanged makes file managers read the folder's GVfs
// metadata again.
func (c *Client) FolderMetadataChanged(ctx context.Context) error {
	return c.call(ctx, "FolderMetadataChanged").Err
}

// Activity returns the recent events, newest first.
func (c *Client) Activity(ctx context.Context) ([]ActivityEntry, error) {
	var out []ActivityEntry
	err := c.call(ctx, "GetActivity").Store(&out)
	return out, err
}

// DefaultTimeout is a sensible bound for a CLI call that may download or
// list a lot.
const DefaultTimeout = 10 * time.Minute
