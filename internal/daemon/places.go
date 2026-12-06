package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/config"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

// PlacesHelper is the program that keeps a profile's folder in KDE's Places
// panel (issue #87), through KDE's own KFilePlacesModel
// (desktop/dolphin/places.cpp). It is installed with the Dolphin plugins:
// without it, KDE isn't in use and there is nothing to do. A variable for
// tests.
var PlacesHelper = "fetchmount-places"

// MetaPlace is set once the profile's entry in KDE's Places has been there:
// from then on it is never added again, so an entry the user removed stays
// removed. The database goes with the profile, and a new profile of the
// same name gets an entry again.
const MetaPlace = "kde_place"

// placesTimeout bounds a run of the helper; it only reads and writes one
// small file, but it waits for another profile's run to finish.
const placesTimeout = 30 * time.Second

// errNoPlaces: the helper isn't installed.
var errNoPlaces = errors.New("fetchmount-places is not installed")

// runPlaces runs the helper with args and returns the word it prints.
func runPlaces(ctx context.Context, args ...string) (string, error) {
	path, err := exec.LookPath(PlacesHelper)
	if err != nil {
		return "", errNoPlaces
	}
	ctx, cancel := context.WithTimeout(ctx, placesTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, args...).Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return "", fmt.Errorf("%s: %s", PlacesHelper, strings.TrimSpace(string(ee.Stderr)))
		}
		return "", fmt.Errorf("%s: %w", PlacesHelper, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// places keeps the profile's entry in KDE's Places: the profile's name,
// pointing at its folder, with the folder icon of its remote (FolderIcon).
// The user's changes to its name or icon are kept (the helper sees them).
type places struct {
	p   *config.Profile
	db  *store.DB
	log *slog.Logger
	mu  sync.Mutex // one run at a time
	wg  sync.WaitGroup
}

// start runs sync in the background: the daemon doesn't wait on the
// desktop. wait waits for the runs started.
func (pl *places) start(ctx context.Context) {
	pl.wg.Add(1)
	go func() {
		defer pl.wg.Done()
		pl.sync(ctx)
	}()
}

func (pl *places) wait() { pl.wg.Wait() }

// sync adds the entry the first time, and later brings its icon up to date
// with KDE's icon theme. Errors are logged: Places are a convenience.
func (pl *places) sync(ctx context.Context) {
	pl.mu.Lock()
	defer pl.mu.Unlock()
	seen, err := pl.db.GetMeta(ctx, MetaPlace)
	if err != nil {
		pl.log.Warn("KDE Places", "err", err)
		return
	}
	args := []string{"sync", "--profile", pl.p.Name, "--path", pl.p.Local, "--icon", FolderIcon(pl.p)}
	if seen == "" {
		args = append(args, "--add")
	}
	res, err := runPlaces(ctx, args...)
	switch {
	case errors.Is(err, errNoPlaces):
		return
	case err != nil:
		pl.log.Warn("KDE Places", "err", err)
		return
	case res == "added":
		pl.log.Info("added the folder to KDE's Places")
	}
	if seen == "" && (res == "added" || res == "present") {
		if err := pl.db.SetMeta(ctx, MetaPlace, "1"); err != nil {
			pl.log.Warn("KDE Places", "err", err)
		}
	}
}

// RemovePlace takes profile p's entry out of KDE's Places (fetchmount
// profile remove). An entry the user pointed at another folder stays. It
// does nothing if the helper isn't installed.
func RemovePlace(ctx context.Context, p *config.Profile) error {
	_, err := runPlaces(ctx, "remove", "--profile", p.Name, "--path", p.Local)
	if errors.Is(err, errNoPlaces) {
		return nil
	}
	return err
}
