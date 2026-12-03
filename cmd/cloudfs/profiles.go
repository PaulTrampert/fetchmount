package main

import (
	"bufio"
	"context"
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

	"github.com/spf13/cobra"

	"github.com/PaulTrampert/cloud-fs/internal/backing"
	"github.com/PaulTrampert/cloud-fs/internal/config"
	"github.com/PaulTrampert/cloud-fs/internal/store"
	"github.com/PaulTrampert/cloud-fs/internal/units"
)

// mountedAt reports whether a cloud-fs mount is at dir (a variable for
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
		if unescapeMount(fields[4]) == dir && fields[sep+1] == "fuse.cloudfs" {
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

func profileCmd(cfgPath *string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "profile",
		Short: "List and remove profiles (add them with 'cloudfs init')",
	}
	cmd.AddCommand(profileListCmd(cfgPath), profileRemoveCmd(cfgPath))
	return cmd
}

func profileListCmd(cfgPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List the profiles",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load(*cfgPath)
			if errors.Is(err, os.ErrNotExist) {
				fmt.Fprintln(cmd.OutOrStdout(), "No profiles. Add one with 'cloudfs init'.")
				return nil
			}
			if err != nil {
				return err
			}
			names := make([]string, 0, len(cfg.Profiles))
			for n := range cfg.Profiles {
				names = append(names, n)
			}
			sort.Strings(names)
			m, err := connectUnits(cmd.Context())
			if err != nil {
				m = nil
			} else {
				defer m.Close()
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "NAME\tLOCAL\tREMOTE\tSTATE\tAT LOGIN")
			for _, n := range names {
				p := cfg.Profiles[n]
				// Without systemd (or its unit), the mount tells.
				state, login := "stopped", "-"
				if mountedAt(p.Local) {
					state = "running"
				}
				if m != nil {
					if st, err := m.State(cmd.Context(), n); err == nil {
						state, login = st.Summary(), "no"
						if st.Enabled {
							login = "yes"
						}
					}
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", n, p.Local, p.Remote, state, login)
			}
			return tw.Flush()
		},
	}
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
					"('cloudfs info %s' shows the queue), or use --force to lose them", p.Name, n, p.Name)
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
				return fmt.Errorf("%s is still mounted: stop the cloudfsd that serves it, then try again", p.Local)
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
			if deleteFiles {
				if err := os.RemoveAll(p.Local); err != nil {
					return err
				}
				fmt.Fprintf(out, "Deleted %s.\n", p.Local)
			} else if err := keepFiles(p.Local, out); err != nil {
				return err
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

// keepFiles turns a profile's folder into a plain one: stubs (cloud-only
// files) and folders left empty by removing them go, as does the store's
// own .cloudfs folder. Files the remote deleted (kept for a while in its
// trash) are moved to .cloudfs-trash, not lost.
func keepFiles(root string, out interface{ Write([]byte) (int, error) }) error {
	if _, err := os.Stat(root); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	internal := filepath.Join(root, backing.InternalDir)
	trash := filepath.Join(root, backing.TrashDir)
	if ents, err := os.ReadDir(trash); err == nil && len(ents) > 0 {
		dst := filepath.Join(root, ".cloudfs-trash")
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
