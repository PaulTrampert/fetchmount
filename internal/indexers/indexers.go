// Package indexers keeps desktop file indexers out of a mount (PLAN.md
// §8.3): indexing would download every file. It configures KDE's Baloo and
// GNOME's LocalSearch (Tracker 3), and lists the mount as a network mount
// for KDE, so KIO doesn't read files to work out their type; the no-hydrate
// list (package nohydrate) refuses any indexer that isn't configured, or
// runs before this does.
package indexers

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Command runs a program and returns its standard output (a variable for
// tests).
var Command = func(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil && stderr.Len() > 0 {
		err = fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return out, err
}

// LookPath finds a program (a variable for tests).
var LookPath = exec.LookPath

// Timeout bounds each indexer command.
var Timeout = 10 * time.Second

// Exclude makes sure every installed indexer skips dir, and that KIO
// matches MIME types there by name only. It never fails the caller:
// problems are logged. It reports whether it added dir to KDE's
// network_mounts, which is then fetchmount's to take out again
// (UnmarkSlow).
func Exclude(ctx context.Context, dir string, log *slog.Logger) (listedSlow bool) {
	if err := excludeBaloo(ctx, dir); err != nil {
		log.Warn("could not exclude the mount from Baloo indexing (cloud-only files are refused to it anyway)",
			"err", err)
	}
	if err := excludeLocalSearch(ctx, dir); err != nil {
		log.Warn("could not exclude the mount from LocalSearch indexing (cloud-only files are refused to it anyway)",
			"err", err)
	}
	added, err := markSlow(dir)
	if err != nil {
		log.Warn("could not list the mount in KDE's network_mounts (KIO before 6.32 may download files to see their type)",
			"err", err)
	} else if added {
		log.Info("listed the mount in KDE's network_mounts; file managers started before this still read files to see their type until restarted")
	}
	return added
}

// balooctl is KF6's Baloo control tool.
const balooctl = "balooctl6"

// excludeBaloo adds dir to Baloo's excluded folders. "config add" is
// idempotent; "config list" isn't used, as it leaves out folders stored
// relative to $HOME (balooctl6 6.30). Without Baloo it does nothing.
func excludeBaloo(ctx context.Context, dir string) error {
	if _, err := LookPath(balooctl); err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	if _, err := Command(ctx, balooctl, "config", "add", "excludeFolders", filepath.Clean(dir)); err != nil {
		return fmt.Errorf("%s config add: %w", balooctl, err)
	}
	return nil
}

// LocalSearch's settings (GSettings, through the gsettings tool).
const (
	gsettings       = "gsettings"
	trackerSchema   = "org.freedesktop.Tracker3.Miner.Files"
	trackerIgnored  = "ignored-directories"
	noSuchSchemaMsg = "No such schema"
)

// excludeLocalSearch adds dir to LocalSearch's ignored directories, which
// match absolute paths as well as base names; LocalSearch applies changes
// to them at once. Without the schema (no LocalSearch) it does nothing.
func excludeLocalSearch(ctx context.Context, dir string) error {
	if _, err := LookPath(gsettings); err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	out, err := Command(ctx, gsettings, "get", trackerSchema, trackerIgnored)
	if err != nil {
		if strings.Contains(err.Error(), noSuchSchemaMsg) {
			return nil
		}
		return fmt.Errorf("%s get: %w", gsettings, err)
	}
	dirs, err := parseStrings(strings.TrimSpace(string(out)))
	if err != nil {
		return fmt.Errorf("%s get: %w", gsettings, err)
	}
	dir = filepath.Clean(dir)
	for _, d := range dirs {
		if d == dir {
			return nil
		}
	}
	if _, err := Command(ctx, gsettings, "set", trackerSchema, trackerIgnored, formatStrings(append(dirs, dir))); err != nil {
		return fmt.Errorf("%s set: %w", gsettings, err)
	}
	return nil
}

// parseStrings parses a GVariant string array in text form, as gsettings
// prints it: ['a', "b's"] or @as [].
func parseStrings(s string) ([]string, error) {
	s = strings.TrimSpace(strings.TrimPrefix(s, "@as"))
	if len(s) < 2 || s[0] != '[' || s[len(s)-1] != ']' {
		return nil, fmt.Errorf("not a string array: %q", s)
	}
	var out []string
	rest := strings.TrimSpace(s[1 : len(s)-1])
	for rest != "" {
		q := rest[0]
		if q != '\'' && q != '"' {
			return nil, fmt.Errorf("not a string array: %q", s)
		}
		var b strings.Builder
		i := 1
		for ; i < len(rest) && rest[i] != q; i++ {
			if rest[i] == '\\' && i+1 < len(rest) {
				i++
			}
			b.WriteByte(rest[i])
		}
		if i >= len(rest) {
			return nil, fmt.Errorf("unterminated string in %q", s)
		}
		out = append(out, b.String())
		rest = strings.TrimSpace(rest[i+1:])
		if rest != "" {
			if rest[0] != ',' {
				return nil, fmt.Errorf("not a string array: %q", s)
			}
			rest = strings.TrimSpace(rest[1:])
		}
	}
	return out, nil
}

// formatStrings formats a GVariant string array in text form.
func formatStrings(ss []string) string {
	if len(ss) == 0 {
		return "@as []"
	}
	r := strings.NewReplacer(`\`, `\\`, `'`, `\'`)
	q := make([]string, len(ss))
	for i, s := range ss {
		q[i] = "'" + r.Replace(s) + "'"
	}
	return "[" + strings.Join(q, ", ") + "]"
}
