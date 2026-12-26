package nextcloud_test

import (
	"cmp"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/fs/config/obscure"

	"github.com/PaulTrampert/fetchmount/internal/remote"
	"github.com/PaulTrampert/fetchmount/internal/service/nextcloud"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

const (
	base = "/remote.php/dav/files/me" // the account's files; nextcloud needs this form
	mod  = "Tue, 19 Dec 2017 22:02:36 GMT"
	sha  = "F572D396FAE9206628714FB2CE00F72E94F2258F"
	md5  = "b1946ac92492d2347c6235b4d2611184"
	user = "me"
	pass = "s3cret-pass"
)

// item is one entry the fake server lists. props is raw XML, so replies can
// be as odd as real ones.
type item struct {
	href   string // as sent; "" makes it from name
	name   string
	dir    bool
	props  string // besides the resource type
	status string // default 200 OK
}

// server is a fake Nextcloud. Like the real ones it answers with only the
// properties asked for: those it doesn't have come in a second propstat
// with a 404.
type server struct {
	*httptest.Server
	dirs map[string][]item // by decoded path below base, without slashes at the ends

	mu   sync.Mutex
	reqs []*http.Request
	hook func(w http.ResponseWriter, r *http.Request) bool // answers instead, if true
}

func newServer(t *testing.T, dirs map[string][]item) *server {
	t.Helper()
	s := &server{dirs: dirs}
	s.Server = httptest.NewServer(s)
	t.Cleanup(s.Close)
	return s
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	s.reqs = append(s.reqs, r.Clone(context.Background()))
	hook := s.hook
	s.mu.Unlock()
	if hook != nil && hook(w, r) {
		return
	}
	dir := strings.Trim(strings.TrimPrefix(r.URL.Path, base), "/")
	items, ok := s.dirs[dir]
	if r.Method != "PROPFIND" || !ok || !strings.HasPrefix(r.URL.Path, base) {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `<d:error xmlns:d="DAV:" xmlns:s="http://sabredav.org/ns"><s:exception>Sabre\DAV\Exception\NotFound</s:exception><s:message>not here</s:message></d:error>`)
		return
	}
	w.WriteHeader(http.StatusMultiStatus)
	io.WriteString(w, `<?xml version="1.0"?><d:multistatus xmlns:d="DAV:" xmlns:s="http://sabredav.org/ns" xmlns:oc="http://owncloud.org/ns" xmlns:nc="http://nextcloud.org/ns">`)
	self := item{href: r.URL.EscapedPath(), dir: true, props: `<oc:fileid>1</oc:fileid><d:getetag>"self"</d:getetag>`}
	for _, it := range append([]item{self}, items...) {
		href := it.href
		if href == "" {
			href = (&url.URL{Path: strings.TrimSuffix(base+"/"+dir, "/") + "/" + it.name}).EscapedPath()
			if it.dir {
				href += "/"
			}
		}
		props := it.props
		for tag, el := range map[string]string{"getetag": "d:getetag", "fileid": "oc:fileid", "mount-type": "nc:mount-type"} {
			if !strings.Contains(string(body), tag) {
				props = without(props, el)
			}
		}
		typ := "<d:resourcetype/>"
		if it.dir {
			typ = "<d:resourcetype><d:collection/></d:resourcetype>"
		}
		fmt.Fprintf(w, `<d:response><d:href>%s</d:href><d:propstat><d:prop>%s%s</d:prop><d:status>HTTP/1.1 %s</d:status></d:propstat>`+
			`<d:propstat><d:prop><d:displayname/></d:prop><d:status>HTTP/1.1 404 Not Found</d:status></d:propstat></d:response>`,
			escape(href), typ, props, cmp.Or(it.status, "200 OK"))
	}
	io.WriteString(w, `</d:multistatus>`)
}

func (s *server) requests() []*http.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.reqs
	s.reqs = nil
	return out
}

func without(props, el string) string {
	i := strings.Index(props, "<"+el+">")
	if i < 0 {
		return props
	}
	end := "</" + el + ">"
	return props[:i] + props[strings.Index(props, end)+len(end):]
}

func escape(s string) string {
	var b strings.Builder
	xml.EscapeText(&b, []byte(s))
	return b.String()
}

func fileProps(size int, extra string) string {
	return fmt.Sprintf(`<d:getcontentlength>%d</d:getcontentlength><d:getlastmodified>%s</d:getlastmodified>%s`, size, mod, extra)
}

func ids(id string) string {
	return `<oc:fileid>` + id + `</oc:fileid><d:getetag>&quot;e` + id + `&quot;</d:getetag>`
}

// spec is a connection string for a webdav remote with opts, in rclone's
// form.
func spec(u, vendor, root string, opts map[string]string) string {
	b := ":webdav,vendor=" + vendor + ",url='" + u + "'"
	for _, k := range slices.Sorted(maps.Keys(opts)) {
		b += "," + k + "='" + strings.ReplaceAll(opts[k], "'", "''") + "'"
	}
	if _, ok := opts["pacer_min_sleep"]; !ok {
		b += ",pacer_min_sleep=1ms"
	}
	return b + ":" + root
}

// both opens spec, and returns it as the profile uses it and with rclone's
// own listing.
func both(t *testing.T, spec string) (ours, rclones *remote.Rclone) {
	t.Helper()
	r, err := remote.New(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if r.Service() == nil {
		t.Fatal("no service extension")
	}
	return r, remote.Wrap(r.Fs())
}

func sorted(es []store.Entry) []store.Entry {
	slices.SortFunc(es, func(a, b store.Entry) int { return strings.Compare(a.Name, b.Name) })
	return es
}

// same lists dir both ways, and fails unless they agree in all but what
// only ours has. It returns ours by name.
func same(t *testing.T, ours, rclones *remote.Rclone, dir string) map[string]store.Entry {
	t.Helper()
	ctx := context.Background()
	want, err := rclones.List(ctx, dir)
	if err != nil {
		t.Fatalf("rclone's List(%q): %v", dir, err)
	}
	got, err := ours.List(ctx, dir)
	if err != nil {
		t.Fatalf("List(%q): %v", dir, err)
	}
	out := map[string]store.Entry{}
	for i, e := range got {
		out[e.Name] = e
		got[i].RemoteID, got[i].ETag, got[i].External = "", "", false
	}
	if g, w := sorted(got), sorted(want); !reflect.DeepEqual(g, w) {
		t.Errorf("List(%q):\n got %+v\nwant %+v", dir, g, w)
	}
	return out
}

var awkward = []string{
	"plain.txt", "with space.txt", "100%.txt", "%41.txt", "a+b&c=d.txt", "q?.txt", "h#sh.txt",
	"semi;colon,comma.txt", "co:lon.txt", "quote'\"<>.txt", "back\\slash.txt", "ünï-日本-🎉.txt",
	"e\u0301.txt", " leading", "trailing ", "trailing.", ".hidden", "~tilde", "[b]{c}|d^`.txt", "...", "ctrl\x01\x7f.txt",
	"\uff0ffullwidth\uff1a.txt", "‛quoted.txt",
}

// tree is what the parity tests list: awkward names as files and folders,
// at the root and in a folder with an awkward name, and odd metadata.
func tree() map[string][]item {
	names := func() []item {
		var out []item
		for i, n := range awkward {
			out = append(out,
				item{name: n, props: fileProps(i, ids(fmt.Sprint("f", i))+`<oc:checksums><oc:checksum>SHA1:`+sha+` MD5:`+md5+` ADLER32:084b021f</oc:checksum></oc:checksums>`)},
				item{name: "dir " + n, dir: true, props: fileProps(0, ids(fmt.Sprint("d", i)))})
		}
		return out
	}
	odd := []item{
		{name: "no-props"},
		{name: "no-props-dir", dir: true},
		{name: "only-sha1", props: fileProps(1, `<oc:checksums><oc:checksum>SHA1:`+sha+`</oc:checksum></oc:checksums>`)},
		{name: "only-md5", props: fileProps(1, `<oc:checksums><oc:checksum>MD5:`+md5+`</oc:checksum></oc:checksums>`)},
		{name: "two-checksums", props: fileProps(1, `<oc:checksums><oc:checksum>MD5:`+md5+`</oc:checksum><oc:checksum>sha1:`+sha+`</oc:checksum></oc:checksums>`)},
		{name: "empty-checksum", props: fileProps(1, `<oc:checksums><oc:checksum/></oc:checksums>`)},
		{name: "unknown-size", props: `<d:getcontentlength>-1</d:getcontentlength>`},
		{name: "huge", props: `<d:getcontentlength>9007199254740993</d:getcontentlength>`},
		{name: "bad-time", props: `<d:getlastmodified>yesterday</d:getlastmodified>`},
		{name: "empty-time", props: `<d:getlastmodified/>`},
		{name: "rfc3339-time", props: `<d:getlastmodified>2020-02-03T04:05:06+01:00</d:getlastmodified>`},
		{name: "bad-time-dir", dir: true, props: `<d:getlastmodified>yesterday</d:getlastmodified>`},
		{name: "processing", status: "425 TOO EARLY", props: fileProps(1, ids("p"))},
		{name: "forbidden", status: "403 Forbidden", props: fileProps(1, ids("q"))},
		{name: "iscollection", props: `<d:iscollection>1</d:iscollection>`},
		{name: "shared", props: fileProps(1, ids("s")+`<oc:permissions>SRGDNVW</oc:permissions>`)},
		{name: "shared-dir", dir: true, props: fileProps(0, ids("sd")+`<oc:permissions>SRGDNVCK</oc:permissions>`)},
		{name: "mounted-dir", dir: true, props: fileProps(0, ids("md")+`<oc:permissions>RGDNVCKM</oc:permissions><nc:mount-type>external</nc:mount-type>`)},
		{name: "group-dir", dir: true, props: fileProps(0, ids("gd")+`<nc:mount-type>group</nc:mount-type>`)},
		{href: "relative.txt", props: fileProps(1, ids("r"))},
		{href: "/elsewhere/file.txt", props: fileProps(1, "")},
		{href: "http://other.invalid" + base + "/absolute.txt", props: fileProps(1, "")},
		{href: "%zz", props: fileProps(1, "")},
		{href: base + "/dir-without-slash", dir: true, props: fileProps(0, "")},
	}
	return map[string][]item{
		"":                              append(names(), odd...),
		"dir ünï-日本-🎉.txt":              names(),
		"dir 100%.txt":                  names(),
		"dir q?.txt":                    {{name: "in", props: fileProps(1, ids("in"))}},
		"dir co:lon.txt":                {{name: "in", props: fileProps(1, ids("in"))}},
		"dir plain.txt":                 {},
		"dir \uff0ffullwidth\uff1a.txt": {{name: "in", props: fileProps(1, ids("in"))}},
	}
}

// The heart of it: whatever the names, encoding and vendor, the listing is
// rclone's.
func TestSameAsRclone(t *testing.T) {
	encodings := map[string]string{
		"default": "",
		"windows": "Slash,LtGt,DoubleQuote,Colon,Question,Asterisk,Pipe,BackSlash,Ctl,RightSpace,RightPeriod,InvalidUtf8,Dot",
		"other":   "Slash,Percent,Hash,LeftSpace,LeftTilde,Del,Semicolon,SquareBracket,Dot",
	}
	for _, vendor := range []string{"nextcloud", "owncloud", "infinitescale"} {
		for enc, val := range encodings {
			for _, exclude := range []string{"", "owncloud_exclude_shares", "owncloud_exclude_mounts"} {
				t.Run(strings.Join([]string{vendor, enc, exclude}, "/"), func(t *testing.T) {
					s := newServer(t, tree())
					opts := map[string]string{"user": user, "pass": obscure.MustObscure(pass), "pacer_min_sleep": "100us"}
					if val != "" {
						opts["encoding"] = val
					}
					if exclude != "" {
						opts[exclude] = "true"
					}
					ours, rclones := both(t, spec(s.URL+base, vendor, "", opts))
					top := same(t, ours, rclones, "")
					if len(top) < 2*len(awkward) {
						t.Errorf("only %d entries", len(top))
					}
					if _, ok := top["shared"]; ok != (exclude != "owncloud_exclude_shares") {
						t.Errorf("shared listed: %v", ok)
					}
					if _, ok := top["mounted-dir"]; ok != (exclude != "owncloud_exclude_mounts") {
						t.Errorf("mounted-dir listed: %v", ok)
					}
					// Every folder the server has contents for, by the name
					// it was listed under.
					deeper := 0
					for name, e := range top {
						if e.Kind != store.KindDir {
							continue
						}
						if _, err := rclones.List(context.Background(), name); errors.Is(err, remote.ErrNotFound) {
							if _, err := ours.List(context.Background(), name); !errors.Is(err, remote.ErrNotFound) {
								t.Errorf("List(%q) = %v, want not found", name, err)
							}
							continue
						}
						same(t, ours, rclones, name)
						deeper++
					}
					// (With an encoding, rclone can't open a folder whose name
					// has a full-width slash.)
					if deeper < 4 {
						t.Errorf("only %d folders listed", deeper)
					}
				})
			}
		}
	}
}

// A profile can be a folder of the account, and the URL can go below it too.
func TestSameAsRcloneBelowRoot(t *testing.T) {
	s := newServer(t, map[string][]item{
		"My Döcs":         {{name: "sub:1", dir: true, props: fileProps(0, ids("1"))}, {name: "a b", props: fileProps(2, ids("2"))}},
		"My Döcs/sub:1":   {{name: "c%d", props: fileProps(3, ids("3"))}},
		"My Döcs/sub:1/x": {},
	})
	for _, tc := range []struct{ url, root string }{
		{base, "My Döcs"}, {base + "/", "/My Döcs/"}, {base + "/My%20D%C3%B6cs", ""},
	} {
		ours, rclones := both(t, spec(s.URL+tc.url, "nextcloud", tc.root, nil))
		if es := same(t, ours, rclones, ""); es["sub:1"].RemoteID != "1" || es["a b"].RemoteID != "2" {
			t.Errorf("%+v: %+v", tc, es)
		}
		if es := same(t, ours, rclones, "sub:1"); es["c%d"].RemoteID != "3" {
			t.Errorf("%+v: %+v", tc, es)
		}
	}
}

func TestIDsAndETags(t *testing.T) {
	s := newServer(t, tree())
	ours, _ := both(t, spec(s.URL+base, "nextcloud", "", nil))
	s.requests()
	es, err := ours.List(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if n := len(s.requests()); n != 1 {
		t.Errorf("a listing took %d requests", n)
	}
	got := map[string]store.Entry{}
	for _, e := range es {
		got[e.Name] = store.Entry{RemoteID: e.RemoteID, ETag: e.ETag, External: e.External}
	}
	for name, want := range map[string]store.Entry{
		"plain.txt":     {RemoteID: "f0"}, // a file's ETag isn't kept
		"dir plain.txt": {RemoteID: "d0", ETag: `"ed0"`},
		"mounted-dir":   {RemoteID: "md", ETag: `"emd"`, External: true},
		"group-dir":     {RemoteID: "gd", ETag: `"egd"`},
		"no-props-dir":  {},
	} {
		if !reflect.DeepEqual(got[name], want) {
			t.Errorf("%s: %+v, want %+v", name, got[name], want)
		}
	}
}

// ownCloud 10 tells external storage by the M in its permissions, which on
// Nextcloud a group folder has too. Such folders change without a new ETag.
func TestExternalStorage(t *testing.T) {
	mounted := func(name, extra string) item {
		return item{name: name, dir: true, props: fileProps(0, ids(name)+`<oc:permissions>RGDNVCKM</oc:permissions>`+extra)}
	}
	s := newServer(t, map[string][]item{"": {
		mounted("mounted", ""), mounted("group", "<nc:mount-type>group</nc:mount-type>"),
		mounted("external", "<nc:mount-type>external</nc:mount-type>"),
		{name: "plain", dir: true, props: fileProps(0, ids("plain")+`<oc:permissions>RDNVCK</oc:permissions>`)},
	}})
	for vendor, want := range map[string][]string{
		"nextcloud": {"external"}, "infinitescale": {"external"}, "owncloud": {"external", "group", "mounted"},
	} {
		ours, _ := both(t, spec(s.URL+base, vendor, "", nil))
		es, err := ours.List(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, e := range sorted(es) {
			if e.External {
				got = append(got, e.Name)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: external storage %v, want %v", vendor, got, want)
		}
		if !ours.Traits().FolderETags {
			t.Errorf("%s: not polled by folder ETag", vendor)
		}
	}
}

func TestOtherSetupsAreLeftToRclone(t *testing.T) {
	s := newServer(t, tree())
	for name, sp := range map[string]string{
		"other vendor":    spec(s.URL+base, "other", "", nil),
		"fastmail":        spec(s.URL+base, "fastmail", "", nil),
		"no vendor":       ":webdav,url='" + s.URL + base + "':",
		"override":        spec(s.URL+base, "nextcloud", "", map[string]string{"override.timeout": "1m"}),
		"another backend": t.TempDir(),
	} {
		r, err := remote.New(context.Background(), sp)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if r.Service() != nil {
			t.Errorf("%s: has extension %s", name, r.Service().Name())
		}
	}
}

// header is what a request to the server carried, less what differs by
// design: the length of the body.
func header(r *http.Request) http.Header {
	h := r.Header.Clone()
	h.Del("Content-Length")
	h.Set("Method", r.Method)
	h.Set("Path", r.URL.EscapedPath())
	return h
}

// Requests carry the credentials and headers rclone's do, on the server
// itself and across redirects.
func TestRequestsAreRclones(t *testing.T) {
	script := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho from-command\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	basic := map[string]string{"user": user, "pass": obscure.MustObscure(pass)}
	with := func(kv ...string) map[string]string {
		m := maps.Clone(basic)
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	for name, opts := range map[string]map[string]string{
		"anonymous":      nil,
		"password":       basic,
		"token":          {"bearer_token": "tok"},
		"password first": with("bearer_token", "tok"),
		"command":        {"bearer_token_command": script},
		"headers":        with("headers", `X-Key,k1,Cookie,"a=b"`),
		"own headers":    with("headers", "Referer,me,Authorization,Custom z"),
		"auth redirect":  with("auth_redirect", "true", "headers", "X-Key,k1"),
	} {
		for _, code := range []int{0, 301, 302, 307, 308} {
			for _, crossHost := range []bool{false, true} {
				if code == 0 && crossHost {
					continue
				}
				t.Run(fmt.Sprintf("%s/%d/%v", name, code, crossHost), func(t *testing.T) {
					target := newServer(t, tree())
					s := newServer(t, tree())
					to := target.URL // same host name, another port
					if crossHost {
						to = strings.Replace(to, "127.0.0.1", "localhost", 1)
					}
					if code != 0 {
						s.hook = func(w http.ResponseWriter, r *http.Request) bool {
							http.Redirect(w, r, to+r.URL.EscapedPath(), code)
							return true
						}
					}
					ours, rclones := both(t, spec(s.URL+base, "nextcloud", "", opts))
					list := func(r *remote.Rclone) (seen []http.Header, err error) {
						s.requests()
						target.requests()
						_, err = r.List(context.Background(), "")
						for _, q := range append(s.requests(), target.requests()...) {
							seen = append(seen, header(q))
						}
						return seen, err
					}
					want, werr := list(rclones)
					got, gerr := list(ours)
					if (werr == nil) != (gerr == nil) || !reflect.DeepEqual(got, want) {
						t.Errorf("requests\n got %v (%v)\nwant %v (%v)", got, gerr, want, werr)
					}
					if crossHost && opts["auth_redirect"] == "" {
						for _, h := range got[1:] {
							if h.Get("Authorization") != "" || h.Get("X-Key") != "" || h.Get("Cookie") != "" {
								t.Errorf("credentials sent to another host: %v", h)
							}
						}
					}
				})
			}
		}
	}
}

// A user and password in the URL aren't passed on in the Referer header.
func TestRefererHasNoPassword(t *testing.T) {
	target := newServer(t, tree())
	s := newServer(t, tree())
	s.hook = func(w http.ResponseWriter, r *http.Request) bool {
		http.Redirect(w, r, strings.Replace(target.URL, "127.0.0.1", "localhost", 1)+r.URL.EscapedPath(), 307)
		return true
	}
	u := strings.Replace(s.URL, "://", "://"+user+":"+pass+"@", 1)
	ours, _ := both(t, spec(u+base, "nextcloud", "", nil))
	s.requests()
	if _, err := ours.List(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if u, p, _ := s.requests()[0].BasicAuth(); u != user || p != pass {
		t.Errorf("signed in as %q", u)
	}
	for _, r := range target.requests() {
		if h := fmt.Sprint(r.Header); strings.Contains(h, pass) || r.Header.Get("Authorization") != "" {
			t.Errorf("credentials sent to another host: %v", h)
		}
	}
}

func TestUnixSocket(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "s")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	s := &server{dirs: tree()}
	hs := &http.Server{Handler: s}
	go hs.Serve(l)
	defer hs.Close()
	ours, rclones := both(t, spec("http://cloud.invalid"+base, "nextcloud", "", map[string]string{"unix_socket": sock}))
	if es := same(t, ours, rclones, ""); es["plain.txt"].RemoteID != "f0" {
		t.Errorf("%+v", es["plain.txt"])
	}
}

// Nextcloud's public shares need a header of their own.
func TestPublicShare(t *testing.T) {
	const share = "/public.php/dav/files/tok"
	s := newServer(t, nil)
	s.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("X-Requested-With") != "XMLHttpRequest" {
			w.WriteHeader(http.StatusUnauthorized)
			return true
		}
		w.WriteHeader(http.StatusMultiStatus)
		fmt.Fprintf(w, `<d:multistatus xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns"><d:response><d:href>%s/a</d:href><d:propstat><d:prop><oc:fileid>7</oc:fileid></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`, share)
		return true
	}
	ours, _ := both(t, spec(s.URL+share, "nextcloud", "", nil))
	es, err := ours.List(context.Background(), "")
	if err != nil || len(es) != 1 || es[0].RemoteID != "7" {
		t.Errorf("%+v, %v", es, err)
	}
}

// An expired token is renewed by running the command again, once per
// expiry, however many listings find out.
func TestTokenCommandRenews(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "token")
	if err := os.WriteFile(script, []byte(`#!/bin/sh
echo run >> "`+dir+`/runs"
cat "`+dir+`/token.txt"
`), 0o755); err != nil {
		t.Fatal(err)
	}
	setToken := func(v string) {
		if err := os.WriteFile(filepath.Join(dir, "token.txt"), []byte(v+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runs := func() int {
		b, _ := os.ReadFile(filepath.Join(dir, "runs"))
		os.Remove(filepath.Join(dir, "runs"))
		return strings.Count(string(b), "run")
	}
	var mu sync.Mutex
	valid := "one"
	s := newServer(t, tree())
	s.hook = func(w http.ResponseWriter, r *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+valid {
			w.WriteHeader(http.StatusUnauthorized)
			return true
		}
		return false
	}
	setToken("one")
	ours, _ := both(t, spec(s.URL+base, "nextcloud", "", map[string]string{"bearer_token_command": script}))
	if _, err := ours.List(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	runs()
	mu.Lock()
	valid = "two"
	mu.Unlock()
	setToken("two")
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if _, err := ours.List(context.Background(), ""); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := runs(); n != 1 {
		t.Errorf("the command ran %d times", n)
	}
}

// Failures come out as rclone's do, so the daemon tells a refusal, a
// sign-in problem and a missing folder apart as before.
func TestErrors(t *testing.T) {
	answer := func(code int, body string) func(http.ResponseWriter, *http.Request) bool {
		return func(w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(code)
			io.WriteString(w, body)
			return true
		}
	}
	for name, hook := range map[string]func(http.ResponseWriter, *http.Request) bool{
		"404":     answer(404, ""),
		"401":     answer(401, "<d:error xmlns:d='DAV:' xmlns:s='http://sabredav.org/ns'><s:message>No</s:message></d:error>"),
		"403":     answer(403, "plain text"),
		"not XML": answer(207, "<d:multi"),
		// ownCloud 10.16's reply for a folder that doesn't exist.
		"ownCloud not found": answer(207, `<?xml version="1.0"?><d:multistatus xmlns:d="DAV:"><?xml version="1.0"?><d:error xmlns:d="DAV:" xmlns:s="http://sabredav.org/ns"><s:exception>Sabre\DAV\Exception\NotFound</s:exception></d:error>`),
	} {
		t.Run(name, func(t *testing.T) {
			s := newServer(t, nil)
			s.hook = hook
			ours, rclones := both(t, spec(s.URL+base, "owncloud", "", map[string]string{"user": user, "pass": obscure.MustObscure(pass)}))
			_, want := rclones.List(context.Background(), "d")
			_, got := ours.List(context.Background(), "d")
			if want == nil || got == nil || got.Error() != want.Error() {
				t.Fatalf("got %v, want %v", got, want)
			}
			if errors.Is(got, remote.ErrNotFound) != errors.Is(want, remote.ErrNotFound) ||
				remote.IsRefusal(got) != remote.IsRefusal(want) || remote.IsAuthError(got) != remote.IsAuthError(want) {
				t.Errorf("%v is classified unlike rclone's", got)
			}
		})
	}
}

// A busy server is asked again, as rclone does.
func TestRetries(t *testing.T) {
	s := newServer(t, tree())
	ours, _ := both(t, spec(s.URL+base, "nextcloud", "", nil))
	n := 0
	s.hook = func(w http.ResponseWriter, _ *http.Request) bool {
		if n++; n <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
		return false
	}
	if es, err := ours.List(context.Background(), ""); err != nil || len(es) == 0 {
		t.Errorf("%d entries, %v", len(es), err)
	}
	if n != 3 {
		t.Errorf("%d requests", n)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if _, err := ours.List(ctx, ""); !errors.Is(err, context.Canceled) || time.Since(start) > 5*time.Second {
		t.Errorf("cancelled: %v after %v", err, time.Since(start))
	}
}

// Credentials never get into an error's text.
func TestErrorsHoldNoCredentials(t *testing.T) {
	dead := httptest.NewServer(nil)
	dead.Close()
	bad := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(bad, []byte("#!/bin/sh\nif [ -e "+bad+".ran ]; then echo "+pass+" >&2; exit 1; fi\ntouch "+bad+".ran; echo tok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	withPass := strings.Replace(dead.URL, "://", "://"+user+":"+pass+"@", 1)
	for name, sp := range map[string]string{
		"password": spec(dead.URL+base, "nextcloud", "", map[string]string{"user": user, "pass": obscure.MustObscure(pass)}),
		"in URL":   spec(withPass+base, "nextcloud", "", nil),
		"token":    spec(dead.URL+base, "nextcloud", "", map[string]string{"bearer_token": pass}),
		"headers":  spec(dead.URL+base, "nextcloud", "", map[string]string{"headers": "X-Key," + pass}),
		// rclone runs the command first, and it works; then it fails.
		"command": spec(dead.URL+base, "nextcloud", "", map[string]string{"bearer_token_command": bad + " " + pass}),
	} {
		ours, _ := both(t, sp)
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		_, err := ours.List(ctx, "")
		cancel()
		if err == nil || strings.Contains(err.Error(), pass) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestName(t *testing.T) {
	s := newServer(t, nil)
	ours, _ := both(t, spec(s.URL+base, "infinitescale", "", nil))
	if ours.Service().Name() != nextcloud.Name {
		t.Errorf("name %q", ours.Service().Name())
	}
}
