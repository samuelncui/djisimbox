package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/samuelncui/djisimbox/internal/agent"
	"github.com/samuelncui/djisimbox/internal/app"
	"github.com/samuelncui/djisimbox/internal/assistant"
	"github.com/samuelncui/djisimbox/internal/config"
	"github.com/samuelncui/djisimbox/internal/gateway"
	"github.com/samuelncui/djisimbox/internal/link"
	"github.com/samuelncui/djisimbox/internal/local"
	"github.com/samuelncui/djisimbox/internal/modem"
	"github.com/samuelncui/djisimbox/internal/queue"
	"github.com/samuelncui/djisimbox/internal/remote"
	"github.com/samuelncui/djisimbox/internal/simbox"
	"github.com/samuelncui/djisimbox/internal/telegram"
	"github.com/samuelncui/djisimbox/internal/tgcalls"
	"github.com/samuelncui/djisimbox/internal/voice"
)

// run does the work of the machine's role until ctx ends.
func run(ctx context.Context, cfg *config.Config, logger *slog.Logger) error {
	switch cfg.Role {
	case config.RoleModem:
		return runModem(ctx, cfg, logger)
	case config.RoleServer:
		return runServer(ctx, cfg, logger)
	default:
		return runAll(ctx, cfg, logger)
	}
}

// runAll is the whole program with the modems of this machine, which it uses directly.
func runAll(ctx context.Context, cfg *config.Config, logger *slog.Logger) error {
	modems, err := openModems(logger)
	if err != nil {
		return err
	}
	defer modems.Close()
	var audio local.Audio
	if cfg.Calls() { // Otherwise nobody makes calls, and voice may not be installed.
		audio = soundCards()
	}
	return runWith(ctx, cfg, local.New(modems, audio, local.DefaultTimes, logger), nil, logger)
}

// runServer is everything but the modems, which another machine brings over its connections.
func runServer(ctx context.Context, cfg *config.Config, logger *slog.Logger) error {
	server := remote.NewServer(cfg.LinkKey, logger)
	return runWith(ctx, cfg, server, server.LinkStatus, logger, func(ctx context.Context) error {
		if err := serve(ctx, cfg.Link.Listen, server); err != nil {
			return fmt.Errorf("listen for the modems: %w", err)
		}
		return nil
	})
}

// serve answers requests at an address until ctx ends. It fails when it cannot listen there.
func serve(ctx context.Context, address string, handler http.Handler) error {
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	// The time to read a request also limits how long an agent can wait for the answer.
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 2 * time.Minute, IdleTimeout: time.Minute,
		MaxHeaderBytes: 16384}
	defer context.AfterFunc(ctx, func() { _ = server.Close() })()
	if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// serveAgents is serve for AI agents. SMS and calls do not depend on them, so it tries again when it cannot listen, such
// as before the address of the machine is there.
func serveAgents(ctx context.Context, address string, handler http.Handler, retry time.Duration, logger *slog.Logger) {
	for failed := false; ; failed = true {
		err := serve(ctx, address, handler)
		if err == nil {
			return
		}
		if !failed {
			logger.Error("AI agents cannot connect; trying again until they can", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(retry):
		}
	}
}

// runModem serves the modems of this machine to the server.
func runModem(ctx context.Context, cfg *config.Config, logger *slog.Logger) error {
	// The modems get the same protection and the same single user as in one program.
	modems, err := openModems(logger)
	if err != nil {
		return err
	}
	defer modems.Close()
	unlock, err := lockRuntime(cfg.RuntimeDir)
	if err != nil {
		return err
	}
	defer unlock()

	// Everything that has to be decided or remembered is up to the server.
	side := remote.NewModemSide(cfg.LinkKey, local.New(modems, soundCards(), local.DefaultTimes, logger), logger)
	logger.Info("djisimbox started", "version", version, "role", cfg.Role, "addresses", len(cfg.Link.Connect), "connections", cfg.Link.Connections)
	return withStatus(ctx, cfg.RuntimeDir, func() serviceStatus {
		return serviceStatus{Role: cfg.Role, Link: describeLink(side.LinkStatus())}
	}, func(ctx context.Context) error { return side.Run(ctx, cfg.Link.Connect, cfg.Link.Connections) })
}

// openModems opens the modems of this machine once it is sure that they carry no traffic of the host.
func openModems(logger *slog.Logger) (*modem.Client, error) {
	if err := modem.CheckNetwork(); err != nil {
		return nil, err
	}
	return modem.Open(logger)
}

// soundCards are those of the modems plugged in here.
func soundCards() local.SoundCards {
	return local.SoundCards{Pairer: voice.Pairer{ADB: voice.RunADB}, ADB: voice.RunADB,
		Runtime: voice.Runtime{Dir: voice.RuntimeDir, ADB: voice.RunADB}}
}

// runWith is everything but the modems. reach tells how well those on another machine can be reached; it is nil when
// they are here. jobs run alongside.
func runWith(ctx context.Context, cfg *config.Config, box simbox.Box, reach func() link.Status, logger *slog.Logger,
	jobs ...func(context.Context) error) error {
	// One service at a time, with what waits for delivery in memory only.
	unlock, err := lockRuntime(cfg.RuntimeDir)
	if err != nil {
		return err
	}
	defer unlock()
	pending, err := queue.New(cfg.MaxPending, cfg.MaxBytes)
	if err != nil {
		return err
	}
	logger.Info("djisimbox started", "version", version, "role", cfg.Role, "storage", "memory", "configured_sims", len(cfg.Routes))

	// The bot carries notices, commands and buttons.
	bot, err := telegram.NewBot(cfg.BotToken, nil)
	if err != nil {
		return err
	}
	chat := gateway.Chat(bot)
	// Phone calls need the user account; without it the bot still serves SMS commands.
	var phone gateway.Phone
	var account *telegram.Account
	if cfg.Calls() {
		account = telegram.NewAccount(cfg.Account, cfg.SessionFile, logger)
		phone = gateway.TelegramAccount{Account: account}
	}

	// An AI can answer calls to the SIMs that have rules for it, and make calls for agents.
	var helper gateway.Assistant
	if cfg.GeminiKey != "" {
		helper = gateway.Gemini{Client: assistant.Client{Key: cfg.GeminiKey}}
	}
	calls := gateway.New(cfg, box, phone, chat, helper, logger)
	jobs = append(jobs, func(ctx context.Context) error {
		setCommands(ctx, bot, calls.Commands(), logger)
		return bot.Poll(ctx, logger, calls.Message, calls.Press)
	})
	if account != nil {
		account.OnIncomingCall(func(in *tgcalls.IncomingCall) {
			if calls.Callback(gateway.IncomingCallback(in)) {
				return
			}
			// Not a recipient, or another call is in progress; the update loop must not wait.
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				_ = in.Reject(ctx)
			}()
		})
		jobs = append(jobs, phoneJob(account.Run, calls.PhoneStopped, logger))
	}

	// Agents have calls made at an address of their own.
	if cfg.Agents.Listen != "" {
		mux := http.NewServeMux()
		mux.Handle("/mcp", agent.Handler(calls.Agents(), cfg.AgentsToken, version))
		jobs = append(jobs, func(ctx context.Context) error {
			serveAgents(ctx, cfg.Agents.Listen, mux, 30*time.Second, logger)
			return nil
		})
	}

	return withStatus(ctx, cfg.RuntimeDir, func() serviceStatus {
		status := serviceStatus{Role: cfg.Role, Storage: "memory", Queue: new(pending.Stats())}
		if reach != nil {
			status.Link = describeLink(reach())
		}
		return status
	}, func(ctx context.Context) error {
		return app.Run(ctx, cfg, pending, box, bot, calls, logger, jobs...)
	})
}

// phoneJob runs the optional phone-call account. It reconnects by itself and returns early
// only when Telegram refuses it; that turns phone calls off, and must not end the service:
// the job reports it once and stays until ctx ends.
func phoneJob(run func(context.Context) error, stopped func(context.Context),
	logger *slog.Logger) func(context.Context) error {
	return func(ctx context.Context) error {
		if err := run(ctx); err != nil && ctx.Err() == nil {
			logger.Error("phone calls are off until the account signs in again with djisimbox setup", "error", err)
			stopped(ctx)
		}
		<-ctx.Done()
		return nil
	}
}

// setCommands fills the bot's command menu; the menu is a convenience, so a failure
// is only logged.
func setCommands(ctx context.Context, bot *telegram.Bot, commands []telegram.Command, logger *slog.Logger) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := bot.SetCommands(ctx, commands); err != nil {
		logger.Warn("bot command menu not set", "error", err)
	}
}

// modemReport is what check finds out about the modems of this machine.
type modemReport struct {
	Modems    []modem.Device `json:"modems"`
	CallAudio []audioReport  `json:"call_audio"`
}

// audioReport is a modem's call-audio path, or why calls cannot use it yet.
type audioReport struct {
	Modem     string `json:"modem"`
	Transport int    `json:"adb_transport,omitempty"`
	Card      int    `json:"sound_card,omitempty"`
	Error     string `json:"error,omitempty"`
}

// addressReport is whether the server answers at one of its addresses, or why not.
type addressReport struct {
	Host  string `json:"host"`
	Error string `json:"error,omitempty"`
}

// check looks at what the machine's role needs, and prints what it found as JSON.
func check(ctx context.Context, cfg *config.Config, logger *slog.Logger) error {
	if err := checkRuntimeFilesystem(cfg.RuntimeDir); err != nil {
		return err
	}
	if cfg.Role != config.RoleModem {
		if err := checkAssistantFiles(cfg.Routes); err != nil {
			return err
		}
	}
	if cfg.Role == config.RoleServer {
		return json.NewEncoder(os.Stdout).Encode(struct {
			Role           string `json:"role"`
			ConfiguredSIMs int    `json:"configured_sims"`
			Listen         string `json:"listen"`
		}{cfg.Role, len(cfg.Routes), cfg.Link.Listen})
	}

	// The other roles have modems here.
	modems, err := checkModems(ctx, logger)
	if err != nil {
		return err
	}
	if cfg.Role == config.RoleAll {
		return json.NewEncoder(os.Stdout).Encode(struct {
			Role           string `json:"role"`
			ConfiguredSIMs int    `json:"configured_sims"`
			modemReport
		}{cfg.Role, len(cfg.Routes), modems})
	}

	// A server that does not answer now may do so later, as a modem without its sound card may.
	addresses := make([]addressReport, len(cfg.Link.Connect))
	var probes sync.WaitGroup
	for i, address := range cfg.Link.Connect {
		probes.Go(func() {
			addresses[i].Host = link.Host(address)
			if err := link.Probe(ctx, cfg.LinkKey, address); err != nil {
				addresses[i].Error = err.Error()
			}
		})
	}
	probes.Wait()
	return json.NewEncoder(os.Stdout).Encode(struct {
		Role string `json:"role"`
		modemReport
		Server []addressReport `json:"server"`
	}{cfg.Role, modems, addresses})
}

// checkAssistantFiles reads the rules of the AI, which the service does only when it answers a call. That is late to
// find out that they cannot be read.
func checkAssistantFiles(routes []config.Route) error {
	for i, route := range routes {
		if route.AssistantFile == "" {
			continue
		}
		rules, err := os.ReadFile(route.AssistantFile)
		if err != nil {
			return fmt.Errorf("read assistant_file of route %d: %w", i+1, err)
		}
		if strings.TrimSpace(string(rules)) == "" {
			return fmt.Errorf("assistant_file of route %d is empty", i+1)
		}
	}
	return nil
}

func checkModems(ctx context.Context, logger *slog.Logger) (modemReport, error) {
	// List the modems, once it is sure that they carry no traffic of the host.
	modems, err := openModems(logger)
	if err != nil {
		return modemReport{}, err
	}
	defer modems.Close()
	devices, err := modems.Devices(ctx)
	if err != nil {
		return modemReport{}, err
	}

	// Pair each with its sound card. SMS work without one, so what is missing is only reported.
	report := modemReport{Modems: devices}
	pairer := voice.Pairer{ADB: voice.RunADB}
	for _, device := range devices {
		path, err := pairer.Pair(ctx, device.Sysfs)
		entry := audioReport{Modem: string(device.Path), Transport: path.Transport, Card: path.Card}
		if err != nil {
			entry.Error = err.Error()
		}
		report.CallAudio = append(report.CallAudio, entry)
	}
	return report, nil
}
