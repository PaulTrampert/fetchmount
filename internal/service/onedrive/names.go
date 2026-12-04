package onedrive

import (
	"fmt"
	"strings"
	"unicode/utf16"

	"github.com/PaulTrampert/fetchmount/internal/service"
)

// Names OneDrive refuses (PLAN.md M7b). rclone encodes the characters
// OneDrive doesn't take, a leading "~" and trailing dots and spaces, so
// those names work; these don't. Checked against OneDrive personal
// (2026-12-04): a file or folder whose name, up to its first dot, is a
// Windows device name (CON, con.txt and con.tar.gz alike, case ignored;
// "CONx" and "lpt1 .txt" are fine), and any name containing "_vti_".
// Microsoft's list also names .lock, desktop.ini and "~$…", but OneDrive
// took those.
var deviceNames = map[string]bool{"CON": true, "PRN": true, "AUX": true, "NUL": true}

func init() {
	for i := '0'; i <= '9'; i++ {
		deviceNames["COM"+string(i)] = true
		deviceNames["LPT"+string(i)] = true
	}
}

// checkName implements service.Registration.CheckName.
func checkName(name string) error {
	stem, _, _ := strings.Cut(name, ".")
	if deviceNames[strings.ToUpper(stem)] {
		return fmt.Errorf("%w: OneDrive doesn't take %q (%s is a reserved name on Windows)", service.ErrNameNotAllowed, name, strings.ToUpper(stem))
	}
	if strings.Contains(name, "_vti_") {
		return fmt.Errorf("%w: OneDrive doesn't take names containing \"_vti_\" (%q)", service.ErrNameNotAllowed, name)
	}
	return nil
}

// maxDrivePath is the longest path below a drive's root that OneDrive
// takes, in UTF-16 code units. Microsoft says 400, which counts a prefix
// the API doesn't show: on OneDrive personal (2026-12-04), 364 was the
// most, whatever the depth or the characters. On OneDrive for Business
// and SharePoint the prefix differs (the site and library in it), so
// there 400 is used, and OneDrive's own refusal catches the rest.
const (
	maxDrivePath         = 364
	maxDrivePathBusiness = 400
)

// MaxPath implements service.PathLimiter.
func (s *Service) MaxPath() int {
	limit := maxDrivePath
	if s.driveType != "" && s.driveType != "personal" {
		limit = maxDrivePathBusiness
	}
	if p := strings.Trim(s.rootPath, "/"); p != "" {
		limit -= len(utf16.Encode([]rune(p))) + 1
	}
	return max(limit, 1)
}
