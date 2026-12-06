package main

import (
	"github.com/godbus/dbus/v5"
	"github.com/spf13/cobra"

	"github.com/PaulTrampert/fetchmount/internal/components"
	"github.com/PaulTrampert/fetchmount/internal/version"
)

// componentsCmd lists fetchmount's installed components and their builds
// (package components). The JSON form is what the app's windows read.
func componentsCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "components",
		Short: "List fetchmount's installed components and their versions",
		Long: "List fetchmount's components (this command, the daemon, each running daemon, the tray and the\n" +
			"file manager plugins): whether each is installed, its version and the commit it was built from.\n" +
			"A component built from another version than this command is marked: it is left over from\n" +
			"another install, or a daemon that hasn't restarted since an upgrade.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			o := components.Options{Locations: components.DefaultLocations(), Version: version.Version, Commit: version.Commit}
			// Without a session bus, no running daemons are listed.
			if bus, err := dbus.ConnectSessionBus(); err == nil {
				defer bus.Close()
				o.Bus = bus
			}
			r := components.Collect(cmd.Context(), o)
			if asJSON {
				return r.WriteJSON(cmd.OutOrStdout())
			}
			return r.WriteText(cmd.OutOrStdout())
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON (for the app's windows)")
	return cmd
}
