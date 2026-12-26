// Package service holds what fetchmount does differently for particular cloud
// services, beyond what rclone offers for every backend (PLAN.md §11, M7b):
// change feeds by item ID, conditional uploads, and so on.
//
// Each service is a package of its own (internal/service/onedrive, …) that
// registers itself from an init function, and is linked in by a file of
// its own in internal/service/all. Everything a service can do is an
// optional interface (ChangeFeed, ConditionalPutter, …) that its Service
// value implements or not; callers find out with a type assertion, never
// by checking which service it is. So a new service, or a new capability
// of one, adds files and touches no shared code, and several can be
// written at the same time without conflicts.
//
// The conformance tests every implementation must pass are in
// internal/service/servicetest.
package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/fspath"
	"github.com/rclone/rclone/fs/hash"
)

// Service is one cloud service's extension of an rclone backend. It
// implements any of the optional interfaces below.
type Service interface {
	// Name is the service's registered name, for logs.
	Name() string
}

// Env is what a service is opened with.
type Env struct {
	// Fs is the profile's rclone file system. A service uses its own
	// authenticated HTTP client (see Token) for calls rclone doesn't make,
	// and Fs for everything rclone does.
	Fs fs.Fs
	// Spec is the remote as the profile names it ("dropbox:/Team/Docs"),
	// before the service's options are added. rclone's Fs keeps only a
	// cleaned-up root, and some backends give the root's form a meaning
	// (Dropbox: a leading "/" is the team space's root, not the member's
	// folder). Empty if unknown.
	Spec string
	// Setting returns a profile setting the service registered in Keys
	// (PLAN.md §6), and whether it is set.
	Setting func(key string) (string, bool)
	// Log is the profile's logger.
	Log *slog.Logger
}

// Opener returns the extension for env.Fs, or nil (and no error) if env.Fs
// isn't this service's backend, or is set up in a way the extension
// doesn't support (it is then used as any other rclone backend). It checks the concrete type of env.Fs, so
// a wrapping backend that changes names or content (crypt, chunker, …)
// gets none, and is handled by the generic code.
type Opener func(ctx context.Context, env Env) (Service, error)

// Registration describes a service.
type Registration struct {
	// Name is the service's name, e.g. "onedrive".
	Name string
	// Open opens the extension for a file system.
	Open Opener
	// Keys lists the profile settings the service reads through
	// Env.Setting (e.g. "gdocs_mode"), so they aren't reported as unknown.
	Keys []string
	// Backend is the rclone backend the service extends ("drive"), for
	// Options.
	Backend string
	// Options, if set, returns rclone options for opening a remote of
	// Backend, from the profile's settings: how the service wants rclone
	// to list it (Drive's Google Docs, for instance). They override the
	// remote's config section. An error is a setting with a bad value.
	Options func(setting func(key string) (string, bool)) (map[string]string, error)
	// CheckName, if set, says whether the service allows name for a file
	// or folder (in rclone's names: characters rclone encodes don't
	// count). It returns an error wrapping ErrNameNotAllowed if not. It
	// must not need the network: the mount asks before every create.
	CheckName func(name string) error
}

// ErrNameNotAllowed and ErrPathTooLong are returned for names and paths a
// service won't take (PLAN.md M7b), so they are refused when made, not
// failed on every upload.
var (
	ErrNameNotAllowed = errors.New("the service doesn't allow this name")
	ErrPathTooLong    = errors.New("the path is too long for the service")
)

// CheckName applies service svc's CheckName to name; nil if svc has none.
func CheckName(svc, name string) error {
	mu.Lock()
	r := services[svc]
	mu.Unlock()
	if r.CheckName == nil {
		return nil
	}
	return r.CheckName(name)
}

// HasNameRules reports whether service svc checks names.
func HasNameRules(svc string) bool {
	mu.Lock()
	defer mu.Unlock()
	return services[svc].CheckName != nil
}

// IDOpener is implemented by services that can read a file by its item
// ID (the ID listings give): for duplicates, which a path can't tell
// apart (PLAN.md §6).
type IDOpener interface {
	OpenID(ctx context.Context, id string) (io.ReadCloser, error)
}

// Lister is implemented by services whose listings say more than rclone's
// (Nextcloud's item IDs and folder ETags). It takes the place of rclone's
// listing, so knowing more costs no extra requests.
type Lister interface {
	// List returns the entries of dir ("" is the Fs's root), exactly as
	// rclone lists them: the same entries, with the same names, sizes,
	// times and hashes. It returns fs.ErrorDirNotFound if there is no dir.
	List(ctx context.Context, dir string) ([]Item, error)
}

// Item is an entry of a Lister's listing.
type Item struct {
	Name   string // in rclone's names
	Dir    bool
	Size   int64
	MTime  time.Time
	Hashes map[hash.Type]string // those the listing gave, in rclone's form
	// ID is the item's stable ID (store.Node.RemoteID), "" if unknown.
	ID string
	// ETag, for a folder, changes whenever anything below it does; ""
	// for a file, or if unknown.
	ETag string
	// External: the folder is on storage that can change behind the
	// service's back, without its ETag changing.
	External bool
}

// FolderETagger is implemented by a Lister whose folder ETags can be relied
// on to find changes: any change below a folder, at any depth, gives it a
// new ETag, no sooner than listings show the change; except on external
// storage (Item.External). The watcher then polls by listing only the
// folders whose ETag is new (PLAN.md §8.7).
type FolderETagger interface {
	Lister
	FolderETags() bool
}

// QuotaReporter is implemented by services that can tell a full account
// apart from other failures (PLAN.md M7b): an upload refused for it waits
// for space instead of being retried and given up.
type QuotaReporter interface {
	QuotaFull(err error) bool
}

// WebViewer is implemented by services with a web interface that can show
// an item by its ID (Drive's webViewLink, OneDrive's webUrl): the file
// managers' View Online (#20).
type WebViewer interface {
	// WebURL returns the address of the page that shows item id (an ID
	// listings give, store.Node.RemoteID) in the service's web interface.
	// It may ask the service, so it needs the network.
	WebURL(ctx context.Context, id string) (string, error)
}

// LockedFolders is implemented by services with folders that open only in
// their web interface: they show in a listing, but the service refuses to
// list them for any program (OneDrive's Personal Vault, #158).
type LockedFolders interface {
	// Locked reports whether err, what listing the folder with ID id (as
	// listings give it) failed with, says the folder is such a one. It
	// must be sure: a folder that is locked isn't listed again on its own.
	// It must not need the network.
	Locked(id string, err error) bool
	// LockedURL returns the address of the page to open such a folder
	// from. It may be the one that shows the folder (OneDrive's top), if
	// the folder has no address of its own that works. WebViewer can't be
	// used: the service may refuse the folder's ID there too.
	LockedURL(ctx context.Context) (string, error)
}

// PathLimiter is implemented by services with a limit on path length.
type PathLimiter interface {
	// MaxPath is the longest path allowed below the Fs's root, in UTF-16
	// code units of rclone's names.
	MaxPath() int
}

var (
	mu       sync.Mutex
	services = map[string]Registration{}
)

// Register adds a service. It is called from the service package's init
// function, and panics on a duplicate name.
func Register(r Registration) {
	mu.Lock()
	defer mu.Unlock()
	if _, dup := services[r.Name]; dup {
		panic("service: " + r.Name + " registered twice")
	}
	services[r.Name] = r
}

func registrations() []Registration {
	mu.Lock()
	defer mu.Unlock()
	out := make([]Registration, 0, len(services))
	for _, r := range services {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Open returns the extension for env.Fs, or nil if no service claims it.
// An extension is optional: one that fails to open is logged and left
// out, and the remote works as any other rclone backend. Only more than
// one claiming env.Fs (a programming error) is an error.
func Open(ctx context.Context, env Env) (Service, error) {
	if env.Setting == nil {
		env.Setting = func(string) (string, bool) { return "", false }
	}
	if env.Log == nil {
		env.Log = slog.New(slog.DiscardHandler)
	}
	var found Service
	for _, r := range registrations() {
		s, err := r.Open(ctx, env)
		if err != nil {
			env.Log.Warn("the service's own features are off", "service", r.Name, "err", err)
			continue
		}
		if s == nil {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("service: both %s and %s claim %s", found.Name(), s.Name(), fs.ConfigString(env.Fs))
		}
		found = s
	}
	return found, nil
}

// Configure returns spec with the rclone options the service of its
// backend asks for (Registration.Options), given the profile's settings.
func Configure(spec string, setting func(string) (string, bool)) (string, error) {
	if setting == nil {
		setting = func(string) (string, bool) { return "", false }
	}
	info, _, _, _, err := fs.ParseRemote(spec)
	if err != nil {
		return spec, nil // fs.NewFs reports it
	}
	for _, r := range registrations() {
		if r.Options == nil || r.Backend != info.Name {
			continue
		}
		opts, err := r.Options(setting)
		if err != nil {
			return "", err
		}
		return withOptions(spec, opts)
	}
	return spec, nil
}

// Check reports a service setting with a bad value, whatever the
// remote's backend, so the config is checked when it is loaded.
func Check(setting func(string) (string, bool)) error {
	for _, r := range registrations() {
		if r.Options == nil {
			continue
		}
		if _, err := r.Options(setting); err != nil {
			return err
		}
	}
	return nil
}

// withOptions adds opts to spec's connection string ("name,key=value:path").
func withOptions(spec string, opts map[string]string) (string, error) {
	if len(opts) == 0 {
		return spec, nil
	}
	p, err := fspath.Parse(spec)
	if err != nil {
		return "", err
	}
	keys := make([]string, 0, len(opts))
	for k := range opts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(strings.TrimSuffix(p.ConfigString, ":"))
	for _, k := range keys {
		fmt.Fprintf(&b, ",%s='%s'", k, strings.ReplaceAll(opts[k], "'", "''"))
	}
	b.WriteString(":")
	b.WriteString(p.Path)
	return b.String(), nil
}

// Keys returns every profile setting some service reads.
func Keys() []string {
	var out []string
	for _, r := range registrations() {
		out = append(out, r.Keys...)
	}
	sort.Strings(out)
	return out
}

// Change is one entry of a change feed, in the form common to every
// service. Feeds report what they know; the watcher lists the folders
// concerned again (through rclone) to learn the rest, so a change needs
// no sizes, hashes or versions.
type Change struct {
	// ID is the item's stable ID: the same string rclone's fs.IDer gives
	// for it in listings (store.Node.RemoteID).
	ID string
	// ParentID is the ID of the folder the item is in now, if known.
	// Empty for a deleted item, or one moved out of the drive.
	ParentID string
	// Path, for a feed that can't give an ID (Dropbox reports deletes by
	// path only), is the item's path relative to the profile's remote
	// root, in rclone's names. Set either ID or Path.
	Path string
	// Name is the item's new name, for logs only (it isn't in rclone's
	// encoding).
	Name string
	// Dir is true for a folder.
	Dir bool
	// Deleted is true if the item is gone: deleted, trashed, or no longer
	// visible to this account.
	Deleted bool
}

// ErrExpired is returned by ChangeFeed.Changes for a cursor too old for
// the service to resume from. The watcher then lists everything and
// starts again from a new cursor.
var ErrExpired = errors.New("service: change cursor expired")

// ChangeFeed is a service's own change feed (OneDrive's delta, Drive's
// changes.list, …), read by item ID. Feeds cover a whole drive (or more):
// changes to items outside the profile's tree are reported too, and the
// watcher ignores those it knows nothing about.
type ChangeFeed interface {
	// RootID returns the ID of the profile's remote root folder.
	RootID(ctx context.Context) (string, error)
	// Cursor returns a cursor for the feed's current position: changes
	// made after it was taken are reported by Changes(cursor).
	Cursor(ctx context.Context) (string, error)
	// Changes returns the changes made since cursor, oldest first, and
	// the cursor to resume from. On error the old cursor stays valid. A
	// cursor is opaque text (a feed may keep several tokens in it); it is
	// stored in the profile's database across restarts.
	Changes(ctx context.Context, cursor string) ([]Change, string, error)
}

// Waiter is implemented by feeds that can wait for changes (long polling,
// such as Dropbox's list_folder/longpoll). Without one, the watcher calls
// Changes at the profile's check interval.
type Waiter interface {
	// Wait returns when there may be changes after cursor, or after at
	// most timeout, or when ctx ends.
	Wait(ctx context.Context, cursor string, timeout time.Duration) error
}

// Linker is implemented by services with items that have no content of
// their own to download, such as Google Docs, which exist only in
// Google's web apps (PLAN.md §11.1). Each is shown as a small read-only
// link file, whose content the service generates from the listing.
type Linker interface {
	// Link returns the link file for o, or false if o is an ordinary
	// object.
	Link(ctx context.Context, o fs.Object) (Link, bool)
}

// Link is a link file.
type Link struct {
	// Name is the file's local name ("Plan.gdoc"). It and the object's
	// name may differ only in their ends (rclone lists the Doc as
	// Plan.docx), which renames keep.
	Name string
	// Ext is the end of Name that renames keep (".gdoc").
	Ext string
	// Content is the file's content.
	Content []byte
}

// ErrChanged is returned by ConditionalPutter.PutIf when the remote file
// isn't the version the upload was based on.
var ErrChanged = errors.New("service: the remote file changed")

// ErrNotSupported is returned by an optional operation the service can't
// do in this case; the caller does it the generic way.
var ErrNotSupported = errors.New("service: not supported here")

// ConditionalPutter is implemented by services that can upload on
// condition that the file is still the version the local change was based
// on (OneDrive's If-Match, PLAN.md §9), so a change made on the remote
// between the outbox's check and the upload becomes a conflict. Its
// uploads also resume: a failed one, tried again with the same content,
// carries on where it stopped (PLAN.md M7b).
type ConditionalPutter interface {
	// PutIf uploads u and returns the new object. It returns ErrChanged
	// if u's condition fails, before or during the upload, and
	// ErrNotSupported if it can't upload on condition here (nothing has
	// been written then).
	PutIf(ctx context.Context, u Upload) (fs.Object, error)
}

// Upload is a conditional upload (ConditionalPutter).
type Upload struct {
	Path    string // relative to the Fs's root, in rclone's names
	Content Reader
	Size    int64
	MTime   time.Time
	// Hash is the content's hash, and Base the condition: with Base "",
	// nothing is at Path; else the file there still has content with hash
	// Base. Both are rclone's form of the Fs's hash type (lower-case hex);
	// Hash may be "" if unknown, and then the upload won't resume.
	Hash, Base string
}

// Reader is the content of an upload: an io.Reader that can also start
// again from an offset, so an interrupted upload resumes (PLAN.md M7b).
type Reader interface {
	Read(p []byte) (int, error)
	// Seek, as io.Seeker; only io.SeekStart is used.
	Seek(offset int64, whence int) (int64, error)
}

// ThrottledError is returned when a service asks its clients to slow down
// (HTTP 429 or 503 with Retry-After). It isn't a connectivity problem:
// callers wait and try again, and the remote stays online (PLAN.md M7b).
type ThrottledError struct {
	// RetryAfter is how long the service asked to wait (0 if it didn't say).
	RetryAfter time.Duration
}

func (e *ThrottledError) Error() string {
	if e.RetryAfter > 0 {
		return fmt.Sprintf("the service is throttling requests; retry after %v", e.RetryAfter)
	}
	return "the service is throttling requests"
}
