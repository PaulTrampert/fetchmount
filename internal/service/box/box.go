// Package box is the service extension for Box (package service, PLAN.md
// M7b): the change feed is Box's user event stream (GET /events), read by
// item ID.
package box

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

	"github.com/rclone/rclone/backend/box"
	"github.com/rclone/rclone/backend/box/api"
	"github.com/rclone/rclone/fs/config/configstruct"

	"github.com/PaulTrampert/fetchmount/internal/service"
	"github.com/PaulTrampert/fetchmount/internal/service/rcauth"
)

// Name is the service's name, and rclone's backend's.
const Name = "box"

func init() {
	service.Register(service.Registration{Name: Name, Open: open})
}

// apiURL is Box's API, as rclone uses it.
const apiURL = "https://api.box.com/2.0"

// pageSize is the most events Box returns at once.
const pageSize = 500

// leafFinder finds a folder's child by name (rclone's box.Fs does, in
// rclone's names), so the profile's root is found as rclone finds it.
type leafFinder interface {
	FindLeaf(ctx context.Context, pathID, leaf string) (string, bool, error)
}

func open(ctx context.Context, env service.Env) (service.Service, error) {
	f, ok := env.Fs.(*box.Fs)
	if !ok {
		return nil, nil
	}
	m, err := rcauth.Config(env.Fs, Name)
	if err != nil {
		return nil, err
	}
	var opt box.Options
	if err := configstruct.Set(m, &opt); err != nil {
		return nil, err
	}
	if opt.AccessToken != "" {
		// A developer token is fixed in the config and never renewed: it
		// lasts an hour, so it is only good for trying rclone out.
		env.Log.Info("no change feed by item ID with a fixed access token; using rclone's notifications")
		return nil, nil
	}
	// OAuth and JWT (box_config_file) sign-ins both keep the token in the
	// remote's config section, which is what rcauth reads.
	client, src, err := rcauth.Client(ctx, env.Fs, Name)
	if err != nil {
		return nil, err
	}
	root := opt.RootFolderID
	if root == "" {
		root = "0"
	}
	return &Service{
		client: client, invalidate: src.Invalidate, api: apiURL, finder: f,
		root: env.Fs.Root(), rootFolder: root, asUser: opt.Impersonate,
	}, nil
}

// Service is the Box extension.
type Service struct {
	client     *http.Client
	invalidate func() // the token was refused
	api        string
	finder     leafFinder
	root       string // the profile's root below rootFolder, in rclone's names
	rootFolder string // rclone's root_folder_id ("0" is All Files)
	asUser     string // rclone's impersonate: the user a service account acts as

	mu     sync.Mutex
	rootID string
}

var (
	_ service.Service    = (*Service)(nil)
	_ service.ChangeFeed = (*Service)(nil)
)

// Name implements service.Service.
func (s *Service) Name() string { return Name }

// statusError is a Box error response.
type statusError struct {
	status  int
	text    string
	code    string
	message string
}

func (e *statusError) Error() string {
	return fmt.Sprintf("box: %s: %s %s", e.text, e.code, e.message)
}

// HTTPStatus returns the reply's status, which remote.IsRefusal reads.
func (e *statusError) HTTPStatus() int { return e.status }

// get fetches path (below the API's URL) with query q into out.
func (s *Service) get(ctx context.Context, path string, q url.Values, out any) error {
	u := s.api + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return err
		}
		if s.asUser != "" {
			// As rclone sends it, so the feed is the impersonated user's.
			req.Header.Set("as-user", s.asUser)
		}
		resp, err := s.client.Do(req)
		if err != nil {
			return err
		}
		err = decode(resp, out)
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			s.invalidate()
			continue
		}
		return err
	}
}

func decode(resp *http.Response, out any) error {
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var be api.Error
	_ = json.Unmarshal(body, &be)
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return &service.ThrottledError{RetryAfter: retryAfter(resp.Header.Get("Retry-After"))}
	case resp.StatusCode == http.StatusBadRequest && strings.Contains(strings.ToLower(be.Message), "stream_position"):
		// Box doesn't document what it does with a position it no
		// longer has events for. If it refuses one, list everything.
		return fmt.Errorf("%w: %s", service.ErrExpired, be.Message)
	}
	msg := be.Message
	if msg == "" {
		msg = strings.TrimSpace(string(body))
	}
	return &statusError{status: resp.StatusCode, text: resp.Status, code: be.Code, message: msg}
}

func retryAfter(v string) time.Duration {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		return 0
	}
	return time.Duration(n) * time.Second
}

// RootID implements service.ChangeFeed.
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
				return "", fmt.Errorf("box: the profile's root folder: %w", err)
			}
			if !found {
				return "", fmt.Errorf("box: the profile's root folder: %q not found", leaf)
			}
			id = next
		}
	}
	if id == "" {
		return "", errors.New("box: the root folder has no ID")
	}
	s.mu.Lock()
	s.rootID = id
	s.mu.Unlock()
	return id, nil
}

// events is the reply of GET /events. The source of a file or folder
// event is the item as the event left it: its parent is the folder it is
// in after a move, and its item_status says whether it is in the trash.
type events struct {
	ChunkSize          int64       `json:"chunk_size"`
	NextStreamPosition json.Number `json:"next_stream_position"`
	Entries            []api.Event `json:"entries"`
}

func (s *Service) events(ctx context.Context, position string, limit int) (*events, error) {
	q := url.Values{
		"stream_position": {position},
		// Only events that can change the file tree, not downloads,
		// previews and the like.
		"stream_type": {"changes"},
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	var e events
	if err := s.get(ctx, "/events", q, &e); err != nil {
		return nil, err
	}
	if e.NextStreamPosition == "" {
		return nil, errors.New("box: events without a next stream position")
	}
	return &e, nil
}

// Cursor implements service.ChangeFeed: the cursor is a stream position.
func (s *Service) Cursor(ctx context.Context) (string, error) {
	e, err := s.events(ctx, "now", 0)
	if err != nil {
		return "", err
	}
	return e.NextStreamPosition.String(), nil
}

// Changes implements service.ChangeFeed.
//
// Box can send an event more than once, and its events aren't promised
// to be in order, so each item is reported once, as its newest event
// (by the item's sequence_id) left it.
func (s *Service) Changes(ctx context.Context, cursor string) ([]service.Change, string, error) {
	if cursor == "" {
		return nil, "", service.ErrExpired
	}
	var (
		order  []string // item IDs, in the order first seen
		latest = map[string]api.Event{}
		seen   = map[string]bool{} // event IDs
	)
	position := cursor
	for {
		e, err := s.events(ctx, position, pageSize)
		if err != nil {
			return nil, "", err
		}
		position = e.NextStreamPosition.String()
		fresh := 0
		for _, ev := range e.Entries {
			if ev.EventID != "" {
				if seen[ev.EventID] {
					continue
				}
				seen[ev.EventID] = true
			}
			fresh++
			src := ev.Source
			if src.ID == "" || (src.Type != api.ItemTypeFile && src.Type != api.ItemTypeFolder) {
				continue // comments, collaborations, …
			}
			prev, ok := latest[src.ID]
			if !ok {
				order = append(order, src.ID)
			} else if src.SequenceID < prev.Source.SequenceID {
				continue
			}
			latest[src.ID] = ev
		}
		// An empty page is the end. So is one with only events already
		// seen: Box sometimes sends the same ones again for a while
		// (rclone's ChangeNotify stops there too).
		if len(e.Entries) == 0 || fresh == 0 {
			break
		}
	}
	out := make([]service.Change, 0, len(order))
	for _, id := range order {
		out = append(out, change(latest[id]))
	}
	return out, position, nil
}

func change(ev api.Event) service.Change {
	src := ev.Source
	c := service.Change{
		ID:   src.ID,
		Name: src.Name,
		Dir:  src.Type == api.ItemTypeFolder,
	}
	switch {
	case ev.EventType == "ITEM_TRASH" || ev.EventType == "DELETE":
		c.Deleted = true
	case src.ItemStatus != "" && src.ItemStatus != api.ItemStatusActive:
		c.Deleted = true // trashed, or deleted for good
	default:
		c.ParentID = src.Parent.ID
	}
	return c
}
