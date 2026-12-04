package remote

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/fs/fshttp"

	"github.com/PaulTrampert/fetchmount/internal/service"
)

// rclone's HTTP clients count the responses that ask to slow down.
func TestThrottledResponses(t *testing.T) {
	code := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) }))
	defer srv.Close()
	c := fshttp.NewClient(context.Background())
	get := func() {
		resp, err := c.Get(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	before := ThrottledResponses()
	get()
	code = http.StatusTooManyRequests
	get()
	code = http.StatusServiceUnavailable
	get()
	code = http.StatusForbidden
	get()
	if n := ThrottledResponses() - before; n != 2 {
		t.Errorf("counted %d throttled responses, want 2", n)
	}
}

func TestThrottleOf(t *testing.T) {
	for _, c := range []struct {
		err  error
		ok   bool
		wait time.Duration
	}{
		{nil, false, 0},
		{fmt.Errorf("x"), false, 0},
		{fmt.Errorf("feed: %w", &service.ThrottledError{RetryAfter: 7 * time.Second}), true, 7 * time.Second},
		{fserrors.NewErrorRetryAfter(time.Hour), true, time.Hour},
	} {
		d, ok := ThrottleOf(c.err)
		if ok != c.ok || d > c.wait || d < c.wait-time.Minute {
			t.Errorf("ThrottleOf(%v) = %v, %v", c.err, d, ok)
		}
	}
}
