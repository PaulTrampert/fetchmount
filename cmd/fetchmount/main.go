// Command fetchmount is the fetchmount command-line client (PLAN.md §10.4).
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"text/tabwriter"
	"time"

	rlog "github.com/rclone/rclone/fs/log"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/PaulTrampert/fetchmount/internal/about"
	"github.com/PaulTrampert/fetchmount/internal/config"
	"github.com/PaulTrampert/fetchmount/internal/daemon"
	"github.com/PaulTrampert/fetchmount/internal/dbusapi"
	"github.com/PaulTrampert/fetchmount/internal/frontend/fuse"
	"github.com/PaulTrampert/fetchmount/internal/remote"
	"github.com/PaulTrampert/fetchmount/internal/remotecfg"
	"github.com/PaulTrampert/fetchmount/internal/version"
)

func main() {
	// rclone's messages (the sign-in address, for one) are for whoever is
	// at the terminal: no timestamps.
	rlog.Opt.Format = 0
	rlog.InitLogging()
	if err := rootCmd().Execute(); err != nil {
		if jsonOut != nil {
			jsonOut.fail(err)
			os.Exit(1)
		}
		var nr *dbusapi.NotRunningError
		if errors.As(err, &nr) {
			fmt.Fprintln(os.Stderr, whyNotRunning(nr.Profile))
		}
		os.Exit(1)
	}
}

func rootCmd() *cobra.Command {
	defCfg, _ := config.DefaultPath()
	var cfgPath, rcloneCfg string
	var showInfo, noLogo bool
	root := &cobra.Command{
		Use:          "fetchmount",
		Short:        about.Summary,
		SilenceUsage: true,
		Version:      version.Version,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if !showInfo {
				return cmd.Help()
			}
			return printInfo(cmd, cfgPath, rcloneCfg, !noLogo)
		},
	}
	// The bare version, not cobra's "fetchmount version X", so that
	// scripts (and CI) can compare it as it is.
	root.SetVersionTemplate("{{.Version}}\n")
	root.Flags().BoolVar(&showInfo, "info", false,
		"show fetchmount's version, components, licence, directories and profiles, beside its icon")
	root.Flags().BoolVar(&noLogo, "no-logo", false, "with --info: leave the icon out, for text to paste")
	root.PersistentFlags().StringVar(&cfgPath, "config", defCfg, "fetchmount config file")
	root.PersistentFlags().StringVar(&rcloneCfg, "rclone-config", "",
		"rclone config file with the remotes (default: $"+remotecfg.EnvPath+" or ~/.config/fetchmount/remotes.conf)")
	rf := remoteFlags{cfgPath: &cfgPath, rcloneCfg: &rcloneCfg}
	root.AddCommand(initCmd(rf), remoteCmd(rf), profileCmd(rf), statusCmd(), conflictsCmd(&cfgPath), resolveCmd(&cfgPath),
		refreshCmd(&cfgPath), hydrateCmd(&cfgPath), pinCmd(&cfgPath, true), pinCmd(&cfgPath, false), freeCmd(&cfgPath),
		infoCmd(&cfgPath), pauseCmd(&cfgPath, true), pauseCmd(&cfgPath, false),
		unitCmd(&cfgPath, "start"), unitCmd(&cfgPath, "stop"), unitCmd(&cfgPath, "restart"),
		loginCmd(&cfgPath, true), loginCmd(&cfgPath, false),
		logCmd(&cfgPath), usageCmd(&cfgPath), folderIconCmd(&cfgPath), openLinkCmd(), openOnlineCmd(&cfgPath), componentsCmd(), aboutCmd(rf), diagnosticsCmd())
	return root
}

func initCmd(rf remoteFlags) *cobra.Command {
	cfgPath := rf.cfgPath
	var local, rem string
	var noCheck, noStart bool
	cmd := &cobra.Command{
		Use:   "init <profile> --local DIR --remote REMOTE:PATH",
		Short: "Add a profile, check the remote is reachable, and start it",
		Long: "Add a profile, check that its remote is reachable, create its database, and start its daemon\n" +
			"(the fetchmountd@<profile> user unit, enabled so it starts at every login too).",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p := config.Profile{Name: args[0], Local: local, Remote: rem}
			// Validate before touching anything (AddProfile validates too).
			if _, err := config.ExpandPath(local); err != nil {
				return err
			}
			if !noCheck {
				if _, err := rf.use(false); err != nil {
					return err
				}
				if err := offerRemote(cmd, rf, rem); err != nil {
					return err
				}
				ctx, cancel := context.WithTimeout(cmd.Context(), time.Minute)
				defer cancel()
				r, err := remote.New(ctx, rem)
				if err != nil {
					return err
				}
				es, err := r.List(ctx, "")
				if err != nil {
					return fmt.Errorf("listing %s: %w", rem, err)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "Remote %s is reachable (%d entries at the top level).\n", rem, len(es))
			}
			if err := config.AddProfile(*cfgPath, p); err != nil {
				return err
			}
			cfg, err := config.Load(*cfgPath)
			if err != nil {
				return err
			}
			prof, _ := cfg.Profile(p.Name)
			stateDir, err := config.StateDir(p.Name)
			if err != nil {
				return err
			}
			db, err := daemon.OpenDB(cmd.Context(), stateDir, prof)
			if err != nil {
				return err
			}
			db.Close()
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "Profile %q added to %s.\n", p.Name, *cfgPath)
			if noStart {
				fmt.Fprintf(out, "Start it with: fetchmount start %s\n", p.Name)
				return nil
			}
			m, err := connectUnits(cmd.Context())
			if err != nil {
				fmt.Fprintf(out, "There is no systemd user manager to start it (%v): run 'fetchmountd %s'.\n", err, p.Name)
				return nil
			}
			defer m.Close()
			if err := startProfile(cmd.Context(), out, m, prof); err != nil {
				return fmt.Errorf("%w\n\nThe profile is set up: once the problem is fixed, start it with 'fetchmount start %s'", err, p.Name)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&local, "local", "", "local directory to mount (e.g. ~/Cloud/Work)")
	cmd.Flags().StringVar(&rem, "remote", "", "remote and path (e.g. work-sftp:projects); see 'fetchmount remote'")
	cmd.Flags().BoolVar(&noCheck, "no-check", false, "don't check that the remote is reachable")
	cmd.Flags().BoolVar(&noStart, "no-start", false, "don't start the daemon (start it later with 'fetchmount start')")
	cmd.MarkFlagRequired("local")
	cmd.MarkFlagRequired("remote")
	return cmd
}

// offerRemote makes sure the remote a new profile names is set up. If it
// isn't, and there is someone to ask, it offers to copy it from rclone's
// own config file, if that has one of that name, or to set it up now.
func offerRemote(cmd *cobra.Command, rf remoteFlags, spec string) error {
	name := remotecfg.NameOf(spec)
	if name == "" || remotecfg.Defined(name) {
		return nil
	}
	path := remotecfg.Path()
	notSetUp := fmt.Errorf("remote %q is not set up in %s: add it with 'fetchmount remote add %s', "+
		"or copy it from rclone with 'fetchmount remote import %s'", name, path, name, name)
	if !isTerminal(cmd.InOrStdin()) {
		return notSetUp
	}
	p := newPrompter(cmd.InOrStdin(), cmd.OutOrStdout())
	if from, err := remotecfg.RcloneDefaultPath(); err == nil {
		if rs, err := remotecfg.ListFile(from); err == nil {
			for _, r := range rs {
				if r.Name != name {
					continue
				}
				ok, err := p.confirm(fmt.Sprintf("Remote %q isn't set up in fetchmount, but rclone has one (%s, in %s). Copy it?",
					name, r.Type, from), true)
				if err != nil {
					return err
				}
				if !ok {
					break
				}
				if _, err := rf.use(true); err != nil {
					return err
				}
				_, _, err = remotecfg.Import(from, []string{name}, false)
				return err
			}
		}
	}
	ok, err := p.confirm(fmt.Sprintf("Remote %q isn't set up. Set it up now?", name), true)
	if err != nil {
		return err
	}
	if !ok {
		return notSetUp
	}
	if _, err := rf.use(true); err != nil {
		return err
	}
	typ, err := askType(cmd, p)
	if err != nil {
		return err
	}
	if err := addRemote(cmd, p, name, typ, nil, true); err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "\nRemote %q added.\n", name)
	return nil
}

// isTerminal reports whether r is a terminal (a variable for tests).
var isTerminal = func(r io.Reader) bool {
	f, ok := r.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

func statusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status [path...]",
		Short: "Show the sync state of files in a fetchmount mount",
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				args = []string{"."}
			}
			var paths []string
			for _, a := range args {
				fi, err := os.Stat(a)
				if err != nil {
					return err
				}
				if st, err := status(a); !fi.IsDir() || (err == nil && st == fuse.StatusLocked) {
					// A locked folder shows nothing inside to list.
					paths = append(paths, a)
					continue
				}
				ents, err := os.ReadDir(a)
				if err != nil {
					return err
				}
				for _, e := range ents {
					paths = append(paths, filepath.Join(a, e.Name()))
				}
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			var failed error
			for _, p := range paths {
				st, err := status(p)
				if err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "%s: %v\n", p, err)
					failed = errors.New("some paths are not in a fetchmount mount")
					continue
				}
				fmt.Fprintf(tw, "%s\t%s\n", st, p)
			}
			tw.Flush()
			return failed
		},
	}
}

func status(path string) (string, error) {
	buf := make([]byte, 64)
	n, err := syscall.Getxattr(path, fuse.StatusXattr, buf)
	if errors.Is(err, syscall.ENODATA) || errors.Is(err, syscall.ENOTSUP) {
		return "", errors.New("not in a fetchmount mount")
	}
	if err != nil {
		return "", err
	}
	return string(buf[:n]), nil
}
