package daemon

import (
	"errors"
	"io"
	"log/slog"
	"os"

	"golang.org/x/sys/unix"

	"github.com/PaulTrampert/fetchmount/internal/backing"
	"github.com/PaulTrampert/fetchmount/internal/config"
	"github.com/PaulTrampert/fetchmount/internal/foldericon"
	"github.com/PaulTrampert/fetchmount/internal/remotecfg"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

// FolderIcon returns the icon KDE should show for profile p's folder: the
// first of the remote's candidate names that KDE's icon theme has, or ""
// if it has none of them (issue #18).
func FolderIcon(p *config.Profile) string {
	theme := foldericon.Theme{Dirs: foldericon.BaseDirs()}
	return theme.Resolve(foldericon.KDETheme(), foldericon.Candidates(remotecfg.Kind(p.Remote)))
}

// maxDirectory bounds what is read of a .directory: they are a few lines.
const maxDirectory = 1 << 20

// UpdateFolderIcon sets the icon in the root .directory of back to name
// (foldericon.Directory: an icon the user set is kept unless force) and
// reports whether it changed the file. The file is local-only
// (store.FolderIconName), and stays when the daemon stops, so Dolphin
// shows the icon then too. back may be under a live mount: it is reached
// through its descriptor.
func UpdateFolderIcon(back *backing.Dir, name string, force bool) (bool, error) {
	const rel = store.FolderIconName
	var old []byte
	st, err := back.Stat(rel)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return false, err
	case backing.IsStub(st):
		// Left from when the name was synced (node.Manager forgets the
		// file): there's nothing in it.
		old = []byte{}
	case !backing.IsRegular(st):
		// A directory of that name, still synced: not ours to replace.
		return false, nil
	default:
		f, err := back.OpenFile(rel, unix.O_RDONLY, 0)
		if err != nil {
			return false, err
		}
		old, err = io.ReadAll(io.LimitReader(f, maxDirectory))
		f.Close()
		if err != nil {
			return false, err
		}
	}
	data, write := foldericon.Directory(old, name, force)
	switch {
	case !write:
		return false, nil
	case data == nil:
		return true, back.Unlink(rel)
	default:
		return true, back.WriteFile(rel, data, 0o644)
	}
}

// writeFolderIcon brings the root .directory up to date with KDE's icon
// theme, logging what goes wrong, and reports whether it changed it.
func writeFolderIcon(back *backing.Dir, p *config.Profile, log *slog.Logger) bool {
	name := FolderIcon(p)
	changed, err := UpdateFolderIcon(back, name, false)
	if err != nil {
		log.Warn("writing the folder icon for KDE", "err", err)
		return false
	}
	if changed {
		log.Info("folder icon for KDE", "icon", name)
	}
	return changed
}
