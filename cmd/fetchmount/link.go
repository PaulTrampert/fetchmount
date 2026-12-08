package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"strings"

	"github.com/spf13/cobra"
)

// linkHeader starts a link file (PLAN.md §11.1). oldLinkHeader is what
// links made before the project was renamed fetchmount start with; copies
// of them outside the mount still open.
const (
	linkHeader    = "[fetchmount Link]"
	oldLinkHeader = "[CloudFS Link]"
)

// openLinkCmd opens a link file's URL: it is the handler the desktop
// calls for .gdoc, .gsheet, … files (fetchmount-open-link.desktop).
func openLinkCmd() *cobra.Command {
	var print bool
	cmd := &cobra.Command{
		Use:   "open-link <file>",
		Short: "Open the online document a link file points to (a Google Doc, …) in the browser",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			f, err := os.Open(args[0])
			if err != nil {
				return err
			}
			defer f.Close()
			u, err := linkURL(f)
			if err != nil {
				return fmt.Errorf("%s: %w", args[0], err)
			}
			if print {
				fmt.Fprintln(cmd.OutOrStdout(), u)
				return nil
			}
			return openURL(cmd, u)
		},
	}
	cmd.Flags().BoolVar(&print, "print", false, "print the address instead of opening it")
	return cmd
}

// openURL opens a web address in the user's browser (a variable for tests).
var openURL = func(cmd *cobra.Command, u string) error {
	c := exec.Command("xdg-open", u)
	c.Stdout, c.Stderr = cmd.OutOrStdout(), cmd.ErrOrStderr()
	return c.Run()
}

// openOnlineCmd opens a file or folder in the service's web interface
// (View Online in the file managers, issue #20).
func openOnlineCmd(cfgPath *string) *cobra.Command {
	var print bool
	cmd := &cobra.Command{
		Use:   "open-online <path>",
		Short: "Open a file or folder in the cloud service's web view (OneDrive, Google Drive)",
		Long: "Open a file or folder in the browser, in the web interface of the service the profile syncs with.\n" +
			"The daemon asks the service for the address. Only some services have one (OneDrive and Google\n" +
			"Drive), and only for items already in the cloud: a new file has none until it is uploaded.",
		Args: cobra.ExactArgs(1),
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
			u, err := c.WebURL(ctx, paths[0])
			if err != nil {
				return err
			}
			if !webAddress(u) {
				return fmt.Errorf("the daemon gave %q, which isn't a web address", u)
			}
			if print {
				fmt.Fprintln(cmd.OutOrStdout(), u)
				return nil
			}
			return openURL(cmd, u)
		},
	}
	cmd.Flags().BoolVar(&print, "print", false, "print the address instead of opening it")
	return cmd
}

// webAddress says whether v is an absolute http(s) address: only those
// are opened, never a local file or another program's URL scheme.
func webAddress(v string) bool {
	u, err := url.Parse(v)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != ""
}

// linkURL reads a link file's URL. Only web addresses are opened, so a
// file made to look like a link can't make the desktop open something
// else.
func linkURL(r io.Reader) (string, error) {
	sc := bufio.NewScanner(io.LimitReader(r, 64<<10))
	if !sc.Scan() || (strings.TrimSpace(sc.Text()) != linkHeader && strings.TrimSpace(sc.Text()) != oldLinkHeader) {
		return "", errors.New("not a fetchmount link file")
	}
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), "=")
		if !ok || strings.TrimSpace(k) != "URL" {
			continue
		}
		v = strings.TrimSpace(v)
		if !webAddress(v) {
			return "", fmt.Errorf("not a web address: %q", v)
		}
		return v, nil
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	return "", errors.New("the link file has no URL")
}
