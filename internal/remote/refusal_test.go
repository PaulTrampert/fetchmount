package remote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"net/url"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/pkg/sftp"
	odapi "github.com/rclone/rclone/backend/onedrive/api"
	webdavapi "github.com/rclone/rclone/backend/webdav/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/fserrors"
	"google.golang.org/api/googleapi"

	"github.com/PaulTrampert/fetchmount/internal/service"
)

func graphErr(code, inner, msg string) error {
	e := &odapi.Error{}
	e.ErrorInfo.Code, e.ErrorInfo.InnerError.Code, e.ErrorInfo.Message = code, inner, msg
	return e
}

type statusErr int

func (e statusErr) Error() string   { return fmt.Sprintf("status %d", int(e)) }
func (e statusErr) HTTPStatus() int { return int(e) }

func TestIsRefusal(t *testing.T) {
	timeout := &url.Error{Op: "Get", URL: "https://example.com", Err: &net.OpError{Op: "dial", Err: os.ErrDeadlineExceeded}}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"unknown", errors.New("something went wrong"), false},
		{"cancelled", fmt.Errorf("list: %w", context.Canceled), false},
		{"deadline", fmt.Errorf("list: %w", context.DeadlineExceeded), false},
		{"timeout", timeout, false},
		{"refused", &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}, false},
		{"unreachable", &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ENETUNREACH)}, false},
		{"dns", &net.DNSError{Err: "no such host", Name: "example.com", IsNotFound: true}, false},
		{"unexpected EOF", fmt.Errorf("read: %w", io.ErrUnexpectedEOF), false},
		{"retry error", fserrors.RetryError(errors.New("try again")), false},
		{"throttled", &service.ThrottledError{RetryAfter: time.Second}, false},
		{"auth", errors.New(`couldn't fetch token: maybe token expired? - try refreshing with "rclone config reconnect od:"`), false},

		{"not found", fmt.Errorf("%w: d", ErrNotFound), true},
		{"dir not found", fs.ErrorDirNotFound, true},
		{"object not found", fs.ErrorObjectNotFound, true},

		// What rclone's OneDrive backend returned for the Personal Vault.
		{"onedrive vault", fmt.Errorf("couldn't list files: %w",
			graphErr("invalidRequest", "invalidResourceId", "ObjectHandle is Invalid")), true},
		{"onedrive forbidden", graphErr("accessDenied", "", "Access denied"), true},
		{"onedrive status line 403", graphErr("403 Forbidden", "", ""), true},
		{"onedrive 500", graphErr("generalException", "", "General exception"), false},
		{"onedrive 503", graphErr("serviceNotAvailable", "", ""), false},
		{"onedrive status line 502", graphErr("502 Bad Gateway", "", ""), false},
		{"onedrive 401", graphErr("unauthenticated", "", ""), false},
		{"onedrive 429", graphErr("activityLimitReached", "", ""), false},

		{"webdav 403", fmt.Errorf("couldn't list files: %w", &webdavapi.Error{Status: "403 Forbidden", StatusCode: 403}), true},
		{"webdav 400", &webdavapi.Error{Status: "400 Bad Request", StatusCode: 400}, true},
		{"webdav 401", &webdavapi.Error{Status: "401 Unauthorized", StatusCode: 401}, false},
		{"webdav 408", &webdavapi.Error{Status: "408 Request Timeout", StatusCode: 408}, false},
		{"webdav 502", &webdavapi.Error{Status: "502 Bad Gateway", StatusCode: 502}, false},

		{"drive 403", fmt.Errorf("couldn't list directory: %w", &googleapi.Error{Code: 403,
			Errors: []googleapi.ErrorItem{{Reason: "insufficientFilePermissions"}}}), true},
		{"drive 404", &googleapi.Error{Code: 404}, true},
		{"drive rate limit", &googleapi.Error{Code: 403, Errors: []googleapi.ErrorItem{{Reason: "userRateLimitExceeded"}}}, false},
		{"drive 500", &googleapi.Error{Code: 500}, false},

		{"service 403", fmt.Errorf("upload: %w", statusErr(403)), true},
		{"service 503", statusErr(503), false},

		{"sftp permission", fmt.Errorf(`error listing "d": %w`, &sftp.StatusError{Code: 3}), true},
		{"sftp failure", &sftp.StatusError{Code: 4}, true},
		{"sftp connection lost", fmt.Errorf(`error listing "d": %w`, sftp.ErrSSHFxConnectionLost), false},

		{"ftp 550", &textproto.Error{Code: 550, Msg: "No such file."}, true},
		{"ftp 421", &textproto.Error{Code: 421, Msg: "Service not available"}, false},
		{"ftp 530", &textproto.Error{Code: 530, Msg: "Login incorrect."}, false},
	} {
		if got := IsRefusal(tc.err); got != tc.want {
			t.Errorf("%s: IsRefusal(%v) = %v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
}
