// Command webviewd runs a real daemon (package daemon: the mount, the
// D-Bus API, the file managers' xattrs) for a profile whose remote is the
// in-memory fake with a web interface, as OneDrive and Google Drive have,
// so the desktop scenarios can show View Online without a cloud account:
//
//	webviewd -profile web -local ~/Online
//
// The fake holds a few files and folders, each with an item ID; every
// item's web address is remotetest.WebBase followed by its ID. The state
// is kept in a temporary directory, removed on exit (SIGINT or SIGTERM).
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/PaulTrampert/fetchmount/internal/config"
	"github.com/PaulTrampert/fetchmount/internal/daemon"
	"github.com/PaulTrampert/fetchmount/internal/remote/remotetest"
)

func main() {
	profile := flag.String("profile", "web", "profile name")
	local := flag.String("local", "", "where to mount it")
	flag.Parse()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil)).With("profile", *profile)
	if err := run(*profile, *local, log); err != nil {
		log.Error("webviewd failed", "err", err)
		os.Exit(1)
	}
}

func run(name, local string, log *slog.Logger) error {
	if local == "" {
		return fmt.Errorf("-local is required")
	}
	cfg, err := config.Parse(fmt.Appendf(nil, "[profiles.%q]\nlocal = %q\nremote = \"fake:\"\n", name, local))
	if err != nil {
		return err
	}
	p, err := cfg.Profile(name)
	if err != nil {
		return err
	}
	state, err := os.MkdirTemp("", "webviewd-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(state)

	r := remotetest.New()
	r.Feed, r.Web, r.Notify = true, true, true
	r.AddFile("Documents/Plan.odt", "the plan\n")
	r.AddFile("Documents/Budget.ods", "1,2,3\n")
	r.AddFile("Photos/beach.jpg", "not really a photo\n")
	r.AddFile("Notes.txt", "notes\n")

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return daemon.Run(ctx, daemon.Options{Profile: p, StateDir: state, Log: log, Remote: r})
}
