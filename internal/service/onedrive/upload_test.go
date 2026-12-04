package onedrive

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/backend/onedrive/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/fstest/mockobject"

	"github.com/PaulTrampert/fetchmount/internal/service"
)

// fakeUploads is the part of Graph conditional uploads use: one folder's
// files by name, upload sessions and their URLs.
type fakeUploads struct {
	t        *testing.T
	srv      *httptest.Server
	mu       sync.Mutex
	files    map[string]*fakeFile
	sessions map[string]*fakeSession
	n        int
	// fail, if set, answers a request instead of the fake.
	fail func(w http.ResponseWriter, r *http.Request) bool
	// Every fragment's first byte, in order.
	fragments []int64
}

type fakeFile struct {
	content []byte
	etag    string
	mtime   string
}

type fakeSession struct {
	name, ifMatch string
	placeholder   string // the eTag of the empty file it made, as OneDrive personal does
	fail          bool   // conflictBehavior "fail"
	mtime         string
	got           []byte
}

func newFakeUploads(t *testing.T) (*fakeUploads, *Service) {
	f := &fakeUploads{t: t, files: map[string]*fakeFile{}, sessions: map[string]*fakeSession{}}
	f.srv = httptest.NewTLSServer(f)
	t.Cleanup(f.srv.Close)
	s := &Service{
		client: f.srv.Client(), uploadClient: f.srv.Client(), invalidate: func() {},
		drive: f.srv.URL + "/v1.0/drives/" + drive, driveID: drive, rootPath: "Profile",
		hashType: hash.SHA1, chunkSize: 4, log: slog.New(slog.DiscardHandler), uploads: &uploads{},
		newObject: func(ctx context.Context, p string) (fs.Object, error) {
			return mockobject.Object(p), nil
		},
	}
	return f, s
}

func (f *fakeUploads) set(name, content string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	f.files[name] = &fakeFile{content: []byte(content), etag: fmt.Sprintf(`"E%d"`, f.n)}
}

func (f *fakeUploads) content(name string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := f.files[name]; ok {
		return string(c.content), true
	}
	return "", false
}

func sha1Of(s string) string {
	h := sha1.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}

func writeError(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	fmt.Fprintf(w, `{"error":{"code":%q}}`, code)
}

func (f *fakeUploads) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if f.fail != nil && f.fail(w, r) {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	p := r.URL.Path
	if strings.HasPrefix(p, "/up/") {
		f.session(w, r, strings.TrimPrefix(p, "/up/"))
		return
	}
	rest, ok := strings.CutPrefix(p, "/v1.0/drives/"+drive+"/root:/Profile/")
	if !ok {
		f.t.Errorf("unexpected request %s %s", r.Method, p)
		http.NotFound(w, r)
		return
	}
	name, action, _ := strings.Cut(rest, ":")
	cur := f.files[name]
	switch {
	case r.Method == http.MethodGet && action == "":
		if cur == nil {
			writeError(w, http.StatusNotFound, "itemNotFound")
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"eTag": cur.etag, "size": len(cur.content), "file": map[string]any{
			"hashes": map[string]string{"sha1Hash": strings.ToUpper(sha1Of(string(cur.content)))}}})
	case r.Method == http.MethodPost && action == "/createUploadSession":
		var body struct {
			Item map[string]any `json:"item"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		s := &fakeSession{name: name, ifMatch: r.Header.Get("If-Match"), fail: body.Item["@microsoft.graph.conflictBehavior"] == "fail"}
		if fsi, ok := body.Item["fileSystemInfo"].(map[string]any); ok {
			s.mtime, _ = fsi["lastModifiedDateTime"].(string)
		}
		if s.ifMatch != "" && (cur == nil || cur.etag != s.ifMatch) {
			writeError(w, http.StatusPreconditionFailed, "resourceModified")
			return
		}
		if s.fail && cur != nil {
			writeError(w, http.StatusConflict, "nameAlreadyExists")
			return
		}
		f.n++
		id := strconv.Itoa(f.n)
		f.sessions[id] = s
		if cur == nil {
			f.n++
			s.placeholder = fmt.Sprintf(`"E%d"`, f.n)
			f.files[name] = &fakeFile{etag: s.placeholder}
		}
		json.NewEncoder(w).Encode(map[string]any{"uploadUrl": f.srv.URL + "/up/" + id,
			"expirationDateTime": time.Now().Add(time.Hour).UTC().Format(time.RFC3339), "nextExpectedRanges": []string{"0-"}})
	default:
		f.t.Errorf("unexpected request %s %s", r.Method, p)
		http.NotFound(w, r)
	}
}

func (f *fakeUploads) session(w http.ResponseWriter, r *http.Request, id string) {
	if r.Header.Get("Authorization") != "" {
		f.t.Errorf("a token was sent to the upload URL")
	}
	s := f.sessions[id]
	if s == nil {
		writeError(w, http.StatusNotFound, "itemNotFound")
		return
	}
	switch r.Method {
	case http.MethodDelete:
		delete(f.sessions, id)
		w.WriteHeader(http.StatusNoContent)
	case http.MethodGet:
		json.NewEncoder(w).Encode(map[string]any{"nextExpectedRanges": []string{fmt.Sprintf("%d-", len(s.got))}})
	case http.MethodPut:
		var start, end, total int64
		fmt.Sscanf(r.Header.Get("Content-Range"), "bytes %d-%d/%d", &start, &end, &total)
		b, _ := io.ReadAll(r.Body)
		if start != int64(len(s.got)) || int64(len(b)) != end-start+1 {
			writeError(w, http.StatusRequestedRangeNotSatisfiable, "invalidRange")
			return
		}
		f.fragments = append(f.fragments, start)
		s.got = append(s.got, b...)
		if int64(len(s.got)) < total {
			w.WriteHeader(http.StatusAccepted)
			json.NewEncoder(w).Encode(map[string]any{"nextExpectedRanges": []string{fmt.Sprintf("%d-", len(s.got))}})
			return
		}
		cur := f.files[s.name]
		if s.fail && cur != nil && cur.etag != s.placeholder {
			writeError(w, http.StatusConflict, "nameAlreadyExists")
			return
		}
		delete(f.sessions, id)
		f.n++
		f.files[s.name] = &fakeFile{content: s.got, etag: fmt.Sprintf(`"E%d"`, f.n), mtime: s.mtime}
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{}`))
	}
}

func upload(p, content, base string) service.Upload {
	return service.Upload{Path: p, Content: bytes.NewReader([]byte(content)), Size: int64(len(content)),
		MTime: time.Unix(1700000000, 0), Hash: sha1Of(content), Base: base}
}

func TestPutIfNewFile(t *testing.T) {
	f, s := newFakeUploads(t)
	ctx := context.Background()
	if _, err := s.PutIf(ctx, upload("new.txt", "hello world", "")); err != nil {
		t.Fatal(err)
	}
	if c, _ := f.content("new.txt"); c != "hello world" {
		t.Errorf("content %q", c)
	}
	if fr := f.fragments; len(fr) != 3 {
		t.Errorf("fragments at %v, want 3 of 4 bytes", fr)
	}
	if m := f.files["new.txt"].mtime; m != "2023-11-14T22:13:20Z" {
		t.Errorf("mtime %q", m)
	}
	// It's there now: a second new file of that name is a conflict.
	if _, err := s.PutIf(ctx, upload("new.txt", "other", "")); !errors.Is(err, service.ErrChanged) {
		t.Errorf("creating over a file: %v", err)
	}
	if c, _ := f.content("new.txt"); c != "hello world" {
		t.Errorf("content %q after the refused upload", c)
	}
}

func TestPutIfReplace(t *testing.T) {
	f, s := newFakeUploads(t)
	ctx := context.Background()
	f.set("a.txt", "v1")
	if _, err := s.PutIf(ctx, upload("a.txt", "v2 local", sha1Of("v1"))); err != nil {
		t.Fatal(err)
	}
	if c, _ := f.content("a.txt"); c != "v2 local" {
		t.Errorf("content %q", c)
	}
	// Based on v1, but OneDrive has v2: refused before any session.
	f.fragments = nil
	if _, err := s.PutIf(ctx, upload("a.txt", "v3", sha1Of("v1"))); !errors.Is(err, service.ErrChanged) {
		t.Errorf("stale base: %v", err)
	}
	// Changed between the look and the session: If-Match refuses it.
	f.fail = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost {
			f.set("a.txt", "theirs")
		}
		return false
	}
	if _, err := s.PutIf(ctx, upload("a.txt", "v3", sha1Of("v2 local"))); !errors.Is(err, service.ErrChanged) {
		t.Errorf("changed before the session: %v", err)
	}
	f.fail = nil
	// Gone meanwhile.
	if _, err := s.PutIf(ctx, upload("gone.txt", "x", sha1Of("v1"))); !errors.Is(err, service.ErrChanged) {
		t.Errorf("gone: %v", err)
	}
	if c, _ := f.content("a.txt"); c != "theirs" || len(f.fragments) != 0 {
		t.Errorf("content %q, fragments %v: a refused upload wrote", c, f.fragments)
	}
}

func TestPutIfResumes(t *testing.T) {
	f, s := newFakeUploads(t)
	ctx := context.Background()
	puts := 0
	f.fail = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/up/") {
			if puts++; puts == 3 {
				w.Header().Set("Retry-After", "1")
				writeError(w, http.StatusServiceUnavailable, "serviceNotAvailable")
				return true
			}
		}
		return false
	}
	content := "0123456789abcdefghij"
	_, err := s.PutIf(ctx, upload("big.bin", content, ""))
	var te *service.ThrottledError
	if !errors.As(err, &te) {
		t.Fatalf("first try: %v", err)
	}
	// The same content again: it carries on from byte 8.
	if _, err := s.PutIf(ctx, upload("big.bin", content, "")); err != nil {
		t.Fatal(err)
	}
	if c, _ := f.content("big.bin"); c != content {
		t.Errorf("content %q", c)
	}
	if want := []int64{0, 4, 8, 12, 16}; fmt.Sprint(f.fragments) != fmt.Sprint(want) {
		t.Errorf("fragments at %v, want %v", f.fragments, want)
	}

	// Different content of the same size: a new session, not a resume.
	f.fragments, puts = nil, 0
	if _, err := s.PutIf(ctx, upload("big2.bin", content, "")); err == nil {
		t.Fatal("no failure")
	}
	other := "ABCDEFGHIJKLMNOPQRST"
	if _, err := s.PutIf(ctx, upload("big2.bin", other, "")); err != nil {
		t.Fatal(err)
	}
	if c, _ := f.content("big2.bin"); c != other {
		t.Errorf("content %q: mixed two versions", c)
	}
	if len(f.sessions) != 0 {
		t.Errorf("%d sessions left open", len(f.sessions))
	}
}

func TestPreauthenticated(t *testing.T) {
	for u, want := range map[string]bool{
		"https://api.onedrive.com/rup/abc":                              true,
		"https://contoso.sharepoint.com/_api/v2.0/up?tempauth=x":        true,
		"https://contoso.sharepoint.com/_api/v2.0/up":                   false,
		"http://api.onedrive.com/rup/abc":                               false,
		"https://contoso-my.SharePoint.com/personal/x/_api/v2.0/up?a=b": false,
	} {
		if got := preauthenticated(u); got != want {
			t.Errorf("preauthenticated(%q) = %v", u, got)
		}
	}
}

// As checked against OneDrive personal (names.go).
func TestCheckName(t *testing.T) {
	for name, ok := range map[string]bool{
		"CON": false, "con.txt": false, "con.tar.gz": false, "nul": false, "COM0": false, "lpt9.log": false,
		"a_vti_b": false, "_vti_": false,
		"CONx": true, "xcon": true, "lpt1 .txt": true, "COM¹": true, ".lock": true, "desktop.ini": true,
		"forms": true, "~$x.docx": true, "report.docx": true,
	} {
		err := checkName(name)
		if (err == nil) != ok || (err != nil && !errors.Is(err, service.ErrNameNotAllowed)) {
			t.Errorf("checkName(%q) = %v", name, err)
		}
	}
	s := &Service{rootPath: "fetchmount-sandbox"}
	below := len(s.rootPath) + 1 // the root folder and its slash
	if got := s.MaxPath(); got != 364-below {
		t.Errorf("MaxPath = %d", got)
	}
	s.driveType = "business"
	if got := s.MaxPath(); got != 400-below {
		t.Errorf("business MaxPath = %d", got)
	}
}

// Cut off, then the session lost (a restart, or OneDrive forgot it): the
// placeholder its first try left is replaced, not taken for someone
// else's file. A network failure while asking where to resume keeps the
// session.
func TestPutIfAfterCutOff(t *testing.T) {
	f, s := newFakeUploads(t)
	ctx := context.Background()
	content := "0123456789abcdefghij"
	cut := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/up/") && len(f.fragments) == 2 {
			writeError(w, http.StatusServiceUnavailable, "serviceNotAvailable")
			return true
		}
		return false
	}
	f.fail = cut
	if _, err := s.PutIf(ctx, upload("new.bin", content, "")); err == nil {
		t.Fatal("no failure")
	}
	if c, ok := f.content("new.bin"); !ok || c != "" {
		t.Fatalf("no placeholder: %q, %v", c, ok)
	}
	// Still offline when it tries again: the session stays.
	f.fail = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/up/") {
			writeError(w, http.StatusBadGateway, "")
			return true
		}
		return false
	}
	if _, err := s.PutIf(ctx, upload("new.bin", content, "")); err == nil {
		t.Fatal("no failure while asking where to resume")
	}
	if s.uploads.get("new.bin") == nil {
		t.Fatal("the session was dropped")
	}
	// The daemon restarts: the session is gone, the placeholder isn't.
	s.uploads = &uploads{}
	f.fail = nil
	if _, err := s.PutIf(ctx, upload("new.bin", content, "")); err != nil {
		t.Fatalf("after a restart: %v", err)
	}
	if c, _ := f.content("new.bin"); c != content {
		t.Errorf("content %q", c)
	}
	// A file that isn't empty is someone else's.
	if _, err := s.PutIf(ctx, upload("new.bin", "mine", "")); !errors.Is(err, service.ErrChanged) {
		t.Errorf("over a file with content: %v", err)
	}
}

func TestQuotaFull(t *testing.T) {
	s := &Service{}
	var viaRclone api.Error
	viaRclone.ErrorInfo.Code = "quotaLimitReached"
	for err, want := range map[error]bool{
		fmt.Errorf("put: %w", &viaRclone):                                               true,
		&statusError{status: http.StatusInsufficientStorage, code: "quotaLimitReached"}: true,
		&statusError{status: http.StatusForbidden, code: "accessDenied"}:                false,
		errors.New("507 Insufficient Storage"):                                          false,
	} {
		if got := s.QuotaFull(err); got != want {
			t.Errorf("QuotaFull(%v) = %v", err, got)
		}
	}
}

// The daemon drops the Service when the remote goes offline and opens a
// new one when it's back: the sessions stay.
func TestSessionsOutliveTheService(t *testing.T) {
	a, b := sessionsFor("D\x00\x00root"), sessionsFor("D\x00\x00root")
	if a != b || a == sessionsFor("D\x00\x00other") {
		t.Error("sessions aren't shared by drive and root")
	}
}
