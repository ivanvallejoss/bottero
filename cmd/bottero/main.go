// Command bottero is a WhatsApp bot built on whatsmeow. It pairs with a
// dedicated number, keeps the session on disk, logs every event whatsmeow
// delivers and answers keywords with fixed replies, with the rules of the
// route each chat belongs to.
//
// Usage:
//
//	bottero pair -phone 549XXXXXXXXXX   link the number using a pairing code
//	bottero run                          connect, log events and answer until stopped
//	bottero check                        validate the configuration and describe its routes
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	"github.com/ivanvallejoss/bottero/internal/config"
	"github.com/ivanvallejoss/bottero/internal/eventlog"
	"github.com/ivanvallejoss/bottero/internal/session"
	"github.com/ivanvallejoss/bottero/internal/state"
)

const (
	defaultDataDir = "/var/lib/bottero"
	defaultConfig  = "/etc/bottero/config.json"
)

// Exit codes. The systemd unit restarts the service on failure, except on
// exitSessionEnded and exitConfig (RestartPreventExitStatus=3 4): without a
// valid session, after WhatsApp ended it, or with a broken configuration,
// restarting does not help. check exits with exitConfig too.
const (
	exitError        = 1
	exitUsage        = 2
	exitSessionEnded = 3
	exitConfig       = 4
)

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	if len(os.Args) < 2 {
		usage()
		os.Exit(exitUsage)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch os.Args[1] {
	case "pair":
		err = pairCmd(ctx, logger, os.Args[2:])
	case "run":
		err = runCmd(ctx, logger, os.Args[2:])
	case "check":
		err = checkCmd(logger, os.Args[2:])
	case "help", "-h", "--help":
		usage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", os.Args[1])
		usage()
		os.Exit(exitUsage)
	}

	if err != nil {
		logger.Error("exiting with error", "component", "bottero", "err", err)
		stop()
		switch {
		case errors.Is(err, session.ErrSessionEnded), errors.Is(err, session.ErrNotPaired):
			os.Exit(exitSessionEnded)
		case errors.Is(err, config.ErrInvalid):
			os.Exit(exitConfig)
		default:
			os.Exit(exitError)
		}
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `Usage:
  bottero pair -phone 549XXXXXXXXXX [-data-dir DIR]
  bottero run [-config FILE] [-data-dir DIR]
  bottero check [-config FILE]

Commands:
  pair   link the dedicated number as a companion device using a pairing code
  run    connect with the stored session, log every event and answer keywords
  check  validate the configuration and describe its routes, without touching
         the session or the running service
`)
}

func pairCmd(ctx context.Context, logger *slog.Logger, args []string) error {
	fs := flag.NewFlagSet("pair", flag.ExitOnError)
	phone := fs.String("phone", "", "dedicated number in international format, digits only (Argentina: 549 + area code + number)")
	dataDir := fs.String("data-dir", defaultDataDir, "directory that holds the SQLite databases")
	_ = fs.Parse(args)

	if *phone == "" {
		return errors.New("-phone is required")
	}

	waLogger := eventlog.WhatsmeowLogger(logger)
	container, err := session.OpenStore(ctx, *dataDir, waLogger.Sub("Database"))
	if err != nil {
		return err
	}
	defer container.Close()

	err = session.Pair(ctx, container, *phone, waLogger, func(code string) {
		fmt.Printf("\nPairing code: %s\n", code)
		fmt.Println("On the phone: Linked devices > Link a device > Link with phone number instead.")
		fmt.Println("The code is valid for about two minutes.")
		fmt.Println()
	})
	if err != nil {
		return err
	}

	logger.Info("paired; the session is stored. Start the bot with 'bottero run' (the first connection uploads encryption keys and can take a while)", "component", "bottero")
	return nil
}

func runCmd(ctx context.Context, logger *slog.Logger, args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	configPath := fs.String("config", defaultConfig, "configuration file (routes and their rules)")
	dataDir := fs.String("data-dir", defaultDataDir, "directory that holds the SQLite databases")
	_ = fs.Parse(args)

	logger.Info("starting", "component", "bottero", "data_dir", *dataDir, "config", *configPath, "whatsmeow", whatsmeowVersion())

	cfg, err := loadConfig(logger, *configPath)
	if err != nil {
		return err
	}

	st, err := state.Open(ctx, *dataDir)
	if err != nil {
		return err
	}
	defer st.Close()

	waLogger := eventlog.WhatsmeowLogger(logger)
	container, err := session.OpenStore(ctx, *dataDir, waLogger.Sub("Database"))
	if err != nil {
		return err
	}
	defer container.Close()

	return session.Run(ctx, container, waLogger, logger, cfg, st)
}

// checkCmd loads the configuration and logs the same lines as the start of
// run, so a change can be checked before restarting the service: a broken
// configuration stops the service, and systemd does not restart it.
func checkCmd(logger *slog.Logger, args []string) error {
	fs := flag.NewFlagSet("check", flag.ExitOnError)
	configPath := fs.String("config", defaultConfig, "configuration file (routes and their rules)")
	_ = fs.Parse(args)

	if _, err := loadConfig(logger, *configPath); err != nil {
		return err
	}
	logger.Info("configuration is valid", "component", "bottero", "config", *configPath)
	return nil
}

// loadConfig loads the configuration and logs one line for it and one per
// route: how many people, groups and keywords it has, where each of its
// texts comes from (own, inherited or off), and its reply_delay. No phone
// numbers or group JIDs.
func loadConfig(logger *slog.Logger, path string) (*config.Config, error) {
	cfg, err := config.Load(path)
	if err != nil {
		return nil, err
	}
	routes := cfg.Routes()
	logger.Info("configuration loaded", "component", "bottero", "routes", len(routes))
	for _, r := range routes {
		logger.Info("route loaded", "component", "bottero", "route", r.Name,
			"people", r.People, "groups", r.Groups, "keywords", r.Keywords, "own_keywords", r.OwnKeywords,
			"default_reply", string(r.DefaultReply), "image_ack", string(r.ImageAck),
			"document_ack", string(r.DocumentAck), "delay_notice", string(r.DelayNotice),
			"reply_delay", string(r.ReplyDelay), "reply_delay_value", r.ReplyDelayValue)
	}
	return cfg, nil
}

// whatsmeowVersion reports the whatsmeow module version compiled into the
// binary, so the log shows which pinned commit is running on the homelab.
func whatsmeowVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	for _, dep := range info.Deps {
		if dep.Path == "go.mau.fi/whatsmeow" {
			return dep.Version
		}
	}
	return "unknown"
}
