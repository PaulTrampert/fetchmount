// Package box is the service extension for Box (package service, PLAN.md
// M7b): the change feed is Box's user event stream (GET /events), read by
// item ID, and Box's long polling (OPTIONS /events) waits for changes
// (service.Waiter).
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
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configstruct"
	"github.com/rclone/rclone/fs/fshttp"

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
		pollClient: fshttp.NewClient(ctx),
		maxWait:    time.Duration(fs.GetConfig(ctx).Timeout),
		root:       env.Fs.Root(), rootFolder: root, asUser: opt.Impersonate,
	}, nil
}

// Service is the Box extension.
type Service struct {
	client     *http.Client
	invalidate func() // the token was refused
	api        string
	finder     leafFinder
	root       string        // the profile's root below rootFolder, in rclone's names
	rootFolder string        // rclone's root_folder_id ("0" is All Files)
	asUser     string        // rclone's impersonate: the user a service account acts as
	pollClient *http.Client  // without a token, for a long-poll URL that isn't Box's over HTTPS
	maxWait    time.Duration // rclone's --timeout, which bounds a reply's wait (0: none)

	mu     sync.Mutex
	rootID string
	server *realtime // the long-poll server in use, if any
	woke   string    // the cursor the last wait ended on with new_change
}

var (
	_ service.Service    = (*Service)(nil)
	_ service.ChangeFeed = (*Service)(nil)
	_ service.Waiter     = (*Service)(nil)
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
	return s.request(ctx, http.MethodGet, path, q, out)
}

// request sends a request with method to path (below the API's URL) with
// query q, and reads the reply into out.
func (s *Service) request(ctx context.Context, method, path string, q url.Values, out any) error {
	u := s.api + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, u, nil)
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

// Long polling (service.Waiter): OPTIONS /events gives the URL of a
// realtime server, and a GET on it with a stream position answers
// new_change once there may be events after that position, or reconnect
// when the server wants a new URL. A URL can be used max_retries times,
// for ttl minutes, and a GET is held for retry_timeout seconds at most.
//
// The realtime server watches every kind of event (its URL says
// stream_type=all), so downloads and previews end a wait too, though the
// feed (stream_type=changes) then has nothing new. Reading it moves the
// cursor past them; if it ever didn't, Wait would answer at once on the
// same cursor again and again, so a second wait on a cursor that has
// already ended one with new_change first pauses for repeatPause.

var (
	// repeatPause is how long a wait on a cursor that already ended a
	// wait with new_change pauses before polling.
	repeatPause = 30 * time.Second
	// minReconnect is how long a GET must have been held for a reconnect
	// to be taken as the server's routine timeout. One answered sooner
	// fails the wait, so a server that asks for it at once can't make the
	// watcher spin. It is pCloud's minBlock, for the same reason: a long
	// poll that comes back within seconds didn't wait.
	minReconnect = 5 * time.Second
)

// realtime is a realtime server, as OPTIONS /events gives it.
type realtime struct {
	url     string
	expires time.Time     // ttl after it was given
	uses    int           // GETs left before a new URL is needed (max_retries)
	timeout time.Duration // retry_timeout: the longest a GET waits for its reply
}

// realtimeServers is the reply of OPTIONS /events. Box sends ttl and
// max_retries as strings and retry_timeout as a number; json.Number takes
// either.
type realtimeServers struct {
	Entries []struct {
		Type         string      `json:"type"`
		URL          string      `json:"url"`
		TTL          json.Number `json:"ttl"`
		MaxRetries   json.Number `json:"max_retries"`
		RetryTimeout json.Number `json:"retry_timeout"`
	} `json:"entries"`
}

// realtimeServer returns the realtime server to use for the next GET,
// counting that GET against its uses.
func (s *Service) realtimeServer(ctx context.Context) (*realtime, error) {
	s.mu.Lock()
	if rt := s.server; rt != nil && rt.uses > 0 && time.Now().Before(rt.expires) {
		rt.uses--
		s.mu.Unlock()
		return rt, nil
	}
	s.server = nil
	s.mu.Unlock()

	var r realtimeServers
	if err := s.request(ctx, http.MethodOptions, "/events", nil, &r); err != nil {
		return nil, err
	}
	for _, e := range r.Entries {
		if e.Type != "realtime_server" || e.URL == "" {
			continue
		}
		ttl, _ := e.TTL.Int64()
		uses, _ := e.MaxRetries.Int64()
		wait, _ := e.RetryTimeout.Int64()
		rt := &realtime{
			url:     e.URL,
			expires: time.Now().Add(time.Duration(ttl) * time.Minute),
			uses:    int(max(uses, 1)) - 1,
			timeout: time.Duration(wait) * time.Second,
		}
		s.mu.Lock()
		s.server = rt
		s.mu.Unlock()
		return rt, nil
	}
	return nil, errors.New("box: no realtime server for long polling")
}

// dropServer stops rt being used again.
func (s *Service) dropServer(rt *realtime) {
	s.mu.Lock()
	if s.server == rt {
		s.server = nil
	}
	s.mu.Unlock()
}

// boxHTTPS reports whether u is one of Box's own hosts over HTTPS, which
// may be sent the token. Box's SDKs send it to the realtime server; its
// URL has been plain HTTP in Box's examples, and the token never goes
// over that.
func boxHTTPS(u *url.URL) bool {
	h := strings.ToLower(u.Hostname())
	return u.Scheme == "https" && (h == "box.com" || strings.HasSuffix(h, ".box.com") ||
		h == "box.net" || strings.HasSuffix(h, ".box.net"))
}

// poll sends one GET to rt for events after cursor, held for d at most,
// and returns Box's message: "" if d passed first.
func (s *Service) poll(ctx context.Context, rt *realtime, cursor string, d time.Duration) (string, error) {
	u, err := url.Parse(rt.url)
	if err != nil {
		return "", fmt.Errorf("box: realtime server URL: %w", err)
	}
	q := u.Query()
	q.Set("stream_position", cursor)
	u.RawQuery = q.Encode()
	pctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	req, err := http.NewRequestWithContext(pctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	client := s.pollClient
	if boxHTTPS(u) {
		client = s.client
	}
	var r struct {
		Message string `json:"message"`
	}
	resp, err := client.Do(req)
	if err == nil {
		err = decode(resp, &r)
	} else if ue := (*url.Error)(nil); errors.As(err, &ue) {
		// The watcher logs the error. The query holds the channel that
		// identifies the subscription: leave it out.
		ue.URL = u.Scheme + "://" + u.Host + u.Path
	}
	switch {
	case ctx.Err() != nil:
		return "", ctx.Err()
	case err != nil && pctx.Err() != nil:
		return "", nil // held for d without a reply
	case err != nil:
		return "", err
	}
	return r.Message, nil
}

// Wait implements service.Waiter with Box's long polling.
func (s *Service) Wait(ctx context.Context, cursor string, timeout time.Duration) error {
	// rclone's HTTP transport gives up on a reply after --timeout, so no
	// GET is held longer than 3/4 of it (as pCloud's blocked calls); the
	// wait as a whole keeps its timeout. Not below minReconnect, though:
	// shorter GETs would make the wait spin with a --timeout that small.
	var perGET time.Duration
	if s.maxWait > 0 {
		perGET = max(s.maxWait*3/4, minReconnect)
	}
	deadline := time.Now().Add(timeout)
	s.mu.Lock()
	repeat := cursor == s.woke
	s.mu.Unlock()
	if repeat {
		t := time.NewTimer(min(repeatPause, timeout))
		defer t.Stop()
		select {
		case <-t.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	for {
		d := time.Until(deadline)
		if d <= 0 {
			return nil
		}
		rt, err := s.realtimeServer(ctx)
		if err != nil {
			return err
		}
		if rt.timeout > 0 && rt.timeout < d {
			d = rt.timeout
		}
		if perGET > 0 && perGET < d {
			d = perGET
		}
		start := time.Now()
		msg, err := s.poll(ctx, rt, cursor, d)
		if err != nil {
			// A wait the watcher cancelled (it does whenever it reads the
			// feed) says nothing against the URL: keep it.
			if ctx.Err() == nil {
				s.dropServer(rt)
			}
			return err
		}
		switch msg {
		case "new_change":
			s.mu.Lock()
			s.woke = cursor
			s.mu.Unlock()
			return nil
		case "":
			// retry_timeout (or the cap from --timeout) passed without a
			// reply, which Box's guide says to retry; or the wait's own
			// time is up.
		case "reconnect":
			s.dropServer(rt)
			if time.Since(start) < minReconnect {
				return errors.New("box: the realtime server asked to reconnect at once")
			}
		default:
			s.dropServer(rt)
			return fmt.Errorf("box: unexpected reply from the realtime server: %q", msg)
		}
	}
}
