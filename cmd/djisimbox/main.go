// Command djisimbox forwards stored incoming SMS to explicitly configured Telegram chats.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"

	"github.com/samuelncui/djisimbox/internal/config"
	"github.com/samuelncui/djisimbox/internal/modem"
	"github.com/samuelncui/djisimbox/internal/setup"
	"github.com/samuelncui/djisimbox/internal/telegram"
)

var version = "dev"

const defaultConfigPath = "/etc/djisimbox/config.yaml"

const usage = `djisimbox forwards the SMS and calls of SIM cards to Telegram.

Usage: djisimbox COMMAND [OPTIONS]

Commands:
  run      do the work; the system service runs this
  check    see whether this machine is ready to run
  status   see how the running service is doing
  setup    set it up step by step; djisimbox setup --help lists the options
  version  print the version

Options of run, check and status:
  --config PATH  the configuration (default ` + defaultConfigPath + `)
  --role ROLE    what this machine does, instead of the role in the configuration:
                   all     everything (default)
                   modem   only the modems; the server does the rest
                   server  everything but the modems, which connect from another machine
  --verbose      log more (only run)
`

// errCanceled reports that the user interrupted setup.
var errCanceled = errors.New("canceled")

func main() {
	// Keep operational logs structured and free of SMS bodies and credentials.
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	err := execute(os.Args[1:], logger)
	if err == nil {
		return
	}
	if errors.Is(err, errCanceled) {
		fmt.Fprintln(os.Stderr, "Canceled / 已取消")
		os.Exit(130)
	}

	// The service writes a log; people run the other commands and read plain text.
	if os.Args[1] == "run" {
		logger.Error("djisimbox stopped", "error", err)
	} else {
		fmt.Fprintln(os.Stderr, "Error:", err)
	}
	os.Exit(1)
}

func execute(args []string, logger *slog.Logger) error {
	// Explain the commands rather than starting a service on an accidental invocation.
	if len(args) == 0 {
		args = []string{"help"}
	}
	command, args := args[0], args[1:]
	switch command {
	case "run", "check", "status":
		return executeForRole(command, args, logger)
	case "setup":
		return runSetup(args, logger)
	case "version", "--version":
		fmt.Fprintln(os.Stdout, version)
		return nil
	case "help", "--help", "-h":
		fmt.Fprint(os.Stdout, usage)
		return nil
	default:
		return fmt.Errorf("unknown command %q; djisimbox help lists the commands", command)
	}
}

// executeForRole runs a command that depends on what this machine does.
func executeForRole(command string, args []string, logger *slog.Logger) error {
	// The options are the same for all of them.
	flags := flag.NewFlagSet("djisimbox "+command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	path := flags.String("config", defaultConfigPath, "")
	role := flags.String("role", "", "")
	verbose := false
	if command == "run" {
		flags.BoolVar(&verbose, "verbose", false, "")
	}
	err := flags.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(os.Stdout, usage)
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w; djisimbox help lists the options", err)
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected argument %q; djisimbox help lists the options", flags.Arg(0))
	}

	// The configuration is complete for the role, or refused here.
	cfg, err := config.LoadRole(*path, *role)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	switch command {
	case "status":
		return printStatus(ctx, cfg.RuntimeDir)
	case "check":
		return check(ctx, cfg, logger)
	}
	if verbose {
		logger = slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	return run(ctx, cfg, logger)
}

// routeFlags collects every repeated -route option.
type routeFlags []string

func (r *routeFlags) String() string { return strings.Join(*r, " ") }

func (r *routeFlags) Set(value string) error {
	*r = append(*r, value)
	return nil
}

func runSetup(args []string, logger *slog.Logger) error {
	// Parse options; tokens, API settings and login answers are never accepted as arguments.
	flags := flag.NewFlagSet("djisimbox setup", flag.ContinueOnError)
	var opts setup.Options
	var routes routeFlags
	flags.StringVar(&opts.ConfigPath, "config", "/etc/djisimbox/config.yaml", "configuration file")
	flags.StringVar(&opts.Language, "language", "", "language, zh-CN or en (skips the language prompt)")
	flags.StringVar(&opts.TokenFile, "token-file", "", "read the bot token from the first line of `PATH`")
	flags.StringVar(&opts.APIFile, "api-file", "", "set up phone calls with the TG_API_ID and TG_API_HASH lines of `PATH`")
	flags.Var(&routes, "route", "`SIM=USERS`, repeatable; SIM is an ICCID, a phone number as the guide shows it, or all; USERS is comma-separated Telegram user IDs or - to remove the route")
	flags.BoolVar(&opts.Yes, "yes", false, "never prompt; use the existing configuration for anything not given and save directly")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return fmt.Errorf("parse command options: %w", err)
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	opts.Routes = routes
	opts.ServiceConfig = defaultConfigPath
	if os.Geteuid() != 0 {
		return errors.New("run with sudo")
	}

	// Wire the guide to the real terminal, modems, Telegram and systemd. Losing the terminal, as
	// when SSH drops, ends the guide like the others do, so that it starts a service it had stopped.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt, syscall.SIGHUP)
	defer stop()
	err := setup.Run(ctx, opts, setup.Env{
		In:  os.Stdin,
		Out: os.Stdout,
		Devices: func(ctx context.Context) ([]modem.Device, error) {
			inbox, err := modem.Open(logger)
			if err != nil {
				return nil, err
			}
			defer inbox.Close()
			return inbox.Devices(ctx)
		},
		FactoryModems: modem.FactoryModems,
		NewBot: func(token string) (setup.Bot, error) {
			return telegram.NewBot(token, nil)
		},
		NewAccount: func(creds telegram.Credentials, sessionFile string) (setup.Account, error) {
			return telegram.NewAccount(creds, sessionFile, nil), nil
		},
		ServiceInstalled: func(ctx context.Context) bool {
			return exec.CommandContext(ctx, "systemctl", "cat", "djisimbox").Run() == nil
		},
		StartService: func(ctx context.Context) error {
			// Enable for boot, then restart, which also starts a stopped service.
			for _, action := range []string{"enable", "restart"} {
				if err := exec.CommandContext(ctx, "systemctl", action, "djisimbox").Run(); err != nil {
					return fmt.Errorf("systemctl %s: %w", action, err)
				}
			}
			return nil
		},
		StopService: func(ctx context.Context) error {
			return exec.CommandContext(ctx, "systemctl", "stop", "djisimbox").Run()
		},
	})
	if errors.Is(err, context.Canceled) {
		return errCanceled
	}
	return err
}
