// Package onedrive is the service extension for OneDrive and SharePoint
// (package service, PLAN.md M7b): the change feed is Microsoft Graph's
// delta query, read by item ID.
package onedrive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/backend/onedrive"
	"github.com/rclone/rclone/backend/onedrive/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configstruct"
	"github.com/rclone/rclone/fs/fshttp"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/lib/encoder"

	"github.com/PaulTrampert/fetchmount/internal/service"
	"github.com/PaulTrampert/fetchmount/internal/service/rcauth"
)

// Name is the service's name, and rclone's backend's.
const Name = "onedrive"

func init() {
	service.Register(service.Registration{Name: Name, Open: open, CheckName: checkName})
}

// graphEndpoints are Microsoft Graph's endpoints per rclone region setting.
var graphEndpoints = map[string]string{
	"global": "https://graph.microsoft.com",
	"us":     "https://graph.microsoft.us",
	"de":     "https://graph.microsoft.de",
	"cn":     "https://microsoftgraph.chinacloudapi.cn",
}

const defaultTenantAPIVersion = "v1.0"

func open(ctx context.Context, env service.Env) (service.Service, error) {
	if _, ok := env.Fs.(*onedrive.Fs); !ok {
		return nil, nil
	}
	m, err := rcauth.Config(env.Fs, Name)
	if err != nil {
		return nil, err
	}
	var opt onedrive.Options
	if err := configstruct.Set(m, &opt); err != nil {
		return nil, err
	}
	api := graphEndpoints[opt.Region]
	if api == "" {
		api = graphEndpoints["global"]
	}
	api += "/v1.0"
	if opt.TenantURL != "" {
		v := opt.TenantAPIVersion
		if v == "" {
			v = defaultTenantAPIVersion
		}
		api = strings.TrimRight(opt.TenantURL, "/") + "/" + strings.TrimLeft(v, "/")
	}
	client, src, err := rcauth.Client(ctx, env.Fs, Name)
	if err != nil {
		return nil, err
	}
	root := opt.Enc.FromStandardPath(env.Fs.Root())
	chunk := int64(opt.ChunkSize)
	if chunk <= 0 {
		chunk = defaultChunkSize
	}
	log := env.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{
		client: client, invalidate: src.Invalidate,
		api: api, drive: api + "/drives/" + url.PathEscape(opt.DriveID),
		driveID: opt.DriveID, rootPath: root, rootFolder: opt.RootFolderID,
		newObject: env.Fs.NewObject, enc: opt.Enc, driveType: opt.DriveType, hashType: env.Fs.Hashes().GetOne(), chunkSize: chunk,
		uploadClient: fshttp.NewClient(ctx), log: log,
		uploads: sessionsFor(opt.DriveID + "\x00" + opt.RootFolderID + "\x00" + root),
	}, nil
}

// Service is the OneDrive extension.
type Service struct {
	client     *http.Client
	invalidate func() // the token was refused
	api        string // Graph's URL ("https://graph.microsoft.com/v1.0")
	drive      string // the drive's API URL
	driveID    string
	rootPath   string // the profile's root below the drive's (or root_folder_id's), in OneDrive's names
	rootFolder string // rclone's root_folder_id, if set

	mu     sync.Mutex
	rootID string

	// For uploads (upload.go).
	newObject    func(ctx context.Context, p string) (fs.Object, error) // the Fs's NewObject
	enc          encoder.MultiEncoder
	driveType    string // rclone's drive_type: personal, business or documentLibrary
	hashType     hash.Type
	chunkSize    int64
	uploadClient *http.Client // without a token: upload URLs are pre-authenticated
	log          *slog.Logger
	uploads      *uploads // shared by every Service of the same drive and root (upload.go)
}

// defaultChunkSize is rclone's default chunk_size: a multiple of 320 KiB,
// as Graph requires.
const defaultChunkSize = 10 << 20

var (
	_ service.Service    = (*Service)(nil)
	_ service.ChangeFeed = (*Service)(nil)

	_ service.PathLimiter = (*Service)(nil)
)

// Name implements service.Service.
func (s *Service) Name() string { return Name }

// graphError is the body of a Graph error response.
type graphError struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// get fetches u (absolute, or relative to the drive) into out.
func (s *Service) get(ctx context.Context, u string, out any) error {
	return s.do(ctx, http.MethodGet, u, nil, nil, out)
}

// do sends a request to u (absolute, or relative to the drive) with
// header and body (JSON; nil for none, emptyBody{} for an empty one), and
// reads the response into out (if not nil).
func (s *Service) do(ctx context.Context, method, u string, header http.Header, body, out any) error {
	if !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
		u = s.drive + u
	}
	var data []byte
	switch body.(type) {
	case nil, emptyBody:
	default:
		var err error
		if data, err = json.Marshal(body); err != nil {
			return err
		}
	}
	if out == nil {
		out = &json.RawMessage{}
	}
	for attempt := 0; ; attempt++ {
		var rd io.Reader
		if body != nil {
			rd = bytes.NewReader(data)
		}
		req, err := http.NewRequestWithContext(ctx, method, u, rd)
		if err != nil {
			return err
		}
		for k, v := range header {
			req.Header[k] = v
		}
		if data != nil {
			req.Header.Set("Content-Type", "application/json")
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

// statusError is a Graph error response.
type statusError struct {
	status     int
	text, code string
	message    string
}

func (e *statusError) Error() string {
	return fmt.Sprintf("onedrive: %s: %s %s", e.text, e.code, e.message)
}

// HTTPStatus returns the reply's status, which remote.IsRefusal reads.
func (e *statusError) HTTPStatus() int { return e.status }

// decode reads a Graph response into out, or turns it into an error.
func decode(resp *http.Response, out any) error {
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if resp.StatusCode == http.StatusNoContent {
			return nil
		}
		err := json.NewDecoder(resp.Body).Decode(out)
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var ge graphError
	_ = json.Unmarshal(body, &ge)
	switch resp.StatusCode {
	case http.StatusGone:
		// resyncRequired: the delta token is too old.
		return fmt.Errorf("%w: %s", service.ErrExpired, ge.Error.Code)
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		return &service.ThrottledError{RetryAfter: retryAfter(resp.Header.Get("Retry-After"))}
	}
	msg := ge.Error.Message
	if msg == "" {
		msg = strings.TrimSpace(string(body))
	}
	return &statusError{status: resp.StatusCode, text: resp.Status, code: ge.Error.Code, message: msg}
}

// retryAfter parses a Retry-After header (seconds; Graph doesn't send dates).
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
	base := "/root"
	if s.rootFolder != "" {
		base = "/items/" + url.PathEscape(s.rootFolder)
	}
	u := base
	if p := strings.Trim(s.rootPath, "/"); p != "" {
		segs := strings.Split(p, "/")
		for i, seg := range segs {
			segs[i] = url.PathEscape(seg)
		}
		u += ":/" + strings.Join(segs, "/") + ":"
	}
	var item api.Item
	if err := s.get(ctx, u+"?$select=id,parentReference,remoteItem", &item); err != nil {
		return "", fmt.Errorf("onedrive: the profile's root folder: %w", err)
	}
	id = s.itemID(&item)
	if id == "" {
		return "", errors.New("onedrive: the root folder has no ID")
	}
	s.mu.Lock()
	s.rootID = id
	s.mu.Unlock()
	return id, nil
}

// itemID is the ID rclone gives item in listings ("drive#item"); deleted
// items may come without the drive's ID.
func (s *Service) itemID(item *api.Item) string {
	id := item.GetID()
	if id != "" && !strings.Contains(id, "#") {
		id = s.driveID + "#" + id
	}
	return id
}

func (s *Service) parentID(item *api.Item) string {
	p := item.ParentReference
	if p == nil || p.ID == "" {
		return ""
	}
	if p.DriveID == "" {
		p.DriveID = s.driveID
	}
	return p.GetID()
}

// Cursor implements service.ChangeFeed. The cursor is the delta link.
func (s *Service) Cursor(ctx context.Context) (string, error) {
	var d api.DeltaResponse
	if err := s.get(ctx, "/root/delta?token=latest", &d); err != nil {
		return "", err
	}
	if d.DeltaLink == "" {
		return "", errors.New("onedrive: no delta link for the latest position")
	}
	return d.DeltaLink, nil
}

// Changes implements service.ChangeFeed. It reads the whole drive's
// delta: OneDrive for Business has delta only on the drive's root.
func (s *Service) Changes(ctx context.Context, cursor string) ([]service.Change, string, error) {
	if cursor == "" {
		return nil, "", service.ErrExpired
	}
	var out []service.Change
	next := cursor
	for {
		var d api.DeltaResponse
		if err := s.get(ctx, next, &d); err != nil {
			return nil, "", err
		}
		for i := range d.Value {
			out = append(out, s.change(&d.Value[i]))
		}
		if d.NextLink != "" {
			next = d.NextLink
			continue
		}
		if d.DeltaLink == "" {
			return nil, "", errors.New("onedrive: delta ended without a delta link")
		}
		return out, d.DeltaLink, nil
	}
}

func (s *Service) change(item *api.Item) service.Change {
	c := service.Change{
		ID:      s.itemID(item),
		Name:    item.GetName(),
		Dir:     item.GetFolder() != nil || item.GetPackage() != nil,
		Deleted: item.Deleted != nil,
	}
	if !c.Deleted {
		c.ParentID = s.parentID(item)
	}
	return c
}
