package remote

import (
	"context"
	"errors"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"

	"github.com/pkg/sftp"
	odapi "github.com/rclone/rclone/backend/onedrive/api"
	webdavapi "github.com/rclone/rclone/backend/webdav/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/fserrors"
	"google.golang.org/api/googleapi"
)

// IsRefusal reports whether err is the remote's answer to one request,
// refusing it for that item: it doesn't exist, it is forbidden, the
// service won't handle it (OneDrive's Personal Vault answers a listing
// with "invalidRequest: invalidResourceId"), … The request reached the
// service and it replied, so the error proves the remote is reachable and
// says nothing against it (issue #49).
//
// Only errors whose structure shows a reply count: rclone's not-found
// errors, an HTTP status (Google Drive, WebDAV, the service extensions),
// a Microsoft Graph error code (OneDrive), an SFTP status, an FTP
// permanent reply. Anything rclone classifies as worth retrying (a
// timeout, a reset or closed connection, an unexpected EOF), a 5xx, a
// throttle and a refused sign-in are not refusals; neither is an error
// this doesn't recognise, so it stays a possible connectivity failure.
// Message text is not matched: a misread network failure would make the
// monitor think a remote that is gone is answering.
func IsRefusal(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if IsAuthError(err) || fserrors.ShouldRetry(err) || fserrors.IsRetryError(err) {
		return false
	}
	if _, ok := ThrottleOf(err); ok {
		return false
	}
	if errors.Is(err, ErrNotFound) || errors.Is(err, fs.ErrorDirNotFound) || errors.Is(err, fs.ErrorObjectNotFound) {
		return true
	}
	if code, ok := httpStatus(err); ok {
		return refusedStatus(code)
	}
	var ge *googleapi.Error
	if errors.As(err, &ge) {
		if ge.Code == http.StatusForbidden {
			// Drive asks to slow down with a 403 and a reason; rclone
			// retries those and returns the last one if it gives up.
			for _, e := range ge.Errors {
				if r := strings.ToLower(e.Reason); strings.HasSuffix(r, "ratelimitexceeded") || r == "dailylimitexceeded" {
					return false
				}
			}
		}
		return refusedStatus(ge.Code)
	}
	var oe *odapi.Error
	if errors.As(err, &oe) {
		return refusedGraph(oe.ErrorInfo.Code)
	}
	var se *sftp.StatusError
	if errors.As(err, &se) {
		// The server's status for one request. "No connection" and
		// "connection lost" are made up by the client when it has none.
		const noConnection, connectionLost = 6, 7
		return se.Code != noConnection && se.Code != connectionLost
	}
	var te *textproto.Error
	if errors.As(err, &te) {
		// FTP: 5xx is a permanent negative reply (no such file, no
		// permission, …); 4xx is transient (service not available, can't
		// open a data connection). 530 is the sign-in, caught above.
		return te.Code >= 500 && te.Code < 600
	}
	return false
}

// statusCoder is an error that carries the HTTP status of the reply it
// came from: the service extensions' errors.
type statusCoder interface{ HTTPStatus() int }

// httpStatus returns the HTTP status of the reply err came from, for error
// types that keep a plain status code.
func httpStatus(err error) (int, bool) {
	var sc statusCoder
	if errors.As(err, &sc) {
		return sc.HTTPStatus(), true
	}
	var we *webdavapi.Error
	if errors.As(err, &we) && we.StatusCode != 0 {
		return we.StatusCode, true
	}
	return 0, false
}

// refusedStatus reports whether an HTTP status refuses the request itself.
// 5xx is the service failing, and 401 (sign-in), 407 (proxy sign-in), 408
// (request timeout) and 429 (throttling) are about the connection or the
// client as a whole, not the item.
func refusedStatus(code int) bool {
	switch code {
	case http.StatusUnauthorized, http.StatusProxyAuthRequired, http.StatusRequestTimeout, http.StatusTooManyRequests:
		return false
	}
	return code >= 400 && code < 500
}

// refusedGraph reports whether a Microsoft Graph error code refuses one
// item. rclone's OneDrive errors don't keep the HTTP status: they carry
// Graph's code, or the status line ("403 Forbidden") when the reply had
// no body. The codes are Graph's documented ones that are about the item
// or the request; generalException (500), serviceNotAvailable (503),
// activityLimitReached (429) and unauthenticated (401) are not refusals.
func refusedGraph(code string) bool {
	if n, err := strconv.Atoi(strings.SplitN(code, " ", 2)[0]); err == nil {
		return refusedStatus(n)
	}
	switch strings.ToLower(code) {
	case "accessdenied", "invalidrange", "invalidrequest", "itemnotfound", "malwaredetected",
		"namealreadyexists", "notallowed", "notsupported", "resourcemodified", "quotalimitreached":
		return true
	}
	return false
}
