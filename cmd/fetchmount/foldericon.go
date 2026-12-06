package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/godbus/dbus/v5"
	"github.com/spf13/cobra"

	"github.com/PaulTrampert/fetchmount/internal/backing"
	"github.com/PaulTrampert/fetchmount/internal/config"
	"github.com/PaulTrampert/fetchmount/internal/daemon"
	"github.com/PaulTrampert/fetchmount/internal/dbusapi"
)

// The GVfs metadata the GTK file manager extension sets on the folder
// (desktop/gtkfm): the icon, and the name it set, which marks the icon as
// its own.
const (
	gvfsIcon = "metadata::custom-icon-name"
	gvfsOurs = "metadata::fetchmount-icon"
)

func folderIconCmd(cfgPath *string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "folder-icon",
		Short: "Manage the icon of a profile's folder",
	}
	reset := &cobra.Command{
		Use:   "reset [profile]",
		Short: "Give the folder the icon of its remote again, from the icon theme",
		Long: "Give the profile's folder the icon fetchmount picks for its remote from the icon theme,\n" +
			"replacing an icon set by hand. It works whether or not the profile is running.\n\n" +
			"For Dolphin, the icon is written to the folder's .directory now. For GNOME Files, Nemo\n" +
			"and Caja, the icon set on the folder (GVfs metadata) is cleared: fetchmount's extension\n" +
			"sets its own the next time the folder is shown while the profile runs.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := resolveProfile(*cfgPath, first(args), "")
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			// First, so that the daemon's StatusChanged below makes the
			// GTK extension set its icon on a folder without one.
			if err := gvfsUnset(p.Local, gvfsIcon, gvfsOurs); err != nil && !errors.Is(err, errNoGIO) {
				fmt.Fprintf(cmd.ErrOrStderr(), "Not clearing the folder's icon for GNOME Files, Nemo and Caja: %v\n", err)
			}
			name := daemon.FolderIcon(p)
			if err := resetFolderIcon(cmd, p, name); err != nil {
				return err
			}
			if name == "" {
				fmt.Fprintf(out, "The icon theme has no icon for this remote: %s is a plain folder in Dolphin.\n", p.Local)
			} else {
				fmt.Fprintf(out, "Folder icon of %s reset (%s in Dolphin).\n", p.Local, name)
			}
			return nil
		},
	}
	cmd.AddCommand(reset)
	return cmd
}

// resetFolderIcon writes the root .directory with icon name, over the
// user's: through the daemon if it runs (the folder is mounted, read-only
// there), else directly.
func resetFolderIcon(cmd *cobra.Command, p *config.Profile, name string) error {
	// Without a session bus, no daemon of this session runs it.
	if bus, err := dbus.ConnectSessionBus(); err == nil {
		ctx, cancel := ctxFor(cmd)
		defer cancel()
		err := dbusapi.NewClient(bus, p.Name).ResetFolderIcon(ctx)
		if !errors.Is(err, dbusapi.ErrNotRunning) {
			return err
		}
	}
	clearDeadMount(p.Local)
	if mountedAt(p.Local) {
		return fmt.Errorf("%s is mounted, but its daemon doesn't answer on the session bus", p.Local)
	}
	// GNOME Files shows the GVfs icon cleared above only once it reads the
	// folder again: raise an event in its parent's watch (the daemon does
	// the same through the mount when it runs).
	if err := backing.TouchPath(p.Local); err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(cmd.ErrOrStderr(), "Not telling file managers that the folder changed: %v\n", err)
	}
	if _, err := os.Stat(filepath.Join(p.Local, backing.InternalDir)); err != nil {
		// Never started: the daemon writes it when it first starts.
		return nil
	}
	back, err := backing.Open(p.Local)
	if err != nil {
		return err
	}
	defer back.Close()
	_, err = daemon.UpdateFolderIcon(back, name, true)
	return err
}

// removeGTKFolderIcon clears the folder icon the GTK extension set, if
// it is still the one it set, and its marker (profile remove).
func removeGTKFolderIcon(path string) error {
	v, err := gvfsGet(path, gvfsIcon, gvfsOurs)
	if err != nil {
		return err
	}
	switch {
	case v[gvfsOurs] == "":
		return nil
	case v[gvfsIcon] == v[gvfsOurs]:
		return gvfsUnset(path, gvfsIcon, gvfsOurs)
	default:
		return gvfsUnset(path, gvfsOurs) // the user's icon stays
	}
}

// errNoGIO: neither gio nor GIO for Python is installed, or GVfs isn't,
// so nothing here keeps GVfs metadata.
var errNoGIO = errors.New("GIO is not installed")

// gioPython reads ("get") or removes ("unset") GVfs metadata keys of a
// file: GIO through Python, for a system without the gio tool (Debian
// splits it out), as the GTK extension does it.
const gioPython = `import sys
from gi.repository import Gio
op, path, keys = sys.argv[1], sys.argv[2], sys.argv[3:]
f = Gio.File.new_for_path(path)
if op == "get":
    info = f.query_info("metadata::*", Gio.FileQueryInfoFlags.NONE, None)
    for k in keys:
        print("  %s: %s" % (k, info.get_attribute_string(k) or ""))
else:
    for k in keys:
        f.set_attribute(k, Gio.FileAttributeType.INVALID, None, Gio.FileQueryInfoFlags.NONE, None)
`

// gio runs GIO's gio tool with args, or else gioPython with pyArgs.
func gio(args, pyArgs []string) (string, error) {
	var c *exec.Cmd
	if _, err := exec.LookPath("gio"); err == nil {
		c = exec.Command("gio", args...)
	} else if _, err := exec.LookPath("python3"); err == nil {
		c = exec.Command("python3", append([]string{"-c", gioPython}, pyArgs...)...)
	} else {
		return "", errNoGIO
	}
	out, err := c.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			msg := strings.TrimSpace(string(ee.Stderr))
			// No GIO for Python, or no GVfs (its metadata service): nothing
			// keeps metadata here.
			if strings.Contains(msg, "No module named 'gi'") || strings.Contains(msg, "not supported") {
				return "", errNoGIO
			}
			return "", fmt.Errorf("%s: %s", c.Args[0], msg)
		}
		return "", err
	}
	return string(out), nil
}

// gvfsUnset removes GVfs metadata keys from path.
func gvfsUnset(path string, keys ...string) error {
	for _, k := range keys {
		if _, err := gio([]string{"set", "-t", "unset", path, k}, []string{"unset", path, k}); err != nil {
			return err
		}
	}
	return nil
}

// gvfsGet returns the values of GVfs metadata keys of path ("" if unset).
func gvfsGet(path string, keys ...string) (map[string]string, error) {
	out, err := gio([]string{"info", "-a", strings.Join(keys, ","), path}, append([]string{"get", path}, keys...))
	if err != nil {
		return nil, err
	}
	v := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		k, val, ok := strings.Cut(strings.TrimSpace(sc.Text()), ": ")
		if ok && strings.HasPrefix(k, "metadata::") {
			v[k] = strings.TrimSpace(val)
		}
	}
	return v, nil
}
