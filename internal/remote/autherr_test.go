package remote

import (
	"errors"
	"fmt"
	"net/http"
	"net/textproto"
	"testing"

	"golang.org/x/oauth2"
)

func TestIsAuthError(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{errors.New("dial tcp 10.0.0.1:22: connect: connection refused"), false},
		{errors.New("403 Forbidden"), false},
		{errors.New("context deadline exceeded"), false},
		// What lib/oauthutil makes of an expired or revoked refresh token.
		{fmt.Errorf(`remote "od:": %w`, fmt.Errorf("couldn't fetch token: %w",
			errors.New(`invalid_grant: maybe token expired? - try refreshing with "rclone config reconnect od:"`))), true},
		{errors.New(`empty token found - please run "rclone config reconnect gd:"`), true},
		{errors.New(`couldn't fetch token: invalid_client: if you're using your own client id/secret, make sure they're properly set up following the docs`), true},
		{&oauth2.RetrieveError{Response: &http.Response{StatusCode: 400}}, true},
		{&oauth2.RetrieveError{Response: &http.Response{StatusCode: 503}}, false},
		{errors.New("NewFs: couldn't connect SSH: ssh: handshake failed: ssh: unable to authenticate, attempted methods [none password], no supported methods remain"), true},
		{errors.New("response error: The attempted logon is invalid. This is either due to a bad username or authentication information."), true},
		{errors.New("Unauthorized: 401 Unauthorized"), true},
		{fmt.Errorf("NewFs: %w", &textproto.Error{Code: 530, Msg: "Login incorrect."}), true},
		{fmt.Errorf("NewFs: %w", &textproto.Error{Code: 550, Msg: "No such file."}), false},
	} {
		if got := IsAuthError(tc.err); got != tc.want {
			t.Errorf("IsAuthError(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}
