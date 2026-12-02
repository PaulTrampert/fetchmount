// Command cloudfs is the cloud-fs command-line client (PLAN.md §10.4).
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/PaulTrampert/cloud-fs/internal/config"
	"github.com/PaulTrampert/cloud-fs/internal/daemon"
	"github.com/PaulTrampert/cloud-fs/internal/dbusapi"
	"github.com/PaulTrampert/cloud-fs/internal/frontend/fuse"
	"github.com/PaulTrampert/cloud-fs/internal/remote"
)

func main() {
	if err := rootCmd().Execute(); err != nil {
		if errors.Is(err, dbusapi.ErrNotRunning) {
			fmt.Fprintln(os.Stderr, "Start it with: systemctl --user start cloudfsd@<profile>")
		}
		os.Exit(1)
	}
}

func rootCmd() *cobra.Command {
	defCfg, _ := config.DefaultPath()
	var cfgPath, rcloneCfg string
	root := &cobra.Command{
		Use:          "cloudfs",
		Short:        "On-demand sync of remote storage into a local directory",
		SilenceUsage: true,
	}
	root.PersistentFlags().StringVar(&cfgPath, "config", defCfg, "cloud-fs config file")
	root.PersistentFlags().StringVar(&rcloneCfg, "rclone-config", "", "rclone config file (default: rclone's own default)")
	root.AddCommand(initCmd(&cfgPath, &rcloneCfg), statusCmd(), conflictsCmd(&cfgPath), resolveCmd(&cfgPath),
		refreshCmd(&cfgPath), hydrateCmd(&cfgPath), infoCmd(&cfgPath), pauseCmd(&cfgPath, true), pauseCmd(&cfgPath, false),
		logCmd(&cfgPath))
	return root
}

func initCmd(cfgPath, rcloneCfg *string) *cobra.Command {
	var local, rem string
	var noCheck bool
	cmd := &cobra.Command{
		Use:   "init <profile> --local DIR --remote REMOTE:PATH",
		Short: "Add a profile, check the remote is reachable, and create its database",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p := config.Profile{Name: args[0], Local: local, Remote: rem}
			// Validate before touching anything (AddProfile validates too).
			if _, err := config.ExpandPath(local); err != nil {
				return err
			}
			if !noCheck {
				if err := remote.LoadConfig(*rcloneCfg); err != nil {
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
			fmt.Fprintf(cmd.OutOrStdout(), "Profile %q added to %s.\nStart it with: systemctl --user enable --now cloudfsd@%s\n",
				p.Name, *cfgPath, p.Name)
			return nil
		},
	}
	cmd.Flags().StringVar(&local, "local", "", "local directory to mount (e.g. ~/Cloud/Work)")
	cmd.Flags().StringVar(&rem, "remote", "", "rclone remote and path (e.g. work-sftp:projects)")
	cmd.Flags().BoolVar(&noCheck, "no-check", false, "don't check that the remote is reachable")
	cmd.MarkFlagRequired("local")
	cmd.MarkFlagRequired("remote")
	return cmd
}

func statusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status [path...]",
		Short: "Show the sync state of files in a cloud-fs mount",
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
				if !fi.IsDir() {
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
					failed = errors.New("some paths are not in a cloud-fs mount")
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
		return "", errors.New("not in a cloud-fs mount")
	}
	if err != nil {
		return "", err
	}
	return string(buf[:n]), nil
}
