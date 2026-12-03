package remote

import (
	"errors"
	"net/textproto"
	"strings"

	"golang.org/x/oauth2"
)

// IsAuthError reports whether err means the remote refused our credentials:
// an OAuth token that can't be refreshed (expired, revoked, or the client
// ID was deleted), a wrong password or key. Retrying won't help; the user
// has to sign in again or fix the settings (PLAN.md §14, M6).
//
// rclone and the libraries under it mostly flatten these into strings
// (lib/oauthutil formats the OAuth error with %s, for one), so most of the
// checks are on the text. Each marker is specific to an authentication
// failure; a plain 403 isn't one, since it can mean a single path is
// forbidden.
func IsAuthError(err error) bool {
	if err == nil {
		return false
	}
	var re *oauth2.RetrieveError
	if errors.As(err, &re) && re.Response != nil && (re.Response.StatusCode == 400 || re.Response.StatusCode == 401) {
		return true
	}
	var te *textproto.Error
	if errors.As(err, &te) && te.Code == 530 { // FTP: not logged in
		return true
	}
	msg := err.Error()
	for _, m := range authMarkers {
		if strings.Contains(msg, m) {
			return true
		}
	}
	return false
}

var authMarkers = []string{
	// lib/oauthutil: every fatal token error tells the user to reconnect
	// ("maybe token expired?", "empty token found", "no refresh token").
	`rclone config reconnect`,
	// lib/oauthutil, for invalid_client and friends.
	`if you're using your own client id/secret`,
	// golang.org/x/crypto/ssh (sftp): wrong password or key.
	`ssh: unable to authenticate`,
	// go-smb2: STATUS_LOGON_FAILURE.
	`The attempted logon is invalid`,
	// HTTP backends that put the status line in the error (webdav).
	`401 Unauthorized`,
	// FTP, when the reply has lost its type.
	`530 Login incorrect`,
}
