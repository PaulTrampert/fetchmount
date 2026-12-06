// Package pcloud is the service extension for pCloud (package service,
// PLAN.md M7b): the change feed is pCloud's /diff, read by item ID.
package pcloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/backend/pcloud"
	"github.com/rclone/rclone/fs/config/configstruct"

	"github.com/PaulTrampert/fetchmount/internal/service"
	"github.com/PaulTrampert/fetchmount/internal/service/rcauth"
)

// Name is the service's name, and rclone's backend's.
const Name = "pcloud"

func init() {
	service.Register(service.Registration{Name: Name, Open: open})
}

// defaultHostname is rclone's default API host (the US region).
const defaultHostname = "api.pcloud.com"

// leafFinder finds a folder's child folder by name (rclone's pcloud.Fs
// does, in rclone's names), so the profile's root is found as rclone
// finds it.
type leafFinder interface {
	FindLeaf(ctx context.Context, pathID, leaf string) (string, bool, error)
}

func open(ctx context.Context, env service.Env) (service.Service, error) {
	f, ok := env.Fs.(*pcloud.Fs)
	if !ok {
		return nil, nil
	}
	m, err := rcauth.Config(env.Fs, Name)
	if err != nil {
		return nil, err
	}
	var opt pcloud.Options
	if err := configstruct.Set(m, &opt); err != nil {
		return nil, err
	}
	host := opt.Hostname
	if host == "" {
		host = defaultHostname
	}
	client, src, err := rcauth.Client(ctx, env.Fs, Name)
	if err != nil {
		return nil, err
	}
	rootFolder := opt.RootFolderID
	if rootFolder == "" {
		rootFolder = "d0"
	}
	return &Service{
		client: client, invalidate: src.Invalidate, api: "https://" + host,
		finder: f, root: env.Fs.Root(), rootFolder: rootFolder, now: time.Now,
	}, nil
}

// Service is the pCloud extension.
type Service struct {
	client     *http.Client
	invalidate func() // the token was refused
	api        string // "https://" and the API's host (it depends on the region)
	finder     leafFinder
	root       string // the profile's root below rootFolder, in rclone's names
	rootFolder string // rclone's root_folder_id ("d0", the account's root, by default)
	now        func() time.Time

	mu     sync.Mutex
	rootID string
}

var (
	_ service.Service    = (*Service)(nil)
	_ service.ChangeFeed = (*Service)(nil)
)

// Name implements service.Service.
func (s *Service) Name() string { return Name }

// RootID implements service.ChangeFeed. IDs are rclone's: "d" and the
// folder ID for a folder, "f" and the file ID for a file.
func (s *Service) RootID(ctx context.Context) (string, error) {
	s.mu.Lock()
	id := s.rootID
	s.mu.Unlock()
	if id != "" {
		return id, nil
	}
	id = s.rootFolder
	if p := strings.Trim(s.root, "/"); p != "" {
		for _, leaf := range strings.Split(p, "/") {
			next, found, err := s.finder.FindLeaf(ctx, id, leaf)
			if err != nil {
				return "", fmt.Errorf("pcloud: the profile's root folder: %w", err)
			}
			if !found {
				return "", fmt.Errorf("pcloud: the profile's root folder: %q not found", leaf)
			}
			id = next
		}
	}
	if id == "" {
		return "", errors.New("pcloud: the root folder has no ID")
	}
	s.mu.Lock()
	s.rootID = id
	s.mu.Unlock()
	return id, nil
}

// pCloud answers every call with HTTP 200 and a result code; 0 is
// success (https://docs.pcloud.com/errors/).
const (
	resultLoginRequired = 1000
	resultLoginFailed   = 2000
	resultBadToken      = 2094 // "Invalid 'access_token' provided."
)

// apiError is a pCloud error result.
type apiError struct {
	Result int
	Text   string
}

func (e *apiError) Error() string { return fmt.Sprintf("pcloud: %s (%d)", e.Text, e.Result) }

// refused reports whether err means the access token wasn't taken.
func refused(status int, err error) bool {
	if status == http.StatusUnauthorized {
		return true
	}
	var ae *apiError
	if !errors.As(err, &ae) {
		return false
	}
	switch ae.Result {
	case resultLoginRequired, resultLoginFailed, resultBadToken:
		return true
	}
	return false
}

// get calls method with q and reads the reply into out.
func (s *Service) get(ctx context.Context, method string, q url.Values, out any) error {
	u := s.api + "/" + method
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return err
		}
		resp, err := s.client.Do(req)
		if err != nil {
			return err
		}
		err = decode(resp, out)
		if attempt == 0 && refused(resp.StatusCode, err) {
			s.invalidate()
			continue
		}
		return err
	}
}

// envelope is the part every reply has: the result code, and the error
// text if it isn't 0.
type envelope struct {
	Result int    `json:"result"`
	Error  string `json:"error"`
}

func decode(resp *http.Response, out any) error {
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		return &service.ThrottledError{RetryAfter: retryAfter(resp.Header.Get("Retry-After"))}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var e envelope
		if json.Unmarshal(body, &e) == nil && e.Result != 0 {
			return &apiError{Result: e.Result, Text: e.Error}
		}
		return fmt.Errorf("pcloud: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var e envelope
	if err := json.Unmarshal(body, &e); err != nil {
		return fmt.Errorf("pcloud: %w", err)
	}
	switch {
	case e.Result == 0:
	case e.Result/1000 == 4:
		// 4xxx: too many requests (pCloud's own rate limiting).
		return &service.ThrottledError{}
	default:
		return &apiError{Result: e.Result, Text: e.Error}
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("pcloud: %w", err)
	}
	return nil
}

func retryAfter(v string) time.Duration {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		return 0
	}
	return time.Duration(n) * time.Second
}

// The cursor is the diff ID to read from and when the feed was last read
// up to the present, "<diffid>.<unix seconds>". pCloud may compact diffs
// older than six months, dropping deletes among other events, so a client
// that hasn't read the feed for that long must list everything again
// (https://docs.pcloud.com/methods/general/diff.html). The time is
// renewed at most once a day, so a quiet feed doesn't store a new cursor
// on every check.
const (
	maxAge     = 180 * 24 * time.Hour
	renewEvery = 24 * time.Hour
)

// diffPageSize is how many events one call asks for (a variable for tests).
var diffPageSize = 1000

func makeCursor(diffID int64, t time.Time) string {
	return strconv.FormatInt(diffID, 10) + "." + strconv.FormatInt(t.Unix(), 10)
}

func parseCursor(c string) (int64, time.Time, error) {
	d, ts, ok := strings.Cut(c, ".")
	id, err1 := strconv.ParseInt(d, 10, 64)
	sec, err2 := strconv.ParseInt(ts, 10, 64)
	if !ok || err1 != nil || err2 != nil || id < 0 {
		return 0, time.Time{}, fmt.Errorf("%w: unreadable cursor %q", service.ErrExpired, c)
	}
	return id, time.Unix(sec, 0), nil
}

// diffReply is /diff's reply.
type diffReply struct {
	DiffID  int64   `json:"diffid"`
	Entries []event `json:"entries"`
}

// event is one entry of /diff (https://docs.pcloud.com/structures/event.html).
type event struct {
	DiffID   int64     `json:"diffid"`
	Event    string    `json:"event"`
	Metadata *metadata `json:"metadata"`
	Share    *struct {
		FolderID int64 `json:"folderid"`
	} `json:"share"`
}

// metadata is a file's or folder's metadata, as far as the feed needs it.
type metadata struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	IsFolder       bool   `json:"isfolder"`
	FolderID       *int64 `json:"folderid"`
	FileID         *int64 `json:"fileid"`
	ParentFolderID *int64 `json:"parentfolderid"`
	// DeletedFileID is the file this one replaced in one step (an upload
	// over an existing file can be done so).
	DeletedFileID *int64 `json:"deletedfileid"`
}

// Cursor implements service.ChangeFeed: "last=0" returns no events, only
// the latest diff ID.
func (s *Service) Cursor(ctx context.Context) (string, error) {
	var d diffReply
	if err := s.get(ctx, "diff", url.Values{"last": {"0"}}, &d); err != nil {
		return "", err
	}
	return makeCursor(d.DiffID, s.now()), nil
}

// Changes implements service.ChangeFeed. The feed covers the whole
// account, like rclone's ChangeNotify for pCloud reads it.
func (s *Service) Changes(ctx context.Context, cursor string) ([]service.Change, string, error) {
	if cursor == "" {
		return nil, "", service.ErrExpired
	}
	from, at, err := parseCursor(cursor)
	if err != nil {
		return nil, "", err
	}
	now := s.now()
	if now.Sub(at) > maxAge {
		return nil, "", fmt.Errorf("%w: last read %s", service.ErrExpired, at.Format(time.DateOnly))
	}
	var out []service.Change
	pos := from
	for {
		var d diffReply
		q := url.Values{"diffid": {strconv.FormatInt(pos, 10)}, "limit": {strconv.Itoa(diffPageSize)}}
		if err := s.get(ctx, "diff", q, &d); err != nil {
			return nil, "", err
		}
		next := pos
		for _, e := range d.Entries {
			if e.Event == "reset" {
				// The client is told to start again from an empty tree.
				return nil, "", fmt.Errorf("%w: the service reset its diff", service.ErrExpired)
			}
			out = append(out, changes(e)...)
			next = max(next, e.DiffID)
		}
		if len(d.Entries) == 0 {
			// Diff IDs may have gaps; the reply's is the latest.
			next = max(next, d.DiffID)
		}
		more := len(d.Entries) >= diffPageSize && next > pos
		pos = next
		if !more {
			break
		}
	}
	if pos == from && now.Sub(at) < renewEvery {
		return out, cursor, nil
	}
	return out, makeCursor(pos, now), nil
}

// changes turns an event into changes. pCloud has no move event: a move
// or rename is modifyfile or modifyfolder, with the new parent and name.
// Events for shares, the account and unknown kinds don't concern the tree
// (an accepted share comes with createfolder events of its own).
func changes(e event) []service.Change {
	switch e.Event {
	case "removedsharein":
		// An incoming share is gone, and with it the folder.
		if e.Share == nil || e.Share.FolderID == 0 {
			return nil
		}
		return []service.Change{{ID: folderID(e.Share.FolderID), Dir: true, Deleted: true}}
	case "createfile", "modifyfile", "deletefile", "createfolder", "modifyfolder", "deletefolder":
	default:
		return nil
	}
	m := e.Metadata
	if m == nil {
		return nil
	}
	c := service.Change{ID: itemID(m), Name: m.Name, Dir: m.IsFolder, Deleted: strings.HasPrefix(e.Event, "delete")}
	if c.ID == "" {
		return nil
	}
	if !c.Deleted && m.ParentFolderID != nil {
		c.ParentID = folderID(*m.ParentFolderID)
	}
	var out []service.Change
	if m.DeletedFileID != nil && *m.DeletedFileID != 0 {
		out = append(out, service.Change{ID: fileID(*m.DeletedFileID), Deleted: true})
	}
	return append(out, c)
}

// itemID is the ID rclone gives the item in listings: the metadata's own
// "id", which is already in that form, or one made from the numeric ID.
func itemID(m *metadata) string {
	switch {
	case m.ID != "":
		return m.ID
	case m.IsFolder && m.FolderID != nil:
		return folderID(*m.FolderID)
	case !m.IsFolder && m.FileID != nil:
		return fileID(*m.FileID)
	}
	return ""
}

func folderID(n int64) string { return "d" + strconv.FormatInt(n, 10) }
func fileID(n int64) string   { return "f" + strconv.FormatInt(n, 10) }
