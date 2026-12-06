// Command fetchmountd serves one fetchmount profile: it mounts the profile's
// local directory and keeps it in sync with the remote (PLAN.md §5).
//
//	fetchmountd [flags] <profile>
//	fetchmountd --version
//	fetchmountd --build-info
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/PaulTrampert/fetchmount/internal/config"
	"github.com/PaulTrampert/fetchmount/internal/daemon"
	"github.com/PaulTrampert/fetchmount/internal/remote"
	"github.com/PaulTrampert/fetchmount/internal/remotecfg"
	"github.com/PaulTrampert/fetchmount/internal/version"
)

func main() {
	os.Exit(run())
}

func run() int {
	remote.KeepSignals()
	defCfg, _ := config.DefaultPath()
	cfgPath := flag.String("config", defCfg, "fetchmount config file")
	rcloneCfg := flag.String("rclone-config", "", "rclone config file with the remotes (default: $"+remotecfg.EnvPath+" or ~/.config/fetchmount/remotes.conf)")
	debug := flag.Bool("debug", false, "verbose logging")
	fuseDebug := flag.Bool("fuse-debug", false, "log every FUSE request")
	showVersion := flag.Bool("version", false, "print the version and exit")
	buildInfo := flag.Bool("build-info", false, "print the version and commit as JSON and exit")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "usage: %s [flags] <profile>\n", os.Args[0])
		flag.PrintDefaults()
	}
	flag.Parse()
	if *showVersion {
		// The bare version, as `fetchmount --version` prints it, so that
		// scripts can compare the two.
		fmt.Println(version.Version)
		return 0
	}
	if *buildInfo {
		// How `fetchmount components` learns which build the fetchmountd
		// on disk is, which can differ from the CLI's.
		json.NewEncoder(os.Stdout).Encode(struct {
			Version string `json:"version"`
			Commit  string `json:"commit"`
		}{version.Version, version.Commit})
		return 0
	}
	if flag.NArg() != 1 {
		flag.Usage()
		return 2
	}
	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Error("loading config", "err", err)
		return 1
	}
	for _, k := range cfg.Unknown {
		log.Warn("ignoring unknown config key", "key", k)
	}
	p, err := cfg.Profile(flag.Arg(0))
	if err != nil {
		log.Error("", "err", err)
		return 1
	}
	stateDir, err := config.StateDir(p.Name)
	if err != nil {
		log.Error("", "err", err)
		return 1
	}
	remotes, err := remotecfg.DefaultPath(*rcloneCfg)
	if err == nil {
		err = remotecfg.Use(remotes, false)
	}
	if err != nil {
		log.Error("loading rclone config", "err", err)
		return 1
	}
	// A remote that isn't set up can't come back by itself, unlike one
	// that is unreachable: say so now, rather than look offline forever.
	if name := remotecfg.NameOf(p.Remote); name != "" && !remotecfg.Defined(name) {
		log.Error(fmt.Sprintf("remote %q is not set up in %s: add it with 'fetchmount remote add %s', "+
			"or copy it from rclone with 'fetchmount remote import %s'", name, remotes, name, name))
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	log = log.With("profile", p.Name)
	if err := daemon.Run(ctx, daemon.Options{Profile: p, StateDir: stateDir, Log: log, FuseDebug: *fuseDebug}); err != nil {
		log.Error("daemon failed", "err", err)
		return 1
	}
	return 0
}
