package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/spf13/cobra"

	"github.com/PaulTrampert/fetchmount/internal/backing"
	"github.com/PaulTrampert/fetchmount/internal/config"
	"github.com/PaulTrampert/fetchmount/internal/daemon"
	"github.com/PaulTrampert/fetchmount/internal/dbusapi"
	"github.com/PaulTrampert/fetchmount/internal/indexers"
	"github.com/PaulTrampert/fetchmount/internal/remotecfg"
	"github.com/PaulTrampert/fetchmount/internal/store"
	"github.com/PaulTrampert/fetchmount/internal/units"
)

// mountedAt reports whether a fetchmount mount is at dir (a variable for
// tests).
var mountedAt = func(dir string) bool {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return false
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		// id parent major:minor root mountpoint options... - fstype source superopts
		fields := strings.Fields(s.Text())
		sep := -1
		for i, x := range fields {
			if x == "-" {
				sep = i
				break
			}
		}
		if len(fields) < 5 || sep < 0 || sep+1 >= len(fields) {
			continue
		}
		if unescapeMount(fields[4]) == dir && fields[sep+1] == "fuse.fetchmount" {
			return true
		}
	}
	return false
}

// unescapeMount undoes mountinfo's octal escapes (\040 for a space).
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// unmountWait is how long profile remove waits for the mount to go after
// stopping the unit (the unit's TimeoutStopSec, and a little more).
var unmountWait = 35 * time.Second

func profileCmd(rf remoteFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "profile",
		Short: "List and remove profiles (add them with 'fetchmount init')",
	}
	cmd.AddCommand(profileListCmd(rf), profileRemoveCmd(rf.cfgPath))
	return cmd
}

// profileRow is one profile in 'profile list', with what systemd, its
// daemon and its remote's settings say about it. The JSON form is what
// the app's window reads (PLAN.md §14, M6).
type profileRow struct {
	Name   string `json:"name"`
	Local  string `json:"local"`
	Remote string `json:"remote"`
	// RemoteName and RemoteType come from the remotes file ("" if the
	// remote isn't in it); Server and User describe the account, where
	// the remote has them (a host or URL, a user name).
	RemoteName string `json:"remote_name"`
	RemoteType string `json:"remote_type"`
	Vendor     string `json:"vendor,omitempty"`
	Server     string `json:"server,omitempty"`
	User       string `json:"user,omitempty"`
	// SharedWith lists the other profiles using the same remote.
	SharedWith []string `json:"shared_with,omitempty"`
	// State is the daemon's state in a word or two (units.State.Summary,
	// or from the mount without systemd); Active, Failing and AtLogin are
	// systemd's view (Systemd false: there is none).
	State   string `json:"state"`
	Active  string `json:"active,omitempty"`
	Failing bool   `json:"failing"`
	AtLogin bool   `json:"at_login"`
	Systemd bool   `json:"systemd"`
	// Pending counts the changes not yet sent to the remote.
	Pending int `json:"pending"`
	// Daemon is the running daemon's GetProfileInfo (nil if it doesn't
	// answer).
	Daemon map[string]any `json:"daemon,omitempty"`
}

// listProfiles describes every profile, by name.
func listProfiles(ctx context.Context, rf remoteFlags) ([]profileRow, error) {
	cfg, err := config.Load(*rf.cfgPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(cfg.Profiles))
	for n := range cfg.Profiles {
		names = append(names, n)
	}
	sort.Strings(names)
	// Without the remotes file, the rows just lack the remote's details.
	haveRemotes := false
	if _, err := rf.use(false); err == nil {
		haveRemotes = true
	}
	m, err := connectUnits(ctx)
	if err != nil {
		m = nil
	} else {
		defer m.Close()
	}
	var bus *dbus.Conn
	if b, err := dbus.ConnectSessionBus(); err == nil {
		bus = b
		defer bus.Close()
	}
	byRemote := map[string][]string{}
	for _, n := range names {
		if r := remotecfg.NameOf(cfg.Profiles[n].Remote); r != "" {
			byRemote[r] = append(byRemote[r], n)
		}
	}
	rows := make([]profileRow, 0, len(names))
	for _, n := range names {
		p := cfg.Profiles[n]
		row := profileRow{Name: n, Local: p.Local, Remote: p.Remote, RemoteName: remotecfg.NameOf(p.Remote), State: "stopped"}
		if row.RemoteName != "" {
			for _, o := range byRemote[row.RemoteName] {
				if o != n {
					row.SharedWith = append(row.SharedWith, o)
				}
			}
		}
		if haveRemotes && row.RemoteName != "" {
			if typ, settings, err := remotecfg.Show(row.RemoteName); err == nil {
				row.RemoteType = typ
				for _, s := range settings {
					if s.Secret {
						continue
					}
					switch s.Key {
					case "host", "url":
						if row.Server == "" {
							row.Server = s.Value
						}
					case "user":
						row.User = s.Value
					case "vendor":
						row.Vendor = s.Value
					}
				}
			}
		}
		// Without systemd (or its unit), the mount tells.
		if mountedAt(p.Local) {
			row.State = "running"
		}
		if m != nil {
			if st, err := m.State(ctx, n); err == nil {
				row.Systemd = true
				row.State, row.Active, row.Failing, row.AtLogin = st.Summary(), st.Active, st.Failing(), st.Enabled
			}
		}
		if stateDir, err := config.StateDir(n); err == nil {
			row.Pending, _ = pending(ctx, stateDir)
		}
		if bus != nil {
			ictx, cancel := context.WithTimeout(ctx, 2*time.Second)
			if info, err := dbusapi.NewClient(bus, n).Info(ictx); err == nil {
				row.Daemon = info
			}
			cancel()
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// condition is what 'profile list' shows for a running daemon's remote,
// if it isn't simply working.
func (r profileRow) condition() string {
	if r.Daemon == nil {
		return ""
	}
	switch r.Daemon["connectivity"] {
	case "auth":
		return "needs sign-in"
	case "offline":
		return "offline"
	case "throttled":
		return "slowed down"
	}
	if paused, _ := r.Daemon["paused"].(bool); paused {
		return "paused"
	}
	if full, _ := r.Daemon["quota_full"].(bool); full {
		return "storage full"
	}
	return ""
}

func profileListCmd(rf remoteFlags) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List the profiles",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			rows, err := listProfiles(cmd.Context(), rf)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if asJSON {
				return json.NewEncoder(out).Encode(rows)
			}
			if len(rows) == 0 {
				fmt.Fprintln(out, "No profiles. Add one with 'fetchmount init'.")
				return nil
			}
			tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "NAME\tLOCAL\tREMOTE\tSTATE\tAT LOGIN")
			var signIn []profileRow
			for _, r := range rows {
				login := "-"
				if r.Systemd {
					login = map[bool]string{true: "yes", false: "no"}[r.AtLogin]
				}
				state := r.State
				if c := r.condition(); c != "" {
					state += ", " + c
				}
				if r.condition() == "needs sign-in" {
					signIn = append(signIn, r)
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", r.Name, r.Local, r.Remote, state, login)
			}
			if err := tw.Flush(); err != nil {
				return err
			}
			for _, r := range signIn {
				fmt.Fprintf(out, "\n%s: the remote refused the saved sign-in. Sign in again with: fetchmount remote reconnect %s\n",
					r.Name, r.RemoteName)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the profiles as JSON, with their daemons' state")
	return cmd
}

// pending counts the changes a profile hasn't sent to the remote yet:
// files changed and not uploaded, and queued operations (deletes, moves).
func pending(ctx context.Context, stateDir string) (int, error) {
	dbPath := filepath.Join(stateDir, "meta.db")
	if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	db, err := store.Open(dbPath)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	dirty, err := db.Dirty(ctx)
	if err != nil {
		return 0, err
	}
	ops, err := db.Outbox(ctx)
	if err != nil {
		return 0, err
	}
	// A changed file usually has its upload queued too: count it once.
	queued := map[int64]bool{}
	n := 0
	for _, op := range ops {
		if op.Kind == store.OpUpload {
			queued[op.NodeID] = true
		}
		n++
	}
	for _, d := range dirty {
		if !queued[d.ID] {
			n++
		}
	}
	return n, nil
}

func profileRemoveCmd(cfgPath *string) *cobra.Command {
	var deleteFiles, force, yes bool
	cmd := &cobra.Command{
		Use:   "remove <profile>",
		Short: "Stop a profile and remove it",
		Long: "Stop the profile's daemon (and disable its unit), remove it from the config file and\n" +
			"delete its database. Nothing on the remote is touched.\n\n" +
			"The local folder keeps every downloaded file, as plain files; files that were only in\n" +
			"the cloud (shown as cloud-only) are removed from it. With --delete-files, the folder\n" +
			"and everything in it are deleted instead.\n\n" +
			"Changes not yet sent to the remote would be lost, so a profile that has some isn't\n" +
			"removed unless --force is given.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			out := cmd.OutOrStdout()
			cfg, err := config.Load(*cfgPath)
			if err != nil {
				return err
			}
			p, err := cfg.Profile(args[0])
			if err != nil {
				return err
			}
			stateDir, err := config.StateDir(p.Name)
			if err != nil {
				return err
			}
			refuse := func(n int) error {
				return fmt.Errorf("profile %q has %d change(s) not yet sent to the remote: let them upload "+
					"('fetchmount info %s' shows the queue), or use --force to lose them", p.Name, n, p.Name)
			}
			n, err := pending(ctx, stateDir)
			if err != nil {
				return err
			}
			if n > 0 && !force {
				return refuse(n)
			}
			if deleteFiles && !yes {
				pr := newPrompter(cmd.InOrStdin(), out)
				ok, err := pr.confirm(fmt.Sprintf("Delete %s and everything in it? (The remote isn't touched.)", p.Local), false)
				if errors.Is(err, errNoInput) {
					return errors.New("--delete-files needs a yes: give --yes to confirm without asking")
				}
				if err != nil {
					return err
				}
				if !ok {
					return errors.New("nothing removed")
				}
			}

			// Stop the daemon and keep it from starting at login. Without
			// systemd (or its unit) it may have been started by hand: then
			// the mount check below says whether it is still running.
			var st units.State
			m, err := connectUnits(ctx)
			if err != nil {
				m = nil
			} else {
				defer m.Close()
				st, err = m.State(ctx, p.Name)
				if err == nil {
					sctx, cancel := context.WithTimeout(ctx, unitTimeout)
					err = m.Stop(sctx, p.Name, true)
					cancel()
					if err != nil {
						return withJournal(ctx, p.Name, err)
					}
				}
			}
			// A daemon that died leaves a mount nothing serves.
			clearDeadMount(p.Local)
			deadline := time.Now().Add(unmountWait)
			for mountedAt(p.Local) && time.Now().Before(deadline) {
				time.Sleep(200 * time.Millisecond)
			}
			if mountedAt(p.Local) {
				return fmt.Errorf("%s is still mounted: stop the fetchmountd that serves it, then try again", p.Local)
			}
			// The daemon may have queued more while stopping.
			if n, err = pending(ctx, stateDir); err != nil {
				return err
			}
			if n > 0 && !force {
				if m != nil && st.Active == "active" {
					sctx, cancel := context.WithTimeout(ctx, unitTimeout)
					_ = m.Start(sctx, p.Name, st.Enabled)
					cancel()
				}
				return refuse(n)
			}

			if err := config.RemoveProfile(*cfgPath, p.Name); err != nil {
				return err
			}
			fmt.Fprintf(out, "Profile %q removed from %s.\n", p.Name, *cfgPath)
			// GVfs keeps metadata by path, even once the folder is gone.
			if err := removeGTKFolderIcon(p.Local); err != nil && !errors.Is(err, errNoGIO) {
				fmt.Fprintf(cmd.ErrOrStderr(), "Not clearing the folder's icon for GNOME Files, Nemo and Caja: %v\n", err)
			}
			if err := daemon.RemovePlace(ctx, p); err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "Not removing the folder from KDE's Places: %v\n", err)
			}
			if err := removeNetworkMount(ctx, stateDir, p.Local); err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "Not removing the folder from KDE's network_mounts: %v\n", err)
			}
			if deleteFiles {
				if err := os.RemoveAll(p.Local); err != nil {
					return err
				}
				fmt.Fprintf(out, "Deleted %s.\n", p.Local)
			} else {
				if err := removeFolderIcon(p.Local); err != nil {
					return err
				}
				if err := keepFiles(p.Local, out); err != nil {
					return err
				}
			}
			if err := os.RemoveAll(stateDir); err != nil {
				return err
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&deleteFiles, "delete-files", false, "delete the local folder too")
	cmd.Flags().BoolVar(&force, "force", false, "remove it even if changes haven't been sent to the remote")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "don't ask before deleting the local folder")
	return cmd
}

// removeNetworkMount takes the profile's folder out of KDE's network_mounts
// (issue #140), if its daemon put it there: the user may have listed it
// themselves. Left there, KDE would go on treating the plain folder as a
// slow network path. Another profile can't have the same folder (the
// config refuses overlapping ones), so no other daemon needs the entry.
func removeNetworkMount(ctx context.Context, stateDir, local string) error {
	dbPath := filepath.Join(stateDir, "meta.db")
	if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	db, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	ours, err := db.GetMeta(ctx, daemon.MetaNetworkMount)
	db.Close()
	if err != nil || ours == "" {
		return err
	}
	_, err = indexers.UnmarkSlow(local)
	return err
}

// removeFolderIcon takes the icon fetchmount set out of the folder's
// .directory, and removes the file if nothing else is left in it. An icon
// the user set is kept. Call it with the folder unmounted.
func removeFolderIcon(root string) error {
	if _, err := os.Stat(filepath.Join(root, backing.InternalDir)); err != nil {
		return nil // never used as a store: nothing of ours
	}
	back, err := backing.Open(root)
	if err != nil {
		return err
	}
	defer back.Close()
	_, err = daemon.UpdateFolderIcon(back, "", false)
	return err
}

// keepFiles turns a profile's folder into a plain one: stubs (cloud-only
// files) and folders left empty by removing them go, as does the store's
// own .fetchmount folder. Files the remote deleted (kept for a while in its
// trash) are moved to .fetchmount-trash, not lost.
func keepFiles(root string, out interface{ Write([]byte) (int, error) }) error {
	if _, err := os.Stat(root); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	internal := filepath.Join(root, backing.InternalDir)
	trash := filepath.Join(root, backing.TrashDir)
	if ents, err := os.ReadDir(trash); err == nil && len(ents) > 0 {
		dst := filepath.Join(root, ".fetchmount-trash")
		if _, err := os.Lstat(dst); err == nil {
			dst += "-" + strconv.FormatInt(time.Now().Unix(), 10)
		}
		if err := os.Rename(trash, dst); err != nil {
			return err
		}
		fmt.Fprintf(out, "%d file(s) deleted on the remote recently are in %s.\n", len(ents), dst)
	}
	if err := os.RemoveAll(internal); err != nil {
		return err
	}
	stubs := 0
	var clean func(dir string) (bool, error)
	// clean removes the stubs below dir, and the folders that only had
	// stubs; it reports whether it removed anything.
	clean = func(dir string) (bool, error) {
		ents, err := os.ReadDir(dir)
		if err != nil {
			return false, err
		}
		removed := false
		for _, e := range ents {
			p := filepath.Join(dir, e.Name())
			switch {
			case e.IsDir():
				r, err := clean(p)
				if err != nil {
					return removed, err
				}
				if r {
					removed = true
					if rest, _ := os.ReadDir(p); len(rest) == 0 {
						os.Remove(p)
					}
				}
			case e.Type().IsRegular():
				info, err := e.Info()
				if err != nil {
					return removed, err
				}
				if isStub(info) {
					if err := os.Remove(p); err != nil {
						return removed, err
					}
					stubs++
					removed = true
				}
			}
		}
		return removed, nil
	}
	if _, err := clean(root); err != nil {
		return err
	}
	fmt.Fprintf(out, "Kept the downloaded files in %s (%d cloud-only file(s) removed).\n", root, stubs)
	return nil
}

// isStub is backing.IsStub for an fs.FileInfo.
func isStub(fi fs.FileInfo) bool {
	return fi.Mode().IsRegular() && fi.Size() == 0 && fi.Mode().Perm() == 0 &&
		fi.Mode()&(fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky) == 0
}
