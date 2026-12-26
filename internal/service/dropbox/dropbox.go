// Package dropbox is the service extension for Dropbox (package service,
// PLAN.md M7b): the change feed is files/list_folder/continue with a
// recursive cursor on the profile's root, and files/list_folder/longpoll
// waits for changes (service.Waiter).
//
// Dropbox reports files and folders with their item ID, so a move or
// rename made in the cloud moves the local node. Entries carry paths, not
// parent IDs: the parent's ID is found from its path, among the folders
// the same read reported or else by asking for the folder's metadata.
// Deletes have only a path (DeletedMetadata has no ID), so they are
// reported by path, as rclone's own notifications report them.
package dropbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/backend/dropbox"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configstruct"
	"github.com/rclone/rclone/fs/fshttp"
	"github.com/rclone/rclone/fs/fspath"
	"github.com/rclone/rclone/lib/encoder"

	"github.com/PaulTrampert/fetchmount/internal/service"
	"github.com/PaulTrampert/fetchmount/internal/service/rcauth"
)

// Name is the service's name, and rclone's backend's.
const Name = "dropbox"

func init() {
	service.Register(service.Registration{Name: Name, Open: open})
}

// Dropbox's API endpoints.
const (
	apiURL    = "https://api.dropboxapi.com/2"
	notifyURL = "https://notify.dropboxapi.com/2"
)

// TopID is the ID the feed gives the top of the Dropbox (the profile
// "dropbox:"), which has no item ID of its own. Nothing else has it:
// Dropbox's IDs start with "id:".
const TopID = "root"

func open(ctx context.Context, env service.Env) (service.Service, error) {
	if _, ok := env.Fs.(*dropbox.Fs); !ok {
		return nil, nil
	}
	m, err := rcauth.Config(env.Fs, Name)
	if err != nil {
		return nil, err
	}
	var opt dropbox.Options
	if err := configstruct.Set(m, &opt); err != nil {
		return nil, err
	}
	switch {
	case opt.SharedFiles || opt.SharedFolders:
		// Views that aren't a folder tree.
		return nil, nil
	case opt.Impersonate != "" || opt.ImpersonateAdmin != "":
		env.Log.Info("no change feed by item ID when impersonating a team member; using rclone's notifications")
		return nil, nil
	}
	client, src, err := rcauth.Client(ctx, env.Fs, Name)
	if err != nil {
		return nil, err
	}
	s := &Service{
		client: client, invalidate: src.Invalidate, api: apiURL,
		pollClient: fshttp.NewClient(ctx), notify: notifyURL,
		root: rootPath(opt.Enc, env.Fs.Root()), enc: opt.Enc,
		maxWait: time.Duration(fs.GetConfig(ctx).Timeout),
	}
	if opt.RootNsid != "" {
		s.ns = opt.RootNsid
		return s, nil
	}
	// rclone reads a root that starts with "/" from the account's root
	// namespace (a team space's root), and any other from the member's
	// home: the Fs keeps the root without the slash, so the profile's
	// spec says which. Accounts without a team space have one namespace,
	// and the slash makes no difference.
	slash, known := leadingSlash(env.Spec, env.Fs.Name())
	if known && !slash {
		return s, nil
	}
	ns, err := s.namespaces(ctx)
	if err != nil {
		return nil, fmt.Errorf("dropbox: the account's namespaces: %w", err)
	}
	switch {
	case ns.Root == ns.Home:
	case known:
		s.ns = ns.Root
	default:
		// Opened through another remote (an alias): which namespace
		// rclone uses isn't known.
		env.Log.Info("no change feed by item ID for a team space opened through another remote; using rclone's notifications")
		return nil, nil
	}
	return s, nil
}

// rootPath is the profile's root in Dropbox's names: "" for the top, else
// "/a/b".
func rootPath(enc encoder.MultiEncoder, root string) string {
	root = strings.Trim(root, "/")
	if root == "" {
		return ""
	}
	return enc.FromStandardPath("/" + root)
}

// leadingSlash reports whether spec's path starts with "/", and whether
// spec is the remote fsName was opened from (rclone adds "{…}" to the
// name of a remote opened with overrides).
func leadingSlash(spec, fsName string) (slash, known bool) {
	if spec == "" {
		return false, false
	}
	p, err := fspath.Parse(spec)
	if err != nil {
		return false, false
	}
	if i := strings.IndexByte(fsName, '{'); i >= 0 {
		fsName = fsName[:i]
	}
	if p.Name != fsName {
		return false, false
	}
	return strings.HasPrefix(p.Path, "/"), true
}

// Service is the Dropbox extension.
type Service struct {
	client     *http.Client // with rclone's token
	invalidate func()       // the token was refused
	api        string
	pollClient *http.Client // without a token: longpoll refuses one
	notify     string
	ns         string // the namespace paths are read from ("": the member's home)
	root       string // the profile's root, in Dropbox's names ("" or "/a/b")
	enc        encoder.MultiEncoder
	maxWait    time.Duration // rclone's --timeout, which bounds a reply's wait (0: none)

	mu        sync.Mutex
	rootID    string
	rootLower string // the root's path_lower
}

var (
	_ service.Service    = (*Service)(nil)
	_ service.ChangeFeed = (*Service)(nil)
	_ service.Waiter     = (*Service)(nil)
)

// Name implements service.Service.
func (s *Service) Name() string { return Name }

// apiError is the body of a Dropbox error response (409 and others).
type apiError struct {
	Summary string `json:"error_summary"`
	Error   struct {
		Tag string `json:".tag"`
	} `json:"error"`
}

// statusError is a Dropbox error response.
type statusError struct {
	status  int
	text    string
	summary string
}

func (e *statusError) Error() string { return fmt.Sprintf("dropbox: %s: %s", e.text, e.summary) }

// HTTPStatus returns the reply's status, which remote.IsRefusal reads.
func (e *statusError) HTTPStatus() int { return e.status }

// notFound reports whether err is a path/not_found lookup error.
func notFound(err error) bool {
	var se *statusError
	return errors.As(err, &se) && se.status == http.StatusConflict && strings.HasPrefix(se.summary, "path/not_found")
}

// call posts arg (JSON) to endpoint (below base) and reads the reply into
// out. With auth, the request carries rclone's token and the namespace.
func (s *Service) call(ctx context.Context, auth bool, endpoint string, arg, out any) error {
	return s.post(ctx, auth, s.ns, endpoint, arg, out)
}

// callIn is call with rclone's token, with paths read from the namespace
// ns instead of the profile's.
func (s *Service) callIn(ctx context.Context, ns, endpoint string, arg, out any) error {
	return s.post(ctx, true, ns, endpoint, arg, out)
}

func (s *Service) post(ctx context.Context, auth bool, ns, endpoint string, arg, out any) error {
	data, err := json.Marshal(arg)
	if err != nil {
		return err
	}
	base, client := s.api, s.client
	if !auth {
		base, client = s.notify, s.pollClient
	}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+endpoint, bytes.NewReader(data))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		if auth && ns != "" {
			req.Header.Set("Dropbox-API-Path-Root", `{".tag": "namespace_id", "namespace_id": "`+ns+`"}`)
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		err = decode(resp, out)
		if auth && resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			s.invalidate()
			continue
		}
		return err
	}
}

func decode(resp *http.Response, out any) error {
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		err := json.NewDecoder(resp.Body).Decode(out)
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var ae apiError
	_ = json.Unmarshal(body, &ae)
	switch {
	case resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode == http.StatusServiceUnavailable:
		return &service.ThrottledError{RetryAfter: retryAfter(resp.Header.Get("Retry-After"))}
	case resp.StatusCode == http.StatusConflict && ae.Error.Tag == "reset":
		// The cursor can't be resumed from.
		return fmt.Errorf("%w: %s", service.ErrExpired, ae.Summary)
	}
	summary := ae.Summary
	if summary == "" {
		summary = strings.TrimSpace(string(body))
	}
	return &statusError{status: resp.StatusCode, text: resp.Status, summary: summary}
}

// retryAfter parses a Retry-After header (seconds).
func retryAfter(v string) time.Duration {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		return 0
	}
	return time.Duration(n) * time.Second
}

// namespaces is an account's root_info.
type namespaces struct {
	Root string `json:"root_namespace_id"` // the team space's root, if there is one
	Home string `json:"home_namespace_id"` // the member's own folder
	// HomePath is Home's path in Root ("/Sarah"), if they differ.
	HomePath string `json:"home_path"`
}

// namespaces returns the account's namespaces.
func (s *Service) namespaces(ctx context.Context) (*namespaces, error) {
	var acc struct {
		RootInfo namespaces `json:"root_info"`
	}
	if err := s.call(ctx, true, "/users/get_current_account", nil, &acc); err != nil {
		return nil, err
	}
	if acc.RootInfo.Root == "" {
		return nil, errors.New("dropbox: the account has no root namespace")
	}
	return &acc.RootInfo, nil
}

// metadata is a file's, folder's or deleted item's metadata.
type metadata struct {
	Tag         string `json:".tag"` // file, folder or deleted
	Name        string `json:"name"`
	ID          string `json:"id"`
	PathLower   string `json:"path_lower"`
	PathDisplay string `json:"path_display"`
}

func (s *Service) getMetadata(ctx context.Context, p string) (*metadata, error) {
	var md metadata
	if err := s.call(ctx, true, "/files/get_metadata", map[string]any{"path": p}, &md); err != nil {
		return nil, err
	}
	return &md, nil
}

// RootID implements service.ChangeFeed.
func (s *Service) RootID(ctx context.Context) (string, error) {
	id, _, err := s.rootInfo(ctx)
	return id, err
}

// rootInfo returns the root's ID and path_lower.
func (s *Service) rootInfo(ctx context.Context) (id, lower string, err error) {
	s.mu.Lock()
	id, lower = s.rootID, s.rootLower
	s.mu.Unlock()
	if id != "" {
		return id, lower, nil
	}
	if s.root == "" {
		id = TopID
	} else {
		md, err := s.getMetadata(ctx, s.root)
		if err != nil {
			return "", "", fmt.Errorf("dropbox: the profile's root folder: %w", err)
		}
		if md.Tag != "folder" || md.ID == "" {
			return "", "", fmt.Errorf("dropbox: the profile's root %s isn't a folder", s.root)
		}
		id, lower = md.ID, md.PathLower
	}
	s.mu.Lock()
	s.rootID, s.rootLower = id, lower
	s.mu.Unlock()
	return id, lower, nil
}

// Cursor implements service.ChangeFeed: the cursor is a recursive
// list_folder cursor on the profile's root.
func (s *Service) Cursor(ctx context.Context) (string, error) {
	var r struct {
		Cursor string `json:"cursor"`
	}
	arg := map[string]any{"path": s.root, "recursive": true, "include_mounted_folders": true}
	if err := s.call(ctx, true, "/files/list_folder/get_latest_cursor", arg, &r); err != nil {
		return "", err
	}
	if r.Cursor == "" {
		return "", errors.New("dropbox: no cursor for the latest position")
	}
	return r.Cursor, nil
}

type listResult struct {
	Entries []metadata `json:"entries"`
	Cursor  string     `json:"cursor"`
	HasMore bool       `json:"has_more"`
}

// Changes implements service.ChangeFeed.
func (s *Service) Changes(ctx context.Context, cursor string) ([]service.Change, string, error) {
	if cursor == "" {
		return nil, "", service.ErrExpired
	}
	rootID, rootLower, err := s.rootInfo(ctx)
	if err != nil {
		return nil, "", err
	}
	var entries []metadata
	next := cursor
	for {
		var r listResult
		if err := s.call(ctx, true, "/files/list_folder/continue", map[string]any{"cursor": next}, &r); err != nil {
			return nil, "", err
		}
		entries = append(entries, r.Entries...)
		if r.Cursor == "" {
			return nil, "", errors.New("dropbox: list_folder/continue gave no cursor")
		}
		next = r.Cursor
		if !r.HasMore {
			break
		}
	}

	// The folders this read reported, by path_lower, with the root: most
	// parents are among them, so few need a call of their own.
	folders := map[string]string{rootLower: rootID}
	for _, e := range entries {
		switch e.Tag {
		case "folder":
			folders[e.PathLower] = e.ID
		case "deleted":
			delete(folders, e.PathLower)
		}
	}
	out := make([]service.Change, 0, len(entries))
	for _, e := range entries {
		if e.PathLower == rootLower {
			continue // the root itself: a full listing finds out what happened to it
		}
		switch e.Tag {
		case "deleted":
			rel, ok := s.relative(e.PathDisplay)
			if !ok {
				continue
			}
			out = append(out, service.Change{Path: rel, Name: e.Name, Deleted: true})
		case "file", "folder":
			if e.ID == "" {
				continue
			}
			parent, err := s.parentID(ctx, e.PathLower, folders)
			if err != nil {
				return nil, "", err
			}
			out = append(out, service.Change{ID: e.ID, ParentID: parent, Name: e.Name, Dir: e.Tag == "folder"})
		}
	}
	return out, next, nil
}

// parentID returns the ID of the folder that the item at path_lower p is
// in, from folders (which it adds to) or Dropbox. It is "" if the folder
// is gone by now: a later entry reports where it went.
func (s *Service) parentID(ctx context.Context, p string, folders map[string]string) (string, error) {
	dir := path.Dir(p)
	if dir == "/" || dir == "." {
		dir = ""
	}
	if id, ok := folders[dir]; ok {
		return id, nil
	}
	md, err := s.getMetadata(ctx, dir)
	if notFound(err) {
		folders[dir] = ""
		return "", nil
	}
	if err != nil {
		return "", err
	}
	id := ""
	if md.Tag == "folder" {
		id = md.ID
	}
	folders[dir] = id
	return id, nil
}

// relative returns the path p (Dropbox's path_display) relative to the
// profile's root, in rclone's names, and whether it is below the root.
// Dropbox only promises the last element of path_display its right case,
// so the root's elements are dropped by count, not compared.
func (s *Service) relative(p string) (string, bool) {
	elems := strings.Split(strings.Trim(p, "/"), "/")
	depth := 0
	if s.root != "" {
		depth = strings.Count(s.root, "/")
	}
	if len(elems) <= depth || (len(elems) == 1 && elems[0] == "") {
		return "", false
	}
	rel := strings.Join(elems[depth:], "/")
	return strings.TrimPrefix(s.enc.ToStandardPath("/"+rel), "/"), true
}

// Longpoll's limits on its timeout, and the jitter Dropbox adds to it.
const (
	minWait = 30 * time.Second
	maxWait = 480 * time.Second
	jitter  = 90 * time.Second
)

// Wait implements service.Waiter with list_folder/longpoll.
func (s *Service) Wait(ctx context.Context, cursor string, timeout time.Duration) error {
	// The reply may come up to 90 s after the timeout, and rclone's HTTP
	// transport gives up on a reply after --timeout.
	if s.maxWait > 0 && timeout > s.maxWait-jitter {
		timeout = s.maxWait - jitter
	}
	timeout = min(max(timeout, minWait), maxWait)
	var r struct {
		Changes bool `json:"changes"`
		Backoff int  `json:"backoff"`
	}
	arg := map[string]any{"cursor": cursor, "timeout": int(timeout / time.Second)}
	if err := s.call(ctx, false, "/files/list_folder/longpoll", arg, &r); err != nil {
		return err
	}
	if r.Backoff > 0 {
		// Dropbox asks not to poll again for this long.
		t := time.NewTimer(time.Duration(r.Backoff) * time.Second)
		defer t.Stop()
		select {
		case <-t.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}
