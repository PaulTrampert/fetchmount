package remote

// Backends compiled in. M0 ships local and sftp (PLAN.md §14); M4
// replaces these with backend/all.
import (
	_ "github.com/rclone/rclone/backend/local"
	_ "github.com/rclone/rclone/backend/sftp"
)
