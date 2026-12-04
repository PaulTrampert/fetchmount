// Package units starts, stops and inspects the fetchmountd@<profile> user
// units through the systemd user manager's D-Bus API (PLAN.md §14, M5).
// The CLI uses it, and the app's window through the CLI (M6). Talking to systemd
// over D-Bus, rather than running systemctl, gives each job's result: a
// start is done once the daemon has mounted (the unit is Type=notify).
package units

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	sd "github.com/coreos/go-systemd/v22/dbus"
)

// ErrNoSystemd is returned when there is no systemd user manager to talk
// to: the daemon may still be run by hand.
var ErrNoSystemd = errors.New("no systemd user manager")

// ErrNotInstalled is returned when the fetchmountd@.service unit isn't installed.
var ErrNotInstalled = errors.New("the fetchmountd@.service user unit isn't installed")

// Name returns the unit of a profile.
func Name(profile string) string { return "fetchmountd@" + profile + ".service" }

// State is what systemd says about a profile's unit.
type State struct {
	// Active is systemd's ActiveState: active, activating, deactivating,
	// inactive or failed.
	Active string
	// Sub is systemd's SubState: running, auto-restart (waiting to be
	// started again after a failure), dead, …
	Sub string
	// Result is why it last stopped: success, exit-code, signal, timeout, …
	Result string
	// Enabled reports whether it starts at login.
	Enabled bool
}

// Summary is the state in a word or two, for listings.
func (s State) Summary() string {
	if s.Failing() && s.Active != "failed" {
		return "restarting (" + s.Result + ")"
	}
	switch s.Active {
	case "active":
		return "running"
	case "activating":
		return "starting"
	case "deactivating":
		return "stopping"
	case "failed":
		if s.Result != "" && s.Result != "success" {
			return "failed (" + s.Result + ")"
		}
		return "failed"
	}
	return "stopped"
}

// Failing reports whether the daemon failed: it stopped, or is waiting to
// be restarted, after an error.
func (s State) Failing() bool {
	return s.Active == "failed" || s.Sub == "auto-restart" && s.Result != "" && s.Result != "success"
}

// Manager talks to the user's systemd.
type Manager struct{ c *sd.Conn }

// Connect connects to the systemd user manager.
func Connect(ctx context.Context) (*Manager, error) {
	c, err := sd.NewUserConnectionContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNoSystemd, err)
	}
	return &Manager{c: c}, nil
}

// Close closes the connection.
func (m *Manager) Close() { m.c.Close() }

// State returns the state of profile's unit.
func (m *Manager) State(ctx context.Context, profile string) (State, error) {
	props, err := m.c.GetUnitPropertiesContext(ctx, Name(profile))
	if err != nil {
		return State{}, err
	}
	str := func(k string) string { s, _ := props[k].(string); return s }
	if str("LoadState") == "not-found" {
		return State{}, ErrNotInstalled
	}
	st := State{Active: str("ActiveState"), Sub: str("SubState"), Enabled: strings.HasPrefix(str("UnitFileState"), "enabled")}
	if r, err := m.c.GetServicePropertyContext(ctx, Name(profile), "Result"); err == nil {
		st.Result, _ = r.Value.Value().(string)
	}
	return st, nil
}

// Start starts profile's daemon and returns once it has mounted (or
// failed). With enable set, it also starts at every login.
func (m *Manager) Start(ctx context.Context, profile string, enable bool) error {
	if enable {
		if err := m.setEnabled(ctx, profile, true); err != nil {
			return err
		}
	}
	return m.job(ctx, profile, "start", m.c.StartUnitContext)
}

// Stop stops profile's daemon and returns once it has unmounted. With
// disable set, it no longer starts at login either.
func (m *Manager) Stop(ctx context.Context, profile string, disable bool) error {
	if disable {
		if err := m.setEnabled(ctx, profile, false); err != nil {
			return err
		}
	}
	return m.job(ctx, profile, "stop", m.c.StopUnitContext)
}

// Restart restarts profile's daemon (starting it if it wasn't running).
func (m *Manager) Restart(ctx context.Context, profile string) error {
	return m.job(ctx, profile, "restart", m.c.RestartUnitContext)
}

// SetEnabled sets whether profile's daemon starts at login, without
// starting or stopping it now.
func (m *Manager) SetEnabled(ctx context.Context, profile string, on bool) error {
	return m.setEnabled(ctx, profile, on)
}

func (m *Manager) setEnabled(ctx context.Context, profile string, on bool) error {
	if _, err := m.State(ctx, profile); err != nil {
		return err
	}
	var err error
	if on {
		_, _, err = m.c.EnableUnitFilesContext(ctx, []string{Name(profile)}, false, false)
	} else {
		_, err = m.c.DisableUnitFilesContext(ctx, []string{Name(profile)}, false)
	}
	if err != nil {
		return err
	}
	return m.c.ReloadContext(ctx)
}

type jobFunc func(ctx context.Context, name, mode string, ch chan<- string) (int, error)

// job runs a start, stop or restart job and waits for its result.
func (m *Manager) job(ctx context.Context, profile, what string, f jobFunc) error {
	if what != "stop" {
		if _, err := m.State(ctx, profile); err != nil {
			return err
		}
	}
	done := make(chan string, 1)
	if _, err := f(ctx, Name(profile), "replace", done); err != nil {
		return fmt.Errorf("%s %s: %w", what, Name(profile), err)
	}
	select {
	case r := <-done:
		if r != "done" {
			return &JobError{Unit: Name(profile), What: what, Result: r}
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// JobError is a start, stop or restart that didn't succeed.
type JobError struct {
	Unit, What string
	// Result is systemd's job result: failed, timeout, canceled, dependency, …
	Result string
}

func (e *JobError) Error() string {
	how := map[string]string{
		"failed": "failed", "timeout": "timed out", "canceled": "was cancelled",
		"dependency": "failed (a dependency failed)",
	}[e.Result]
	if how == "" {
		how = "ended with " + e.Result
	}
	return fmt.Sprintf("%s of %s %s", e.What, e.Unit, how)
}

// Journal returns the last n lines the profile's daemon logged (an empty
// string if the journal can't be read).
func Journal(ctx context.Context, profile string, n int) string {
	out, err := exec.CommandContext(ctx, "journalctl", "--user", "-u", Name(profile), "-n", fmt.Sprint(n),
		"-o", "cat", "--no-pager").Output()
	if err != nil {
		return ""
	}
	return strings.TrimRight(string(out), "\n")
}
