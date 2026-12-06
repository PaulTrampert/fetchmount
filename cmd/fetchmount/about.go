package main

import (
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
// window reads.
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
			o := about.Options{Components: components.Options{Locations: components.DefaultLocations(),
				Version: version.Version, Commit: version.Commit}, ConfigFile: *rf.cfgPath}
			// Without a session bus, which daemons run is unknown.
			if bus, err := dbus.ConnectSessionBus(); err == nil {
				defer bus.Close()
				o.Components.Bus = bus
			}
			o.RemotesFile, _ = remotecfg.DefaultPath(*rf.rcloneCfg)
			o.DataDir, _ = about.DataDir()
			in := about.Collect(cmd.Context(), o)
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
