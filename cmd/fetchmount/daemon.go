package main

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/spf13/cobra"

	"github.com/PaulTrampert/fetchmount/internal/config"
	"github.com/PaulTrampert/fetchmount/internal/dbusapi"
	"github.com/PaulTrampert/fetchmount/internal/remotecfg"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

// resolveProfile returns the named profile, or else the one that path
// (the current directory if empty) is in; outside every profile with no
// path given, the only profile if there is just one.
func resolveProfile(cfgPath, profile, path string) (*config.Profile, error) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return nil, err
	}
	if profile != "" {
		return cfg.Profile(profile)
	}
	if path == "" {
		path = "."
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	p, err := cfg.ProfileFor(abs)
	// Outside every profile with no path given: with only one profile,
	// there's no doubt which one is meant.
	if err != nil && path == "." && len(cfg.Profiles) == 1 {
		for _, only := range cfg.Profiles {
			p, err = only, nil
		}
	}
	return p, err
}

// daemonFor connects to the daemon of the profile that path is in (the
// current directory if empty), or of the named profile.
func daemonFor(cmd *cobra.Command, cfgPath, profile, path string) (*dbusapi.Client, *config.Profile, error) {
	p, err := resolveProfile(cfgPath, profile, path)
	if err != nil {
		return nil, nil, err
	}
	// Closed when the command exits.
	bus, err := dbus.ConnectSessionBus()
	if err != nil {
		return nil, nil, fmt.Errorf("connecting to the session bus: %w", err)
	}
	return dbusapi.NewClient(bus, p.Name), p, nil
}

func absPaths(args []string) ([]string, error) {
	out := make([]string, len(args))
	for i, a := range args {
		p, err := filepath.Abs(a)
		if err != nil {
			return nil, err
		}
		out[i] = p
	}
	return out, nil
}

func ctxFor(cmd *cobra.Command) (context.Context, context.CancelFunc) {
	return context.WithTimeout(cmd.Context(), dbusapi.DefaultTimeout)
}

func conflictsCmd(cfgPath *string) *cobra.Command {
	var profile string
	cmd := &cobra.Command{
		Use:   "conflicts [path]",
		Short: "List unresolved sync conflicts",
		Long: "List the unresolved conflicts of the profile that path (or the current directory) is in.\n" +
			"Resolve them with 'fetchmount resolve'.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := daemonFor(cmd, *cfgPath, profile, first(args))
			if err != nil {
				return err
			}
			ctx, cancel := ctxFor(cmd)
			defer cancel()
			cs, err := c.Conflicts(ctx)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(cs) == 0 {
				fmt.Fprintln(out, "No conflicts.")
				return nil
			}
			tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "WHEN\tKIND\tPATH\tYOUR VERSION")
			for _, x := range cs {
				mine := x.CopyPath
				switch x.Kind {
				case string(store.ConflictRemoteDeleted):
					mine = "(kept at the path; deleted on the remote)"
				case string(store.ConflictLocalDeleted):
					mine = "(deleted; the remote's change was kept)"
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", time.Unix(x.Created, 0).Format("2006-01-02 15:04"), x.Kind, x.Path, mine)
			}
			return tw.Flush()
		},
	}
	cmd.Flags().StringVar(&profile, "profile", "", "profile name (default: the one the path is in)")
	return cmd
}

func resolveCmd(cfgPath *string) *cobra.Command {
	var keep string
	cmd := &cobra.Command{
		Use:   "resolve <path> --keep local|remote|both",
		Short: "Resolve a sync conflict",
		Long: "Resolve the conflict involving path (the file, or its conflict copy):\n" +
			"  local   keep your version (the conflict copy replaces the file)\n" +
			"  remote  keep the remote version (the conflict copy is deleted)\n" +
			"  both    keep both files as they are",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := daemonFor(cmd, *cfgPath, "", args[0])
			if err != nil {
				return err
			}
			p, err := filepath.Abs(args[0])
			if err != nil {
				return err
			}
			ctx, cancel := ctxFor(cmd)
			defer cancel()
			if err := c.Resolve(ctx, p, keep); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Resolved %s (kept %s).\n", args[0], keep)
			return nil
		},
	}
	cmd.Flags().StringVar(&keep, "keep", "", "local, remote or both")
	cmd.MarkFlagRequired("keep")
	return cmd
}

func refreshCmd(cfgPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "refresh [profile]",
		Short: "Check the remote for changes now",
		Long:  "List the remote now and apply its changes; returns once they are applied.",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, p, err := daemonFor(cmd, *cfgPath, first(args), "")
			if err != nil {
				return err
			}
			ctx, cancel := ctxFor(cmd)
			defer cancel()
			if err := c.Refresh(ctx); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s is up to date with %s.\n", p.Local, p.Remote)
			return nil
		},
	}
}

func hydrateCmd(cfgPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "hydrate <path>...",
		Short: "Download files now (directories: everything in them)",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := daemonFor(cmd, *cfgPath, "", args[0])
			if err != nil {
				return err
			}
			paths, err := absPaths(args)
			if err != nil {
				return err
			}
			ctx, cancel := ctxFor(cmd)
			defer cancel()
			return c.Hydrate(ctx, paths)
		},
	}
}

func infoCmd(cfgPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "info [profile]",
		Short: "Show a profile's state",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := daemonFor(cmd, *cfgPath, first(args), "")
			if err != nil {
				return err
			}
			ctx, cancel := ctxFor(cmd)
			defer cancel()
			info, err := c.Info(ctx)
			if err != nil {
				return err
			}
			keys := make([]string, 0, len(info))
			for k := range info {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			for _, k := range keys {
				if k == "auth_error" && info[k] == "" {
					continue
				}
				fmt.Fprintf(tw, "%s:\t%v\n", strings.ReplaceAll(k, "_", " "), info[k])
			}
			if err := tw.Flush(); err != nil {
				return err
			}
			if info["connectivity"] == "auth" {
				fmt.Fprintf(cmd.OutOrStdout(), "\nThe remote refused the saved sign-in. Sign in again with: fetchmount remote reconnect %s\n",
					remotecfg.NameOf(fmt.Sprint(info["remote"])))
			}
			return nil
		},
	}
}

func pauseCmd(cfgPath *string, paused bool) *cobra.Command {
	use, short, done := "pause [profile]", "Pause syncing", "Syncing of %s is paused.\n"
	long := "Stop sending changes to the remote and checking it for changes, until 'fetchmount resume'.\n" +
		"Files keep working: changes are kept locally, and opening a cloud-only file still downloads it.\n" +
		"The pause lasts across restarts."
	if !paused {
		use, short, done, long = "resume [profile]", "Resume syncing", "Syncing of %s resumed.\n",
			"Resume syncing after 'fetchmount pause': queued changes are sent and the remote is checked at once."
	}
	return &cobra.Command{
		Use:   use,
		Short: short,
		Long:  long,
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, p, err := daemonFor(cmd, *cfgPath, first(args), "")
			if err != nil {
				return err
			}
			ctx, cancel := ctxFor(cmd)
			defer cancel()
			if err := c.Pause(ctx, paused); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), done, p.Local)
			return nil
		},
	}
}

func logCmd(cfgPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "log [profile]",
		Short: "Show recent sync activity",
		Long:  "Show the most recent downloads, uploads and other changes sent to the remote, newest first.",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := daemonFor(cmd, *cfgPath, first(args), "")
			if err != nil {
				return err
			}
			ctx, cancel := ctxFor(cmd)
			defer cancel()
			evs, err := c.Activity(ctx)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(evs) == 0 {
				fmt.Fprintln(out, "No activity since the daemon started.")
				return nil
			}
			tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "WHEN\tWHAT\tPATH\tRESULT")
			for _, e := range evs {
				p := e.Path
				if e.To != "" {
					p += " -> " + e.To
				}
				res := "ok"
				if e.Error != "" {
					res = "failed: " + e.Error
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", time.Unix(e.Time, 0).Format("2006-01-02 15:04:05"), e.Kind, p, res)
			}
			return tw.Flush()
		},
	}
}

func first(args []string) string {
	if len(args) == 0 {
		return ""
	}
	return args[0]
}
