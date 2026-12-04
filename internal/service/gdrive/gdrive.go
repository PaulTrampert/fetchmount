// Package gdrive is the service extension for Google Drive (package
// service, PLAN.md M7b): the change feed is Drive's changes.list, read by
// file ID, and Google's own documents are link files (docs.go).
package gdrive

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

	"github.com/rclone/rclone/backend/drive"
	"github.com/rclone/rclone/fs/config/configstruct"

	"google.golang.org/api/googleapi"

	"github.com/PaulTrampert/fetchmount/internal/service"
	"github.com/PaulTrampert/fetchmount/internal/service/rcauth"
)

// Name is the service's name, and rclone's backend's.
const Name = "drive"

func init() {
	service.Register(service.Registration{
		Name: Name, Open: open,
		Keys: []string{GDocsMode}, Backend: Name, Options: options,
	})
}

// apiURL is Drive's API (v3).
const apiURL = "https://www.googleapis.com/drive/v3"

const folderType = "application/vnd.google-apps.folder"

// leafFinder finds a folder's child by name (rclone's drive.Fs does, in
// rclone's names), so the profile's root is found as rclone finds it.
type leafFinder interface {
	FindLeaf(ctx context.Context, pathID, leaf string) (string, bool, error)
}

func open(ctx context.Context, env service.Env) (service.Service, error) {
	f, ok := env.Fs.(*drive.Fs)
	if !ok {
		return nil, nil
	}
	mode, err := gdocsMode(env.Setting)
	if err != nil {
		return nil, err
	}
	var docs service.Service // nil: nothing to add
	if mode == ModeLink {
		docs = docsOnly{}
	}
	m, err := rcauth.Config(env.Fs, Name)
	if err != nil {
		return nil, err
	}
	var opt drive.Options
	if err := configstruct.Set(m, &opt); err != nil {
		return nil, err
	}
	switch {
	case opt.ServiceAccountFile != "" || opt.ServiceAccountCredentials != "" || opt.EnvAuth:
		// Not rclone's OAuth token in the config: no client here.
		env.Log.Info("no change feed by file ID with this sign-in method; using rclone's notifications")
		return docs, nil
	case opt.SharedWithMe || opt.StarredOnly || opt.TrashedOnly || opt.Scope == "drive.appfolder":
		// Views that aren't a folder tree.
		return docs, nil
	}
	client, src, err := rcauth.Client(ctx, env.Fs, Name)
	if err != nil {
		return nil, err
	}
	s := &Service{
		client: client, invalidate: src.Invalidate, api: apiURL, finder: f,
		root: env.Fs.Root(), rootFolder: opt.RootFolderID, teamDrive: opt.TeamDriveID,
	}
	if mode == ModeLink {
		return &withDocs{Service: s}, nil
	}
	return s, nil
}

// The extension with link files: without a change feed (for sign-in
// methods and views the feed doesn't support), and with one.
type (
	docsOnly struct{ Docs }
	withDocs struct {
		*Service
		Docs
	}
)

func (docsOnly) Name() string { return Name }

// Service is the Google Drive extension.
type Service struct {
	client     *http.Client
	invalidate func()
	api        string
	finder     leafFinder
	root       string // the profile's root below rootFolder, in rclone's names
	rootFolder string // rclone's root_folder_id, if set
	teamDrive  string // the shared drive's ID, if the remote is one

	mu     sync.Mutex
	rootID string
}

var (
	_ service.Service    = (*Service)(nil)
	_ service.ChangeFeed = (*Service)(nil)
)

// Name implements service.Service.
func (s *Service) Name() string { return Name }

// apiError is the body of a Drive error response.
type apiError struct {
	Error struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Errors  []struct {
			Reason   string `json:"reason"`
			Location string `json:"location"`
		} `json:"errors"`
	} `json:"error"`
}

func (e *apiError) reason() string {
	if len(e.Error.Errors) > 0 {
		return e.Error.Errors[0].Reason
	}
	return ""
}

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
	var ae apiError
	_ = json.Unmarshal(body, &ae)
	reason := ae.reason()
	switch {
	case resp.StatusCode == http.StatusTooManyRequests,
		resp.StatusCode == http.StatusForbidden && (reason == "userRateLimitExceeded" || reason == "rateLimitExceeded"):
		return &service.ThrottledError{RetryAfter: retryAfter(resp.Header.Get("Retry-After"))}
	case resp.StatusCode == http.StatusNotFound && strings.Contains(strings.ToLower(ae.Error.Message), "page token"),
		resp.StatusCode == http.StatusBadRequest && strings.Contains(strings.ToLower(ae.Error.Message), "page token"):
		return fmt.Errorf("%w: %s", service.ErrExpired, ae.Error.Message)
	}
	msg := ae.Error.Message
	if msg == "" {
		msg = strings.TrimSpace(string(body))
	}
	return fmt.Errorf("drive: %s: %s %s", resp.Status, reason, msg)
}

func retryAfter(v string) time.Duration {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		return 0
	}
	return time.Duration(n) * time.Second
}

// actualID is the file ID part of one of rclone's composite IDs ("file
// ID<TAB>shortcut ID" for an item reached through a shortcut).
func actualID(id string) string {
	if i := strings.IndexByte(id, '\t'); i >= 0 {
		return id[:i]
	}
	return id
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
	if id == "" {
		id = s.teamDrive
	}
	if id == "" {
		var f struct {
			ID string `json:"id"`
		}
		if err := s.get(ctx, "/files/root", url.Values{"fields": {"id"}}, &f); err != nil {
			return "", fmt.Errorf("drive: the root folder: %w", err)
		}
		id = f.ID
	}
	if p := strings.Trim(s.root, "/"); p != "" {
		for _, leaf := range strings.Split(p, "/") {
			next, found, err := s.finder.FindLeaf(ctx, id, leaf)
			if err != nil {
				return "", fmt.Errorf("drive: the profile's root folder: %w", err)
			}
			if !found {
				return "", fmt.Errorf("drive: the profile's root folder: %q not found", leaf)
			}
			id = next
		}
	}
	id = actualID(id)
	if id == "" {
		return "", errors.New("drive: the root folder has no ID")
	}
	s.mu.Lock()
	s.rootID = id
	s.mu.Unlock()
	return id, nil
}

// query adds the parameters every changes call needs.
func (s *Service) query(q url.Values) url.Values {
	q.Set("supportsAllDrives", "true")
	if s.teamDrive != "" {
		q.Set("driveId", s.teamDrive)
		q.Set("includeItemsFromAllDrives", "true")
	}
	return q
}

// Cursor implements service.ChangeFeed: the cursor is a page token.
func (s *Service) Cursor(ctx context.Context) (string, error) {
	var r struct {
		StartPageToken string `json:"startPageToken"`
	}
	if err := s.get(ctx, "/changes/startPageToken", s.query(url.Values{}), &r); err != nil {
		return "", err
	}
	if r.StartPageToken == "" {
		return "", errors.New("drive: no start page token")
	}
	return r.StartPageToken, nil
}

type changeList struct {
	NextPageToken     string `json:"nextPageToken"`
	NewStartPageToken string `json:"newStartPageToken"`
	Changes           []struct {
		FileID  string `json:"fileId"`
		Removed bool   `json:"removed"`
		File    *struct {
			Name     string   `json:"name"`
			MimeType string   `json:"mimeType"`
			Parents  []string `json:"parents"`
			Trashed  bool     `json:"trashed"`
		} `json:"file"`
	} `json:"changes"`
}

// Changes implements service.ChangeFeed.
func (s *Service) Changes(ctx context.Context, cursor string) ([]service.Change, string, error) {
	if cursor == "" {
		return nil, "", service.ErrExpired
	}
	var out []service.Change
	token := cursor
	for {
		q := s.query(url.Values{
			"pageToken":      {token},
			"pageSize":       {"1000"},
			"includeRemoved": {"true"},
			"spaces":         {"drive"},
			"fields":         {"nextPageToken,newStartPageToken,changes(fileId,removed,file(name,mimeType,parents,trashed))"},
		})
		var cl changeList
		if err := s.get(ctx, "/changes", q, &cl); err != nil {
			return nil, "", err
		}
		for _, c := range cl.Changes {
			ch := service.Change{ID: c.FileID, Deleted: c.Removed}
			if f := c.File; f != nil {
				ch.Name = f.Name
				ch.Dir = f.MimeType == folderType
				ch.Deleted = ch.Deleted || f.Trashed
				if !ch.Deleted && len(f.Parents) > 0 {
					ch.ParentID = f.Parents[0]
				}
			}
			out = append(out, ch)
		}
		if cl.NextPageToken != "" {
			token = cl.NextPageToken
			continue
		}
		if cl.NewStartPageToken == "" {
			return nil, "", errors.New("drive: changes ended without a new start page token")
		}
		return out, cl.NewStartPageToken, nil
	}
}

var _ service.QuotaReporter = (*Service)(nil)

// QuotaFull implements service.QuotaReporter: Drive answers 403 with
// reason storageQuotaExceeded when the account is full.
func (s *Service) QuotaFull(err error) bool {
	var ge *googleapi.Error
	if !errors.As(err, &ge) {
		return false
	}
	for _, e := range ge.Errors {
		if e.Reason == "storageQuotaExceeded" {
			return true
		}
	}
	return false
}

var _ service.IDOpener = (*Service)(nil)

// OpenID implements service.IDOpener: a file's content by its ID, for
// duplicate names, which rclone's paths can't tell apart.
func (s *Service) OpenID(ctx context.Context, id string) (io.ReadCloser, error) {
	u := s.api + "/files/" + url.PathEscape(id) + "?alt=media&supportsAllDrives=true"
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		resp, err := s.client.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return resp.Body, nil
		}
		err = decode(resp, nil)
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			s.invalidate()
			continue
		}
		return nil, err
	}
}
