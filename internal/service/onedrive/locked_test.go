package onedrive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rclone/rclone/backend/onedrive/api"
)

const (
	testCID = "0A1B2C3D4E5F6071"
	vaultID = "b!vaultdrive#01VAULT"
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

// A locked folder is opened from the page of the drive's top, also when the
// profile syncs a folder below it.
func TestLockedURL(t *testing.T) {
	answer := `{"webUrl":"https://onedrive.live.com/?id=root"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1.0/drives/"+testCID+"/root" {
			t.Errorf("asked for %s", r.URL.Path)
		}
		w.Write([]byte(answer))
	}))
	defer srv.Close()
	for _, s := range []*Service{{}, {rootPath: "Documents/Work"}, {rootFolder: "FOLDER"}} {
		s.client, s.invalidate, s.drive = srv.Client(), func() {}, srv.URL+"/v1.0/drives/"+testCID
		if u, err := s.LockedURL(context.Background()); err != nil || u != "https://onedrive.live.com/?id=root" {
			t.Errorf("root %q %q: %q, %v", s.rootPath, s.rootFolder, u, err)
		}
	}
	answer = `{}`
	s := &Service{client: srv.Client(), invalidate: func() {}, drive: srv.URL + "/v1.0/drives/" + testCID}
	if u, err := s.LockedURL(context.Background()); err == nil {
		t.Errorf("no address: %q, no error", u)
	}
}
