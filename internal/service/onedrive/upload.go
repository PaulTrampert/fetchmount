package onedrive

import (
	"context"
	"encoding/base64"
	"encoding/hex"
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

	"github.com/rclone/rclone/backend/onedrive/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"

	"github.com/PaulTrampert/fetchmount/internal/service"
)

// Conditional, resumable uploads (PLAN.md §9, M7b). rclone uploads
// without a condition, so a change made on OneDrive between the outbox's
// check and the upload would be overwritten; and a failed upload starts
// again from the first byte. Here, an upload goes through an upload
// session created with If-Match (the eTag of the version the local change
// was based on) or, for a new file, with conflictBehavior "fail". The
// session is kept, in memory, so the outbox's next try of the same
// content carries on from the bytes OneDrive already has.
//
// Known limits: Graph checks If-Match when the session is created, not
// when it's committed, so a change made during a long upload still loses
// (as with rclone); sessions don't survive a restart of the daemon; and
// on OneDrive for Business, an upload URL that isn't pre-authenticated
// (Microsoft is retiring those) needs a SharePoint token, so those
// uploads go through rclone instead (ErrNotSupported).

var _ service.ConditionalPutter = (*Service)(nil)

// sharePointDomains are the hosts whose upload URLs need a SharePoint
// token once they aren't pre-authenticated (as rclone's list).
var sharePointDomains = []string{".sharepoint.com", ".sharepoint.us", ".sharepoint-mil.us", ".sharepoint.cn", ".sharepoint.de"}

// session is an upload in progress, kept for resuming it.
type session struct {
	url     string
	expires time.Time
	// What it uploads: a retry resumes only with the same content and
	// condition.
	size       int64
	hash, base string
}

// allSessions holds the upload sessions of every drive and root, so they
// outlive the Service: when the remote goes offline, the daemon drops
// it (and its connections, which may be stuck) and opens a new one once
// it's back, which is just when an interrupted upload should resume.
var allSessions = struct {
	sync.Mutex
	m map[string]*uploads
}{m: map[string]*uploads{}}

// sessionsFor returns the sessions of the drive and root named by key.
func sessionsFor(key string) *uploads {
	allSessions.Lock()
	defer allSessions.Unlock()
	u := allSessions.m[key]
	if u == nil {
		u = &uploads{}
		allSessions.m[key] = u
	}
	return u
}

// uploads holds the sessions in progress, by path.
type uploads struct {
	mu       sync.Mutex
	sessions map[string]*session
}

func (u *uploads) get(p string) *session {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.sessions[p]
}

func (u *uploads) set(p string, s *session) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if s == nil {
		delete(u.sessions, p)
		return
	}
	if u.sessions == nil {
		u.sessions = map[string]*session{}
	}
	u.sessions[p] = s
}

// fileItem is the part of a drive item an upload looks at.
type fileItem struct {
	ETag   string    `json:"eTag"`
	Size   int64     `json:"size"`
	Folder *struct{} `json:"folder"`
	File   *struct {
		Hashes api.HashesType `json:"hashes"`
	} `json:"file"`
}

// PutIf implements service.ConditionalPutter.
func (s *Service) PutIf(ctx context.Context, u service.Upload) (fs.Object, error) {
	if s.newObject == nil {
		return nil, service.ErrNotSupported
	}
	item := s.itemPath(u.Path)
	header := http.Header{}
	cur, err := s.current(ctx, item)
	if err != nil {
		return nil, err
	}
	switch {
	case u.Base == "" && cur == nil:
		// New: conflictBehavior "fail" keeps it new.
	case u.Base == "" && cur.Folder == nil && cur.Size == 0:
		// An empty file where a new one goes: most likely the placeholder
		// OneDrive makes when an upload session starts, left by an upload
		// of ours that was cut off (the session lost, or the daemon
		// restarted). Replacing an empty file loses nothing; on
		// condition that it's still that one.
		if s.uploads.get(u.Path) == nil {
			s.log.Info("onedrive: replacing an empty file left by an upload", "path", u.Path)
		}
		header.Set("If-Match", cur.ETag)
	case u.Base == "", cur == nil, cur.Folder != nil, s.hashOf(cur) != u.Base:
		if sess := s.uploads.get(u.Path); sess != nil {
			s.cancel(sess)
		}
		return nil, service.ErrChanged
	default:
		header.Set("If-Match", cur.ETag)
	}
	if u.Size == 0 {
		// An upload session can't be empty: a simple upload, on the
		// same condition.
		q := ""
		if u.Base == "" {
			q = "?@microsoft.graph.conflictBehavior=fail"
		}
		if err := s.do(ctx, http.MethodPut, item+"/content"+q, header, emptyBody{}, nil); err != nil {
			return nil, uploadError(err)
		}
		o, err := s.newObject(ctx, u.Path)
		if err != nil {
			return nil, err
		}
		if err := o.SetModTime(ctx, u.MTime); err != nil {
			s.log.Warn("onedrive: setting an empty file's time", "path", u.Path, "err", err)
		}
		return o, nil
	}
	sess := s.uploads.get(u.Path)
	if sess != nil {
		why := ""
		switch {
		case u.Hash == "" || sess.hash != u.Hash || sess.size != u.Size:
			why = "the content changed"
		case sess.base != u.Base:
			why = "the version it replaces changed"
		case time.Until(sess.expires) < time.Minute:
			why = "the session expires"
		}
		if why != "" {
			s.log.Info("onedrive: starting an upload again", "path", u.Path, "why", why, "expires", sess.expires)
			s.cancel(sess)
			sess = nil
		}
	}
	pos := int64(0)
	if sess != nil {
		pos, err = s.position(ctx, sess)
		switch {
		case errors.Is(err, errSessionGone):
			s.log.Info("onedrive: can't resume an upload; starting again", "path", u.Path, "err", err)
			s.uploads.set(u.Path, nil)
			sess, pos = nil, 0
		case err != nil:
			// Kept: it resumes once OneDrive answers again.
			return nil, err
		default:
			s.log.Info("onedrive: resuming an upload", "path", u.Path, "at", pos, "of", u.Size)
		}
	}
	if sess == nil {
		var err error
		if sess, err = s.createSession(ctx, item, header, u); err != nil {
			return nil, err
		}
		s.log.Debug("onedrive: upload session", "path", u.Path, "size", u.Size, "expires", sess.expires)
		if u.Hash != "" {
			s.uploads.set(u.Path, sess)
		}
	}
	if err := s.sendFrom(ctx, sess, u, pos); err != nil {
		if errors.Is(err, service.ErrChanged) || errors.Is(err, errSessionGone) {
			s.uploads.set(u.Path, nil)
		}
		return nil, err
	}
	s.uploads.set(u.Path, nil)
	return s.newObject(ctx, u.Path)
}

// emptyBody is a request with no content.
type emptyBody struct{}

// itemPath is the API path of the item at p, relative to the drive.
func (s *Service) itemPath(p string) string {
	base := "/root"
	if s.rootFolder != "" {
		base = "/items/" + url.PathEscape(s.rootFolder)
	}
	full := strings.Trim(s.rootPath+"/"+s.enc.FromStandardPath(p), "/")
	segs := strings.Split(full, "/")
	for i, seg := range segs {
		segs[i] = url.PathEscape(seg)
	}
	return base + ":/" + strings.Join(segs, "/") + ":"
}

// current returns the item at item, or nil if there is none.
func (s *Service) current(ctx context.Context, item string) (*fileItem, error) {
	var it fileItem
	err := s.get(ctx, item+"?$select=eTag,size,file,folder", &it)
	var se *statusError
	if errors.As(err, &se) && se.status == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &it, nil
}

// hashOf is it's content hash as rclone gives it, for the Fs's hash type:
// the same conversion as rclone's, so it compares with the versions the
// listings recorded.
func (s *Service) hashOf(it *fileItem) string {
	if it.File == nil {
		return ""
	}
	h := it.File.Hashes
	switch s.hashType.String() {
	case "quickxor":
		b, err := base64.StdEncoding.DecodeString(h.QuickXorHash)
		if err != nil {
			return ""
		}
		return hex.EncodeToString(b)
	case hash.SHA1.String():
		return strings.ToLower(h.Sha1Hash)
	case hash.SHA256.String():
		return strings.ToLower(h.Sha256Hash)
	case hash.CRC32.String():
		return strings.ToLower(h.Crc32Hash)
	}
	return ""
}

// createSession starts an upload session for u, at item.
func (s *Service) createSession(ctx context.Context, item string, header http.Header, u service.Upload) (*session, error) {
	conflict := "replace"
	if header.Get("If-Match") == "" {
		conflict = "fail" // a new file
	}
	body := map[string]any{"item": map[string]any{
		"@microsoft.graph.conflictBehavior": conflict,
		"fileSystemInfo": map[string]any{
			"lastModifiedDateTime": u.MTime.UTC().Format(time.RFC3339Nano),
		},
	}}
	var resp api.CreateUploadResponse
	if err := s.do(ctx, http.MethodPost, item+"/createUploadSession", header, body, &resp); err != nil {
		return nil, uploadError(err)
	}
	sess := &session{
		url: resp.UploadURL, expires: time.Time(resp.ExpirationDateTime),
		size: u.Size, hash: u.Hash, base: u.Base,
	}
	if !preauthenticated(sess.url) {
		s.cancel(sess)
		return nil, service.ErrNotSupported
	}
	return sess, nil
}

// preauthenticated reports whether upload URL raw can be used without a
// token: OneDrive personal's are, and SharePoint's while they carry
// tempauth.
func preauthenticated(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" {
		return false
	}
	if u.Query().Has("tempauth") {
		return true
	}
	host := strings.ToLower(u.Hostname())
	for _, d := range sharePointDomains {
		if strings.HasSuffix(host, d) {
			return false
		}
	}
	return true
}

// errSessionGone is returned when OneDrive no longer knows a session.
var errSessionGone = errors.New("onedrive: the upload session is gone")

// position asks where session sess carries on.
func (s *Service) position(ctx context.Context, sess *session) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sess.url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := s.uploadClient.Do(req)
	if err != nil {
		return 0, err
	}
	var info api.UploadFragmentResponse
	if err := decode(resp, &info); err != nil {
		var se *statusError
		if errors.As(err, &se) && se.status == http.StatusNotFound {
			return 0, errSessionGone
		}
		return 0, err
	}
	if len(info.NextExpectedRanges) != 1 {
		return 0, fmt.Errorf("onedrive: upload session expects %v", info.NextExpectedRanges)
	}
	start, _, _ := strings.Cut(info.NextExpectedRanges[0], "-")
	return strconv.ParseInt(start, 10, 64)
}

// sendFrom sends u's content to session sess, from byte pos on.
func (s *Service) sendFrom(ctx context.Context, sess *session, u service.Upload, pos int64) error {
	if _, err := u.Content.Seek(pos, io.SeekStart); err != nil {
		return err
	}
	chunk := s.chunkSize
	for pos < u.Size {
		n := min(chunk, u.Size-pos)
		// Streamed, not buffered: reading the content is the outbox's sign
		// of progress, so it must go on while a fragment is sent. A failed
		// fragment isn't sent again here; the next try resumes.
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, sess.url, io.NopCloser(io.LimitReader(u.Content, n)))
		if err != nil {
			return err
		}
		req.ContentLength = n
		req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", pos, pos+n-1, u.Size))
		resp, err := s.uploadClient.Do(req)
		if err != nil {
			return err
		}
		var out json.RawMessage
		if err := decode(resp, &out); err != nil {
			if resp.StatusCode == http.StatusNotFound {
				return errSessionGone
			}
			return uploadError(err)
		}
		pos += n
		s.log.Debug("onedrive: fragment sent", "path", u.Path, "to", pos, "of", u.Size)
	}
	return nil
}

// cancel ends session sess on OneDrive, if it can, and forgets it.
func (s *Service) cancel(sess *session) {
	for p, cur := range s.uploads.all() {
		if cur == sess {
			s.uploads.set(p, nil)
		}
	}
	ctx, done := context.WithTimeout(context.Background(), 30*time.Second)
	defer done()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, sess.url, nil)
	if err != nil {
		return
	}
	if resp, err := s.uploadClient.Do(req); err == nil {
		resp.Body.Close()
	}
}

func (u *uploads) all() map[string]*session {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make(map[string]*session, len(u.sessions))
	for p, s := range u.sessions {
		out[p] = s
	}
	return out
}

// uploadError turns a refused condition into service.ErrChanged.
func uploadError(err error) error {
	var se *statusError
	if errors.As(err, &se) {
		switch {
		case se.status == http.StatusPreconditionFailed,
			se.status == http.StatusConflict && (se.code == "nameAlreadyExists" || se.code == "resourceModified"):
			return fmt.Errorf("%w (%v)", service.ErrChanged, err)
		}
	}
	return err
}

var _ service.QuotaReporter = (*Service)(nil)

// QuotaFull implements service.QuotaReporter: Graph answers 507
// quotaLimitReached, through rclone or through this package.
func (s *Service) QuotaFull(err error) bool {
	var ae *api.Error
	if errors.As(err, &ae) {
		return ae.ErrorInfo.Code == "quotaLimitReached" || ae.ErrorInfo.InnerError.Code == "quotaLimitReached"
	}
	var se *statusError
	if errors.As(err, &se) {
		return se.code == "quotaLimitReached" || se.status == http.StatusInsufficientStorage
	}
	return false
}
