package remote

import (
	"errors"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/fs/fshttp"

	"github.com/PaulTrampert/fetchmount/internal/service"
)

// Throttling (PLAN.md M7b). When a service answers 429 or 503, rclone
// waits as it was asked and tries again, inside the call, without telling
// anyone: to its caller the call just goes quiet. rclone's HTTP transport
// counts every response by status code, if it's given somewhere to count
// before its first request; that count is how the daemon notices.

var responses = fshttp.NewMetrics("fetchmount")

func init() {
	// Before any rclone HTTP client exists: each transport takes
	// DefaultMetrics when it is made.
	fshttp.DefaultMetrics = responses
}

// ThrottledResponses returns how many HTTP responses rclone (or a service
// extension using rclone's transport) has had that ask to slow down: 429
// and 503. Only its growth means anything.
func ThrottledResponses() uint64 {
	ch := make(chan prometheus.Metric, 64)
	go func() {
		responses.StatusCode.Collect(ch)
		close(ch)
	}()
	var n uint64
	for m := range ch {
		var d dto.Metric
		if m.Write(&d) != nil || d.Counter == nil {
			continue
		}
		for _, l := range d.Label {
			if l.GetName() == "code" && (l.GetValue() == "429" || l.GetValue() == "503") {
				n += uint64(d.Counter.GetValue())
			}
		}
	}
	return n
}

// ThrottleOf tells an error that means "slow down" apart (a service's
// ThrottledError, or rclone giving up while asked to wait), with how long
// the remote asked to wait (0 if it didn't say).
func ThrottleOf(err error) (time.Duration, bool) {
	if err == nil {
		return 0, false
	}
	var te *service.ThrottledError
	if errors.As(err, &te) {
		return te.RetryAfter, true
	}
	if fserrors.IsRetryAfterError(err) {
		return max(time.Until(fserrors.RetryAfterErrorTime(err)), 0), true
	}
	return 0, false
}

// ThrottleWatch calls throttled whenever ThrottledResponses grows, checking
// every interval, until stop is closed.
func ThrottleWatch(interval time.Duration, stop <-chan struct{}, throttled func()) {
	t := time.NewTicker(interval)
	defer t.Stop()
	last := ThrottledResponses()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		if n := ThrottledResponses(); n > last {
			last = n
			throttled()
		}
	}
}
