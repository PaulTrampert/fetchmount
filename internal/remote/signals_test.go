package remote

import (
	"os"
	"os/signal"
	"syscall"
	"testing"
	"time"

	"github.com/rclone/rclone/lib/atexit"
)

// A backend registering an atexit function (as OneDrive's uploads do) must
// not make SIGTERM exit the process: the daemon has to unmount first. If
// it did, this test binary would exit with status 143.
func TestKeepSignals(t *testing.T) {
	KeepSignals()
	ours := make(chan os.Signal, 1)
	signal.Notify(ours, syscall.SIGTERM)
	defer signal.Stop(ours)
	defer atexit.Unregister(atexit.Register(func() {}))
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ours:
	case <-time.After(5 * time.Second):
		t.Fatal("SIGTERM not delivered to the daemon's own handler")
	}
	time.Sleep(200 * time.Millisecond) // rclone's handler would have exited by now
}
