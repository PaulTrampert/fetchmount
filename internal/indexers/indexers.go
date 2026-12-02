// Package indexers keeps desktop file indexers out of a mount (PLAN.md
// §8.3): indexing would download every file. M3a covers KDE's Baloo; the
// no-hydrate list (package nohydrate) refuses any indexer that isn't
// configured, or runs before this does.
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

// Exclude makes sure every installed indexer skips dir. It never fails the
// caller: problems are logged.
func Exclude(ctx context.Context, dir string, log *slog.Logger) {
	if err := excludeBaloo(ctx, dir); err != nil {
		log.Warn("could not exclude the mount from Baloo indexing (cloud-only files are refused to it anyway)",
			"err", err)
	}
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
