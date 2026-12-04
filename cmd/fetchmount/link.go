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
			c := exec.Command("xdg-open", u)
			c.Stdout, c.Stderr = cmd.OutOrStdout(), cmd.ErrOrStderr()
			return c.Run()
		},
	}
	cmd.Flags().BoolVar(&print, "print", false, "print the address instead of opening it")
	return cmd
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
		u, err := url.Parse(v)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return "", fmt.Errorf("not a web address: %q", v)
		}
		return v, nil
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	return "", errors.New("the link file has no URL")
}
