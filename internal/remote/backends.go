package remote

// Backends compiled in. M0 ships local and sftp (PLAN.md §14); later
// milestones add OneDrive, Google Drive, SMB, … (or backend/all).
import (
	_ "github.com/rclone/rclone/backend/local"
	_ "github.com/rclone/rclone/backend/sftp"
)
