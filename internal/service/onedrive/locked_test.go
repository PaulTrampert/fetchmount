package onedrive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/rclone/rclone/backend/onedrive/api"
	"github.com/rclone/rclone/lib/encoder"
)

const (
	testCID   = "0A1B2C3D4E5F6071"
	vaultID   = "b!vaultdrive#01VAULT"
	listID    = "11111111-2222-3333-4444-555555555555"
	uniqueID  = "66666666-7777-8888-9999-aaaaaaaaaaaa"
	vaultSite = "https://my.microsoftpersonalcontent.com/personal/0a1b2c3d4e5f6071"
)

// graphErr is the error rclone's listing gives for a Graph error reply.
func graphErr(t *testing.T, body string) error {
	t.Helper()
	e := new(api.Error)
	if err := json.Unmarshal([]byte(body), e); err != nil {
		t.Fatal(err)
	}
	return fmt.Errorf("couldn't list files: %w", e)
}

func TestLocked(t *testing.T) {
	// As recorded in #48 and #51.
	refused := graphErr(t, `{"error":{"code":"invalidRequest","message":"ObjectHandle is Invalid","innerError":{"code":"invalidResourceId"}}}`)
	if got := refused.Error(); !strings.HasSuffix(got, "invalidRequest: invalidResourceId: ObjectHandle is Invalid") {
		t.Fatalf("the test's error reads %q", got)
	}
	personalDrive := &Service{driveID: testCID, driveType: "personal"}
	for _, c := range []struct {
		name string
		s    *Service
		id   string
		err  error
		want bool
	}{
		{"the Vault", personalDrive, vaultID, refused, true},
		{"a folder of the account's own", personalDrive, testCID + "#" + testCID + "!s01", refused, false},
		{"a folder shared from an old-style drive", personalDrive, "FEDCBA9876543210#X", refused, false},
		{"an ID without a drive", personalDrive, "b!vaultdrive", refused, false},
		{"no longer there", personalDrive, vaultID, graphErr(t, `{"error":{"code":"itemNotFound","message":"gone"}}`), false},
		{"no permission", personalDrive, vaultID, graphErr(t, `{"error":{"code":"accessDenied","message":"no"}}`), false},
		{"another invalid request", personalDrive, vaultID, graphErr(t, `{"error":{"code":"invalidRequest","message":"ObjectHandle is Invalid"}}`), false},
		{"the text without the structure", personalDrive, vaultID, errors.New("invalidRequest: invalidResourceId: ObjectHandle is Invalid"), false},
		{"a timeout", personalDrive, vaultID, context.DeadlineExceeded, false},
		{"OneDrive for Business", &Service{driveID: "b!own", driveType: "business"}, vaultID, refused, false},
	} {
		if got := c.s.Locked(c.id, c.err); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

func vaultItem(name, list, unique, site string) string {
	return fmt.Sprintf(`{"id":"%s!s0123","name":%q,"webUrl":"https://onedrive.live.com/?placeholder",
		"createdBy":{"application":{"displayName":"SharePoint App"}},
		"remoteItem":{"id":"01VAULT","folder":{"childCount":0},"parentReference":{"driveId":"b!vaultdrive","driveType":"personal"},
		"sharepointIds":{"listId":%q,"listItemUniqueId":%q,"siteId":"s","siteUrl":%q,"webId":"w"}}}`, testCID, name, list, unique, site)
}

func TestLockedURL(t *testing.T) {
	answers := map[string]string{
		"Personal Vault":  vaultItem("Personal Vault", listID, uniqueID, vaultSite),
		"Coffre-fort & é": vaultItem("Coffre-fort & é", listID, uniqueID, vaultSite+"/"),
		"Shared":          vaultItem("Shared", listID, uniqueID, "https://my.microsoftpersonalcontent.com/personal/fedcba9876543210"),
		"No site":         vaultItem("No site", listID, uniqueID, ""),
		"No list":         vaultItem("No list", "", uniqueID, vaultSite),
		"Odd ID":          vaultItem("Odd ID", listID, "x\",\"y", vaultSite),
		"No IDs":          `{"name":"No IDs","remoteItem":{"id":"01VAULT"}}`,
		"Plain":           `{"name":"Plain","webUrl":"https://onedrive.live.com/?id=1","folder":{}}`,
		"Empty":           `{}`,
	}
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)
		name, ok := strings.CutPrefix(r.URL.Path, "/v1.0/drives/"+testCID+"/root:/")
		if a := answers[name]; ok && a != "" {
			w.Write([]byte(a))
			return
		}
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"error":{"code":"itemNotFound","message":"The resource could not be found."}}`))
	}))
	defer srv.Close()
	svc := func(root, rootFolder string) *Service {
		return &Service{client: srv.Client(), invalidate: func() {}, api: srv.URL + "/v1.0",
			drive: srv.URL + "/v1.0/drives/" + testCID, driveID: testCID, driveType: "personal",
			rootPath: root, rootFolder: rootFolder, enc: encoder.MultiEncoder(encoder.Standard)}
	}
	ctx := context.Background()

	for _, name := range []string{"Personal Vault", "Coffre-fort & é"} {
		got, err := svc("", "").LockedURL(ctx, name)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if strings.ContainsAny(got, "+ ") {
			t.Errorf("%s: a space isn't %%20 in %s", name, got)
		}
		u, err := url.Parse(got)
		if err != nil || u.Scheme+"://"+u.Host+u.Path != "https://onedrive.live.com/my" || u.Fragment != "" {
			t.Errorf("%s: address %s, %v", name, got, err)
			continue
		}
		// The address #51 found to work.
		const home = "https://onedrive.live.com/personal/0a1b2c3d4e5f6071"
		want := `{"mp":{"webAbsoluteUrl":"` + home + `","listFullUrl":"` + home + `/Documents",` +
			`"rootFolder":"/personal/0a1b2c3d4e5f6071/Documents/` + name + `"},` +
			`"rsf":{"listId":"` + listID + `","siteUrl":"` + home + `","uniqueId":"` + uniqueID + `"}}`
		if q := u.Query(); len(q) != 1 || q.Get("remoteItem") != want {
			t.Errorf("%s: remoteItem =\n%s, want\n%s", name, q.Get("remoteItem"), want)
		}
	}

	// Anything but the answer #51 saw gives an error, never an address.
	for _, name := range []string{"Shared", "No site", "No list", "Odd ID", "No IDs", "Plain", "Empty", "Gone"} {
		if u, err := svc("", "").LockedURL(ctx, name); err == nil {
			t.Errorf("%s: %s, no error", name, u)
		}
	}
	// The Vault is at the top of the drive: elsewhere, nothing is asked.
	asked = nil
	for _, s := range []*Service{svc("Documents", ""), svc("", "FOLDER")} {
		if u, err := s.LockedURL(ctx, "Personal Vault"); !errors.Is(err, errNoLockedURL) {
			t.Errorf("not at the top: %q, %v", u, err)
		}
	}
	if u, err := svc("", "").LockedURL(ctx, "a/Personal Vault"); !errors.Is(err, errNoLockedURL) {
		t.Errorf("in a subfolder: %q, %v", u, err)
	}
	if len(asked) != 0 {
		t.Errorf("asked %v", asked)
	}
	if _, err := lockedURL("b!own", &lockedItem{Name: "x"}); !errors.Is(err, errNoLockedURL) {
		t.Errorf("not a personal drive: %v", err)
	}
}
