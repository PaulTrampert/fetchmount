// Command cloudfsd serves one cloud-fs profile: it mounts the profile's
// local directory and keeps it in sync with the remote (PLAN.md §5).
//
//	cloudfsd [flags] <profile>
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/PaulTrampert/cloud-fs/internal/config"
	"github.com/PaulTrampert/cloud-fs/internal/daemon"
	"github.com/PaulTrampert/cloud-fs/internal/remote"
)

func main() {
	os.Exit(run())
}

func run() int {
	defCfg, _ := config.DefaultPath()
	cfgPath := flag.String("config", defCfg, "cloud-fs config file")
	rcloneCfg := flag.String("rclone-config", "", "rclone config file (default: rclone's own default)")
	debug := flag.Bool("debug", false, "verbose logging")
	fuseDebug := flag.Bool("fuse-debug", false, "log every FUSE request")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "usage: %s [flags] <profile>\n", os.Args[0])
		flag.PrintDefaults()
	}
	flag.Parse()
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
	if err := remote.LoadConfig(*rcloneCfg); err != nil {
		log.Error("loading rclone config", "err", err)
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
