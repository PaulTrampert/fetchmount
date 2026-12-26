package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/PaulTrampert/fetchmount/internal/frontend/fuse"
)

// linkHeader starts a link file (PLAN.md §11.1). oldLinkHeader is what
// links made before the project was renamed fetchmount start with; copies
// of them outside the mount still open.
const (
	linkHeader    = "[fetchmount Link]"
	oldLinkHeader = "[CloudFS Link]"
)

// openLinkCmd opens a link file's URL: it is the handler the desktop
// calls for .gdoc, .gsheet, … files (fetchmount-open-link.desktop). A link
// to a locked folder (.glink, #158) has no address of its own: the daemon
// is asked for it, as for View Online.
func openLinkCmd(cfgPath *string) *cobra.Command {
	var print bool
	cmd := &cobra.Command{
		Use:   "open-link <file>",
		Short: "Open what a link file stands for (a Google Doc, OneDrive's Personal Vault, …) in the browser",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			defer func() {
				// Opened from a file manager, there is no terminal to say
				// why nothing happened.
				if err != nil && !print && !term.IsTerminal(int(os.Stderr.Fd())) {
					notifyFailure(cmd.Context(), args[0], err)
				}
			}()
			f, err := os.Open(args[0])
			if err != nil {
				return err
			}
			defer f.Close()
			u, err := linkURL(f)
			if errors.Is(err, errAskDaemon) {
				u, err = lockedURL(cmd, *cfgPath, args[0])
			}
			if err != nil {
				return fmt.Errorf("%s: %w", args[0], err)
			}
			if print {
				fmt.Fprintln(cmd.OutOrStdout(), u)
				return nil
			}
			c := exec.Command("xdg-open", u)
			c.Stdout, c.Stderr = cmd.OutOrStdout(), cmd.ErrOrStderr()
			return c.Run()
		},
	}
	cmd.Flags().BoolVar(&print, "print", false, "print the address instead of opening it")
	return cmd
}

// lockedURL asks the daemon for the address of the locked folder that link
// file p stands for. A copy of the link, which stands for nothing, is
// refused: its own address, or none, isn't what was meant.
func lockedURL(cmd *cobra.Command, cfgPath, p string) (string, error) {
	if st, err := status(p); err != nil || st != fuse.StatusLocked {
		return "", errors.New("this is a copy of a link; open the one in the synced folder")
	}
	return webURL(cmd, cfgPath, p)
}

// webURL asks the daemon for p's address in the service's web interface.
func webURL(cmd *cobra.Command, cfgPath, p string) (string, error) {
	c, _, err := daemonFor(cmd, cfgPath, "", p)
	if err != nil {
		return "", err
	}
	if p, err = filepath.Abs(p); err != nil {
		return "", err
	}
	// (The daemon's own limit is longer than D-Bus's default.)
	ctx, cancel := context.WithTimeout(cmd.Context(), 45*time.Second)
	defer cancel()
	u, err := c.WebURL(ctx, p)
	if err != nil {
		return "", err
	}
	if !isWebURL(u) {
		return "", fmt.Errorf("not a web address: %q", u)
	}
	return u, nil
}

// notifyFailure shows a desktop notification saying that link file p
// couldn't be opened. Nothing more can be done if that fails too.
func notifyFailure(ctx context.Context, p string, cause error) {
	bus, err := dbus.ConnectSessionBus()
	if err != nil {
		return
	}
	defer bus.Close()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	name := strings.TrimSuffix(filepath.Base(p), filepath.Ext(p))
	msg := strings.TrimPrefix(cause.Error(), p+": ")
	bus.Object("org.freedesktop.Notifications", "/org/freedesktop/Notifications").CallWithContext(ctx,
		"org.freedesktop.Notifications.Notify", 0, "fetchmount", uint32(0), "dialog-warning",
		"Couldn't open "+name, html.EscapeString(msg), []string{}, map[string]dbus.Variant{}, int32(-1))
}

// openOnlineCmd opens a file or folder in the service's web interface
// (View Online, #20): the daemon asks the service for the address.
func openOnlineCmd(cfgPath *string) *cobra.Command {
	var print bool
	cmd := &cobra.Command{
		Use:   "open-online <path>",
		Short: "Open a file or folder in the cloud service's web interface (OneDrive, Google Drive)",
		Long: "Open a file or folder in the cloud service's web interface, in the browser.\n" +
			"Only for services with one (OneDrive, Google Drive), and only for items already in the cloud.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			u, err := webURL(cmd, *cfgPath, args[0])
			if err != nil {
				return err
			}
			if print {
				fmt.Fprintln(cmd.OutOrStdout(), u)
				return nil
			}
			o := exec.Command("xdg-open", u)
			o.Stdout, o.Stderr = cmd.OutOrStdout(), cmd.ErrOrStderr()
			return o.Run()
		},
	}
	cmd.Flags().BoolVar(&print, "print", false, "print the address instead of opening it")
	return cmd
}

// isWebURL reports whether v is an http(s) address with a host: nothing
// else is opened, so that a file or an answer made to look like a link
// can't make the desktop open something else.
func isWebURL(v string) bool {
	u, err := url.Parse(v)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != ""
}

// errAskDaemon is linkURL's answer for a link that has no address of its
// own (internal/node's lockedLink).
var errAskDaemon = errors.New("the link's address has to be asked for")

// linkURL reads a link file's URL. Only web addresses are opened, so a
// file made to look like a link can't make the desktop open something
// else.
func linkURL(r io.Reader) (string, error) {
	sc := bufio.NewScanner(io.LimitReader(r, 64<<10))
	if !sc.Scan() || (strings.TrimSpace(sc.Text()) != linkHeader && strings.TrimSpace(sc.Text()) != oldLinkHeader) {
		return "", errors.New("not a fetchmount link file")
	}
	ask := false
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), "=")
		if ok && strings.TrimSpace(k) == "Open" && strings.TrimSpace(v) == "online" {
			ask = true
		}
		if !ok || strings.TrimSpace(k) != "URL" {
			continue
		}
		v = strings.TrimSpace(v)
		if !isWebURL(v) {
			return "", fmt.Errorf("not a web address: %q", v)
		}
		return v, nil
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	if ask {
		return "", errAskDaemon
	}
	return "", errors.New("the link file has no URL")
}
