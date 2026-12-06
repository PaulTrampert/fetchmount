package main

import (
	"errors"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/spf13/cobra"

	"github.com/PaulTrampert/fetchmount/internal/components"
	"github.com/PaulTrampert/fetchmount/internal/diagnostics"
	"github.com/PaulTrampert/fetchmount/internal/version"
)

// logWindow is how far back the report's logs go.
const logWindow = 10 * time.Minute

// diagnosticsCmd prints a report for bug reports (package diagnostics).
// The About window's Diagnostics tab shows its text.
func diagnosticsCmd() *cobra.Command {
	var asJSON bool
	var logLines int
	cmd := &cobra.Command{
		Use:   "diagnostics",
		Short: "Print a report to attach to a bug report",
		Long: "Print a report to attach to a bug report: fetchmount's components and their versions, the versions\n" +
			"of the system's parts fetchmount relies on (kernel, FUSE, systemd, D-Bus, the desktop and its file\n" +
			"manager, Qt, Python), and what fetchmount's daemons and tray logged in the last 10 minutes.\n\n" +
			"It has no passwords or tokens: the remotes' settings aren't read, and anything in the logs that\n" +
			"looks like a secret is redacted. The logs do show file, folder and profile names.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if logLines < 0 {
				return errors.New("--log-lines can't be negative")
			}
			ctx := cmd.Context()
			now := time.Now()
			o := components.Options{Locations: components.DefaultLocations(), Version: version.Version, Commit: version.Commit}
			// Without a session bus, no running daemons are listed.
			if bus, err := dbus.ConnectSessionBus(); err == nil {
				defer bus.Close()
				o.Bus = bus
			}
			// The three parts don't depend on each other: the slow ones
			// (programs asked for their versions, daemons asked over the
			// bus) run at once.
			r := diagnostics.Report{Time: now, Notice: diagnostics.Notice}
			done := make(chan struct{})
			go func() {
				r.System = diagnostics.System(ctx, diagnostics.DefaultSystemOptions())
				close(done)
			}()
			r.Logs = diagnostics.ReadLogs(ctx, diagnostics.LogOptions{Since: logWindow, Lines: logLines, Now: now})
			r.Components = components.Collect(ctx, o)
			<-done
			if asJSON {
				return r.WriteJSON(cmd.OutOrStdout())
			}
			return r.WriteText(cmd.OutOrStdout())
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	cmd.Flags().IntVar(&logLines, "log-lines", 256, "the most log lines to include (the latest ones; 0 leaves the logs out)")
	return cmd
}
