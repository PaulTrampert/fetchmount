package remote

// Every rclone backend is compiled in (PLAN.md §14, M4): any remote with
// a section in the rclone config file can be used by a profile.
import (
	_ "github.com/rclone/rclone/backend/all"
	"github.com/rclone/rclone/lib/atexit"

	// Every service extension (PLAN.md M7b).
	_ "github.com/PaulTrampert/fetchmount/internal/service/all"
)

// KeepSignals stops rclone from taking over SIGINT and SIGTERM. Several
// backends (OneDrive, S3, B2, Box, Swift, …) register clean-up functions
// with rclone's atexit package during uploads; the first registration
// installs a handler that exits the process at once on those signals,
// which would kill the daemon before it unmounts. The daemon handles them
// itself, and an interrupted upload still cleans up when it returns its
// error. Call it at start-up, before any backend is used.
func KeepSignals() { atexit.IgnoreSignals() }
