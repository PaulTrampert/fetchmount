package main

import (
	"context"

	"github.com/godbus/dbus/v5"
	"github.com/spf13/cobra"

	"github.com/PaulTrampert/fetchmount/internal/about"
	"github.com/PaulTrampert/fetchmount/internal/components"
	"github.com/PaulTrampert/fetchmount/internal/remotecfg"
	"github.com/PaulTrampert/fetchmount/internal/version"
)

// aboutCmd prints what the About window shows (package about): what
// fetchmount is, its components and their versions, its license, and
// this install's directories and profiles. The JSON form is what the
// window reads. `fetchmount --info` (info.go) shows the same, collected
// the same way (collectAbout), beside fetchmount's icon.
func aboutCmd(rf remoteFlags) *cobra.Command {
	var asJSON, licenses bool
	cmd := &cobra.Command{
		Use:   "about",
		Short: "Show fetchmount's version, components, license and this install's details",
		Long: "Show what fetchmount is, its installed components and their versions, its license, where to\n" +
			"report bugs, and this install's config and data directories and profiles: the details a bug\n" +
			"report needs. With --licenses, print the license texts of fetchmount and the third-party code\n" +
			"it includes instead.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if licenses {
				return about.WriteLicenses(cmd.OutOrStdout())
			}
			in := collectAbout(cmd.Context(), *rf.cfgPath, *rf.rcloneCfg)
			if asJSON {
				return in.WriteJSON(cmd.OutOrStdout())
			}
			return in.WriteText(cmd.OutOrStdout())
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON (for the app's About window)")
	cmd.Flags().BoolVar(&licenses, "licenses", false, "print the license texts")
	cmd.MarkFlagsMutuallyExclusive("json", "licenses")
	return cmd
}

// collectAbout gathers what `fetchmount about` and `fetchmount --info`
// show, with the CLI's own settings: the components, the systemd user
// manager for the profiles' unit states, and the mounts.
func collectAbout(ctx context.Context, cfgPath, rcloneCfg string) about.Info {
	o := about.Options{Components: collectComponents(ctx), ConfigFile: cfgPath, Mounted: mountedAt}
	o.RemotesFile, _ = remotecfg.DefaultPath(rcloneCfg)
	o.DataDir, _ = about.DataDir()
	if m, err := connectUnits(ctx); err == nil {
		defer m.Close()
		o.UnitState = func(ctx context.Context, profile string) (string, error) {
			st, err := m.State(ctx, profile)
			return st.Summary(), err
		}
	}
	return about.Collect(ctx, o)
}

// collectComponents lists the installed components and running daemons
// with the CLI's own settings (a variable for tests, which mustn't find
// the host's).
var collectComponents = func(ctx context.Context) components.Report {
	o := components.Options{Locations: components.DefaultLocations(), Version: version.Version, Commit: version.Commit}
	// Without a session bus, no running daemons are listed.
	if bus, err := dbus.ConnectSessionBus(); err == nil {
		defer bus.Close()
		o.Bus = bus
	}
	return components.Collect(ctx, o)
}
