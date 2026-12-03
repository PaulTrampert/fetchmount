package remote

// Every rclone backend is compiled in (PLAN.md §14, M4): any remote with
// a section in the rclone config file can be used by a profile.
import (
	_ "github.com/rclone/rclone/backend/all"
)
