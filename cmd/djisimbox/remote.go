package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/samuelncui/djisimbox/internal/config"
	"github.com/samuelncui/djisimbox/internal/modem"
	"github.com/samuelncui/djisimbox/internal/remote"
)

// runHub runs everything but the modems, which a board brings over its connections.
func runHub(cfg *config.Config, command string, logger *slog.Logger) error {
	if command == "check" {
		return json.NewEncoder(os.Stdout).Encode(struct {
			ConfiguredSIMs int    `json:"configured_sims"`
			Listen         string `json:"listen"`
		}{len(cfg.Routes), cfg.Listen})
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	// Take connections from the start: the board may be there already.
	hub := remote.NewHub(cfg.LinkKey, logger)
	listener, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen for the board: %w", err)
	}
	server := &http.Server{Handler: hub, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 16384}
	defer server.Close()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go func() {
		if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			cancel(fmt.Errorf("listen for the board: %w", err))
		}
	}()
	err = runService(ctx, cfg, source{Inbox: hub, Modem: hub, Audio: hub}, logger)
	if cause := context.Cause(ctx); err == nil && !errors.Is(cause, context.Canceled) {
		return cause
	}
	return err
}

// runBoard serves the modems of this machine to a hub.
func runBoard(args []string, logger *slog.Logger) error {
	flags := flag.NewFlagSet("djisimbox board", flag.ContinueOnError)
	path := flags.String("config", "/etc/djisimbox/board.yaml", "configuration file")
	verbose := flags.Bool("verbose", false, "log every connection to the hub")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("parse command options: %w", err)
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	if *verbose {
		logger = slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	cfg, err := config.LoadBoard(*path)
	if err != nil {
		return err
	}

	// The modems get the same protection and the same single user as without a hub.
	if err := modem.CheckNetwork(); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	modems, err := modem.Open(logger)
	if err != nil {
		return err
	}
	defer modems.Close()
	unlock, err := lockRuntime(cfg.RuntimeDir)
	if err != nil {
		return err
	}
	defer unlock()
	logger.Info("djisimbox board started", "version", version, "hubs", len(cfg.Hub), "connections", cfg.Connections)
	return remote.NewBoard(cfg.LinkKey, modems, soundCards(), logger).Run(ctx, cfg.Hub, cfg.Connections)
}
