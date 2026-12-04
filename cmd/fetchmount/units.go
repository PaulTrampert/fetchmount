package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/PaulTrampert/fetchmount/internal/config"
	"github.com/PaulTrampert/fetchmount/internal/units"
)

// unitManager is what the CLI needs from systemd (faked in tests).
type unitManager interface {
	State(ctx context.Context, profile string) (units.State, error)
	Start(ctx context.Context, profile string, enable bool) error
	Stop(ctx context.Context, profile string, disable bool) error
	Restart(ctx context.Context, profile string) error
	SetEnabled(ctx context.Context, profile string, on bool) error
	Close()
}

var (
	connectUnits = connectSystemd
	journal      = units.Journal
)

func connectSystemd(ctx context.Context) (unitManager, error) {
	m, err := units.Connect(ctx)
	if err != nil {
		return nil, err // not a nil *units.Manager in a non-nil interface
	}
	return m, nil
}

// unitTimeout bounds a start or stop: the unit's own timeouts (90 s to
// start, 30 s to stop) end it first.
const unitTimeout = 2 * time.Minute

// withJournal adds the end of the daemon's log to a failed start or stop.
func withJournal(ctx context.Context, profile string, err error) error {
	var je *units.JobError
	if !errors.As(err, &je) {
		return err
	}
	if log := journal(ctx, profile, 10); log != "" {
		return fmt.Errorf("%w\n\nThe end of its log (journalctl --user -u %s for more):\n%s", err, units.Name(profile), log)
	}
	return err
}

// startProfile starts a profile's daemon, at login too, and says so.
func startProfile(ctx context.Context, out io.Writer, m unitManager, p *config.Profile) error {
	ctx, cancel := context.WithTimeout(ctx, unitTimeout)
	defer cancel()
	if err := m.Start(ctx, p.Name, true); err != nil {
		return withJournal(ctx, p.Name, err)
	}
	fmt.Fprintf(out, "%s is running: %s is mounted, and it starts at every login.\n", p.Name, p.Local)
	return nil
}

// whyNotRunning explains a daemon that doesn't answer, and how to start it.
func whyNotRunning(profile string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	m, err := connectUnits(ctx)
	if err != nil {
		return fmt.Sprintf("Start it with: fetchmountd %s", profile)
	}
	defer m.Close()
	st, err := m.State(ctx, profile)
	if err != nil || !st.Failing() {
		return fmt.Sprintf("Start it with: fetchmount start %s", profile)
	}
	msg := fmt.Sprintf("Its daemon (%s) %s.", units.Name(profile), st.Summary())
	if log := journal(ctx, profile, 10); log != "" {
		msg += fmt.Sprintf(" The end of its log (journalctl --user -u %s for more):\n%s\n", units.Name(profile), log)
	}
	return msg + fmt.Sprintf("\nStart it again with: fetchmount start %s", profile)
}

// loginCmd makes enable and disable: whether a profile starts at login,
// without starting or stopping it now (the app's "Start at login").
func loginCmd(cfgPath *string, on bool) *cobra.Command {
	use, short, done := "enable", "Start a profile's daemon at every login (not now)", "%s starts at every login.\n"
	if !on {
		use, short, done = "disable", "Don't start a profile's daemon at login (it keeps running now)", "%s doesn't start at login.\n"
	}
	return &cobra.Command{
		Use:   use + " [profile]",
		Short: short,
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := resolveProfile(*cfgPath, first(args), "")
			if err != nil {
				return err
			}
			m, err := connectUnits(cmd.Context())
			if err != nil {
				return err
			}
			defer m.Close()
			if err := m.SetEnabled(cmd.Context(), p.Name, on); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), done, p.Name)
			return nil
		},
	}
}

// unitCmd makes start, stop and restart.
func unitCmd(cfgPath *string, what string) *cobra.Command {
	short := map[string]string{
		"start":   "Start a profile's daemon (and at every login)",
		"stop":    "Stop a profile's daemon (and at login)",
		"restart": "Restart a profile's daemon",
	}[what]
	cmd := &cobra.Command{
		Use:   what + " [profile]",
		Short: short,
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := resolveProfile(*cfgPath, first(args), "")
			if err != nil {
				return err
			}
			m, err := connectUnits(cmd.Context())
			if err != nil {
				return fmt.Errorf("%w: run the daemon yourself (fetchmountd %s)", err, p.Name)
			}
			defer m.Close()
			out := cmd.OutOrStdout()
			ctx, cancel := context.WithTimeout(cmd.Context(), unitTimeout)
			defer cancel()
			switch what {
			case "start":
				return startProfile(ctx, out, m, p)
			case "stop":
				if err := m.Stop(ctx, p.Name, true); err != nil {
					return withJournal(ctx, p.Name, err)
				}
				fmt.Fprintf(out, "%s is stopped, and won't start at login until 'fetchmount start %s'.\n", p.Name, p.Name)
			case "restart":
				if err := m.Restart(ctx, p.Name); err != nil {
					return withJournal(ctx, p.Name, err)
				}
				fmt.Fprintf(out, "%s restarted: %s is mounted.\n", p.Name, p.Local)
			}
			return nil
		},
	}
	switch what {
	case "start":
		cmd.Long = "Start the profile's daemon (its fetchmountd@<profile> user unit) and enable it, so it starts at\n" +
			"every login too. Returns once the folder is mounted."
	case "stop":
		cmd.Long = "Stop the profile's daemon and disable it, so it stays stopped after the next login too.\n" +
			"The folder is unmounted: downloaded files stay in it as plain files. To keep the folder\n" +
			"working and only stop syncing, use 'fetchmount pause'."
	case "restart":
		cmd.Long = "Restart the profile's daemon, for instance to use a remote's new settings at once."
	}
	return cmd
}

// offerRestart restarts the running profiles that use a remote whose
// settings changed, after asking (or says how, without a terminal).
func offerRestart(cmd *cobra.Command, f remoteFlags, remote string) {
	profiles := f.usedBy(remote)
	if len(profiles) == 0 {
		return
	}
	ctx := cmd.Context()
	m, err := connectUnits(ctx)
	if err != nil {
		return
	}
	defer m.Close()
	out := cmd.OutOrStdout()
	cfg, err := config.Load(*f.cfgPath)
	if err != nil {
		return
	}
	for _, name := range profiles {
		if st, err := m.State(ctx, name); err != nil || st.Active != "active" {
			continue
		}
		if !isTerminal(cmd.InOrStdin()) {
			fmt.Fprintf(out, "%s uses the old settings until it restarts: fetchmount restart %s\n", name, name)
			continue
		}
		ok, err := newPrompter(cmd.InOrStdin(), out).confirm(fmt.Sprintf("Restart %s now to use them?", name), true)
		if err != nil || !ok {
			continue
		}
		rctx, cancel := context.WithTimeout(ctx, unitTimeout)
		if err := m.Restart(rctx, name); err != nil {
			fmt.Fprintln(out, withJournal(rctx, name, err))
		} else if p, err := cfg.Profile(name); err == nil {
			fmt.Fprintf(out, "%s restarted: %s is mounted.\n", name, p.Local)
		}
		cancel()
	}
}

// clearDeadMount unmounts what a daemon that died left at dir: a mount
// nothing serves (ENOTCONN). A live mount is left alone.
func clearDeadMount(dir string) {
	if _, err := os.Stat(dir); errors.Is(err, syscall.ENOTCONN) {
		_ = exec.Command("fusermount3", "-u", "-z", dir).Run()
	}
}
