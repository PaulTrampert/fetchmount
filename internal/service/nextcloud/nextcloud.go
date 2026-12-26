// Package nextcloud is the service extension for Nextcloud, ownCloud 10 and
// ownCloud Infinite Scale (package service), which rclone reaches through
// its webdav backend. rclone's listings ask these servers for neither the
// items' IDs nor the folders' ETags, so the extension makes the listings
// itself (service.Lister), in the same single PROPFIND.
//
// What rclone's own listing gives must come out the same here: a name,
// size, time or hash that differed would look like a change on the remote.
// So the request and the reading of the reply follow rclone's webdav.go
// (v1.76.0) step by step, and the tests compare the two.
package nextcloud

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/backend/webdav"
	"github.com/rclone/rclone/backend/webdav/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/configstruct"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/fs/fshttp"
	"github.com/rclone/rclone/lib/encoder"
	"github.com/rclone/rclone/lib/pacer"
	"github.com/rclone/rclone/lib/rest"

	"github.com/PaulTrampert/fetchmount/internal/service"
)

// Name is the service's name. It covers every vendor in vendors.
const Name = "nextcloud"

// vendors are the values of the webdav backend's vendor option the
// extension serves. Other WebDAV servers get none.
var vendors = map[string]bool{"nextcloud": true, "owncloud": true, "infinitescale": true}

func init() {
	service.Register(service.Registration{Name: Name, Open: open})
}

// errConfig is returned instead of rclone's own errors about the remote's
// settings, which quote the values: they can be credentials.
var errConfig = errors.New("nextcloud: can't read the remote's settings")

func open(ctx context.Context, env service.Env) (service.Service, error) {
	f, ok := env.Fs.(*webdav.Fs)
	if !ok {
		return nil, nil
	}
	// The full config string has the settings given in the profile's remote
	// ("nc,vendor=nextcloud:"), which the config section doesn't.
	_, _, _, m, err := fs.ConfigFs(fs.ConfigStringFull(f))
	if err != nil {
		return nil, errConfig
	}
	var opt webdav.Options
	if err := configstruct.Set(m, &opt); err != nil {
		return nil, errConfig
	}
	if !vendors[opt.Vendor] {
		return nil, nil
	}
	if overrides(m) {
		return nil, nil
	}
	if env.Spec != "" {
		// Those of a connection string aren't in the Fs's config string.
		if _, _, _, sm, err := fs.ConfigFs(env.Spec); err == nil && overrides(sm) {
			return nil, nil
		}
	}
	return newService(ctx, opt, f.Root())
}

// overrides reports whether m changes rclone's global options for this
// remote alone ("override.timeout"). rclone applies them to the context it
// opens the backend with, which the extension doesn't have, so such a
// remote is left to rclone.
func overrides(m configmap.Getter) bool {
	for i := range fs.ConfigOptionsInfo {
		if _, ok := m.Get("override." + fs.ConfigOptionsInfo[i].Name); ok {
			return true
		}
	}
	return false
}

// Service is the extension.
type Service struct {
	opt      webdav.Options
	endpoint *url.URL
	root     string // the profile's root below endpoint, in rclone's names
	srv      *rest.Client
	pacer    *fs.Pacer

	mu    sync.Mutex // held while the token command runs
	token string     // bearer_token_command's last token
}

var (
	_ service.Service = (*Service)(nil)
	_ service.Lister  = (*Service)(nil)

	_ service.FolderETagger = (*Service)(nil)
)

// Name implements service.Service.
func (s *Service) Name() string { return Name }

// FolderETags implements service.FolderETagger: on all three servers a
// change gives every folder above it a new ETag (measured in #14).
func (s *Service) FolderETags() bool { return true }

// rclone's webdav backend's pacing (pacer_min_sleep is an option).
const (
	maxSleep      = 2 * time.Second
	decayConstant = 2
)

// newService makes an HTTP client set up as webdav.NewFs sets up its own.
func newService(ctx context.Context, opt webdav.Options, root string) (*Service, error) {
	if len(opt.Headers)%2 != 0 {
		return nil, errConfig
	}
	if !strings.HasSuffix(opt.URL, "/") {
		opt.URL += "/"
	}
	u, err := url.Parse(opt.URL)
	if err != nil {
		return nil, errConfig
	}
	if opt.Pass != "" {
		if opt.Pass, err = obscure.Reveal(opt.Pass); err != nil {
			return nil, errConfig
		}
	}

	var client *http.Client
	if opt.UnixSocket == "" {
		client = fshttp.NewClient(ctx)
	} else {
		client = fshttp.NewClientWithUnixSocket(ctx, opt.UnixSocket)
	}
	// Redirects are followed as rclone follows them: never from HTTPS to
	// HTTP, and the configured headers stay on the configured host. Go
	// itself keeps the Authorization header from other hosts.
	var names []string
	for i := 0; i < len(opt.Headers); i += 2 {
		names = append(names, opt.Headers[i])
	}
	client.CheckRedirect = rest.StripHeadersOnCrossHostRedirectFn(names...)

	srv := rest.NewClient(client).SetRoot(u.String()).SetErrorHandler(errorHandler)
	if opt.User != "" || opt.Pass != "" {
		srv.SetUserPass(opt.User, opt.Pass)
	} else if opt.BearerToken != "" {
		srv.SetHeader("Authorization", "Bearer "+opt.BearerToken)
	}
	for i := 0; i < len(opt.Headers); i += 2 {
		srv.SetHeader(opt.Headers[i], opt.Headers[i+1])
	}
	if !hasHeader(opt.Headers, "Referer") {
		// Unlike rclone's, without the user and password a URL can hold:
		// redirects carry this header to other hosts.
		ref := *u
		ref.User = nil
		srv.SetHeader("Referer", ref.String())
	}
	// Nextcloud's public shares refuse requests without this header.
	if opt.Vendor == "nextcloud" && strings.Contains(u.Path, "public.php/dav/files") && !hasHeader(opt.Headers, "X-Requested-With") {
		srv.SetHeader("X-Requested-With", "XMLHttpRequest")
	}
	return &Service{
		opt: opt, endpoint: u, root: root, srv: srv,
		pacer: fs.NewPacer(ctx, pacer.NewDefault(pacer.MinSleep(opt.PacerMinSleep),
			pacer.MaxSleep(maxSleep), pacer.DecayConstant(decayConstant))),
	}, nil
}

func hasHeader(headers fs.CommaSepList, name string) bool {
	for i := 0; i < len(headers); i += 2 {
		if strings.EqualFold(headers[i], name) {
			return true
		}
	}
	return false
}

// usesCommand reports whether the remote signs in with a token from
// bearer_token_command (rclone prefers the other ways to it).
func (s *Service) usesCommand() bool {
	return s.opt.User == "" && s.opt.Pass == "" && s.opt.BearerToken == "" && len(s.opt.BearerTokenCommand) > 0
}

// bearer returns the token to sign in with, running bearer_token_command
// if there is none yet, or if the server refused the last one (refused).
func (s *Service) bearer(ctx context.Context, refused string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token != "" && s.token != refused {
		return s.token, nil
	}
	cmd := s.opt.BearerTokenCommand
	out, err := exec.CommandContext(ctx, cmd[0], cmd[1:]...).Output()
	if err != nil {
		// Neither the command nor its output: both can hold secrets.
		return "", fmt.Errorf("bearer_token_command failed: %w", err)
	}
	s.token = strings.TrimSpace(string(out))
	return s.token, nil
}

// retryCodes are the HTTP statuses rclone's webdav backend retries.
var retryCodes = []int{423, 425, 429, 500, 502, 503, 504, 509}

// props asks for what rclone asks for, plus getetag, fileid and mount-type.
const props = `<?xml version="1.0"?>
<d:propfind xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns" xmlns:nc="http://nextcloud.org/ns">
 <d:prop>
  <d:displayname />
  <d:getlastmodified />
  <d:getcontentlength />
  <d:resourcetype />
  <d:getetag />
  <oc:checksums />
  <oc:permissions />
  <oc:fileid />
  <nc:mount-type />
 </d:prop>
</d:propfind>
`

// multistatus is api.Multistatus with the properties rclone doesn't read.
type multistatus struct {
	Responses []response `xml:"response"`
}

type response struct {
	Href  string `xml:"href"`
	Props prop   `xml:"propstat"`
}

// prop's own names have no namespace because encoding/xml would want the
// enclosing <d:prop> to be in it too.
type prop struct {
	api.Prop
	ETag      string `xml:"prop>getetag"`
	FileID    string `xml:"prop>fileid"`
	MountType string `xml:"prop>mount-type"`
}

// mountExternal is nc:mount-type for external storage.
const mountExternal = "external"

// List implements service.Lister.
func (s *Service) List(ctx context.Context, dir string) ([]service.Item, error) {
	reqPath := s.dirPath(dir)
	result, err := s.propfind(ctx, reqPath)
	var ae *api.Error
	if errors.As(err, &ae) && ae.StatusCode == http.StatusNotFound {
		return nil, fs.ErrorDirNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("couldn't list files: %w", err)
	}
	base, err := rest.URLJoin(s.endpoint, reqPath)
	if err != nil {
		return nil, fmt.Errorf("couldn't join URL: %w", err)
	}
	var out []service.Item
	for i := range result.Responses {
		if it, ok := s.item(ctx, dir, base, &result.Responses[i]); ok {
			out = append(out, it)
		}
	}
	return out, nil
}

// item is what rclone's listAll does with each response; false leaves it
// out of the listing.
func (s *Service) item(ctx context.Context, dir string, base *url.URL, r *response) (service.Item, bool) {
	u, err := rest.URLJoin(base, r.Href)
	if err != nil {
		fs.Errorf(nil, "nextcloud: unreadable address %q in a listing", r.Href)
		return service.Item{}, false
	}
	isDir := isDir(&r.Props.Prop)
	if isDir {
		u.Path = addSlash(u.Path)
	}
	if !strings.HasPrefix(u.Path, base.Path) {
		return service.Item{}, false
	}
	sub := strings.TrimPrefix(u.Path[len(base.Path):], "/")
	if s.opt.Enc != encoder.EncodeZero {
		sub = s.opt.Enc.ToStandardPath(sub)
	}
	remote := strings.TrimSuffix(path.Join(dir, sub), "/")
	if remote == dir || !r.Props.StatusOK() { // the folder itself, or no metadata
		return service.Item{}, false
	}
	if s.opt.ExcludeShares && strings.Contains(r.Props.Permissions, "S") ||
		s.opt.ExcludeMounts && strings.Contains(r.Props.Permissions, "M") {
		return service.Item{}, false
	}
	it := service.Item{
		Name:  path.Base(remote),
		Dir:   isDir,
		MTime: time.Time(r.Props.Modified),
		ID:    strings.TrimSpace(r.Props.FileID),
	}
	if isDir {
		// For rclone's stand-in when the server gives no time.
		it.MTime = fs.NewDir(remote, it.MTime).ModTime(ctx)
		it.ETag = strings.TrimSpace(r.Props.ETag)
		// ownCloud 10 has no mount-type, but marks what is on external
		// storage as mounted. (Nextcloud marks group folders so too.)
		it.External = strings.TrimSpace(r.Props.MountType) == mountExternal ||
			s.opt.Vendor == "owncloud" && strings.Contains(r.Props.Permissions, "M")
	} else {
		it.Size = r.Props.Size
		it.Hashes = r.Props.Hashes()
	}
	return it, true
}

// propfind lists reqPath at Depth 1, retrying as rclone does.
func (s *Service) propfind(ctx context.Context, reqPath string) (*multistatus, error) {
	var result *multistatus
	var token string
	err := s.pacer.Call(func() (bool, error) {
		opts := rest.Opts{
			Method:       "PROPFIND",
			Path:         reqPath,
			Body:         strings.NewReader(props),
			ExtraHeaders: map[string]string{"Depth": "1"},
			AuthRedirect: s.opt.AuthRedirect,
		}
		if s.usesCommand() {
			var err error
			if token, err = s.bearer(ctx, ""); err != nil {
				return false, err
			}
			opts.ExtraHeaders["Authorization"] = "Bearer " + token
		}
		var attempt multistatus
		resp, err := s.call(ctx, &opts, &attempt)
		if err == nil {
			result = &attempt
		}
		if fserrors.ContextError(ctx, &err) {
			return false, err
		}
		if s.usesCommand() && resp != nil && resp.StatusCode == http.StatusUnauthorized {
			// The token has expired.
			if _, terr := s.bearer(ctx, token); terr != nil {
				return false, terr
			}
			return true, err
		}
		return fserrors.ShouldRetry(err) || fserrors.ShouldRetryHTTP(resp, retryCodes), err
	})
	return result, err
}

// sabreNotFound is how SabreDAV servers name a path that doesn't exist.
const sabreNotFound = `Sabre\DAV\Exception\NotFound`

// call makes the request and decodes the reply. ownCloud 10.16 starts a 207
// reply before it finds that the path doesn't exist, then appends the error,
// which makes the XML invalid: that is a 404 too.
func (s *Service) call(ctx context.Context, opts *rest.Opts, result *multistatus) (*http.Response, error) {
	resp, err := s.srv.Call(ctx, opts)
	if err != nil {
		return resp, err
	}
	start := make([]byte, 4096)
	n, _ := io.ReadFull(resp.Body, start)
	start = start[:n]
	body := resp.Body
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(start), body), body}
	err = rest.DecodeXML(resp, result)
	if err != nil && bytes.Contains(start, []byte(sabreNotFound)) {
		return resp, &api.Error{
			Exception:  sabreNotFound,
			Status:     http.StatusText(http.StatusNotFound),
			StatusCode: http.StatusNotFound,
		}
	}
	return resp, err
}

// errorHandler turns an error reply into rclone's *api.Error, which
// package remote knows how to classify.
func errorHandler(resp *http.Response) error {
	body, err := rest.ReadBody(resp)
	if err != nil {
		return fmt.Errorf("error when trying to read error from body: %w", err)
	}
	e := new(api.Error)
	if xml.Unmarshal(body, e) != nil {
		e.Message = strings.TrimSpace(string(body))
	}
	e.Status, e.StatusCode = resp.Status, resp.StatusCode
	return e
}

// isDir is rclone's itemIsDir.
func isDir(p *api.Prop) bool {
	if t := p.Type; t != nil && t.Space == "DAV:" && t.Local == "collection" {
		return true
	}
	if c := p.IsCollection; c != nil {
		return *c == "1" || strings.EqualFold(*c, "true")
	}
	return false
}

// dirPath is directory dir's escaped path below the endpoint.
func (s *Service) dirPath(dir string) string {
	p := path.Join(s.root, dir)
	if s.opt.Enc != encoder.EncodeZero {
		p = s.opt.Enc.FromStandardPath(p)
	}
	return addSlash(rest.URLPathEscapeAll(p))
}

func addSlash(s string) string {
	if s != "" && !strings.HasSuffix(s, "/") {
		s += "/"
	}
	return s
}
