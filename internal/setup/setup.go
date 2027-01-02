// Package setup implements the interactive "djisimbox setup" guide.
package setup

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/samuelncui/djisimbox/internal/config"
	"github.com/samuelncui/djisimbox/internal/modem"
	"github.com/samuelncui/djisimbox/internal/telegram"
)

const (
	tokenAttempts   = 3
	maxTokenFile    = 1024
	apiAttempts     = 3
	loginAttempts   = 3
	pollInterval    = 2 * time.Second
	pollAttempts    = 30
	serviceTimeout  = 60 * time.Second
	maxAPIFile      = 4096
	languagePrompt  = "Language / 语言: 1) 中文  2) English [%d]: "
	languageDefault = config.LanguageChinese

	// Modems are probed one by one after boot, so another can be listed a few seconds
	// after the first: an unattended run wants the list unchanged for this many polls.
	quietPolls = 5
	// ModemManager's MMModemState values: failed, which a modem without a SIM ends in,
	// and initializing, the last one before the SIM has been read.
	modemFailed       = int32(-1)
	modemInitializing = int32(1)
)

// Options are the settings given on the command line.
type Options struct {
	ConfigPath string
	// Language skips the language prompt when set.
	Language string
	// SecretsFile overrides the secrets path of a new configuration; an existing configuration keeps its own.
	SecretsFile string
	// SessionFile overrides the session path of a new configuration, like SecretsFile.
	SessionFile string
	// TokenFile names a file whose first line is the bot token.
	TokenFile string
	// APIFile names a file with TG_API_ID=... and TG_API_HASH=... lines; it sets up phone calls.
	APIFile string
	// Routes are "SIM=USERS" entries: SIM is an ICCID, a phone number or "all"; USERS is a comma-separated user ID list or "-".
	Routes []string
	// Yes never prompts and saves directly.
	Yes bool
	// ServiceConfig is the configuration file the systemd service reads; the service is only touched when ConfigPath is the same file.
	ServiceConfig string
}

// Bot is the part of the Telegram bot the guide needs.
type Bot interface {
	Me(ctx context.Context) (string, error)
	RecentChats(ctx context.Context) ([]telegram.Chat, error)
}

// Account is the part of the phone-call account the guide needs.
type Account interface {
	Me(ctx context.Context) (string, error)
	Login(ctx context.Context, prompts telegram.Prompts) (string, error)
}

// Env carries the guide's inputs, outputs and side effects so tests can replace them.
type Env struct {
	In      io.Reader
	Out     io.Writer
	Devices func(ctx context.Context) ([]modem.Device, error)
	// FactoryModems counts connected modems that ModemManager cannot see until converted.
	FactoryModems func() int
	NewBot        func(token string) (Bot, error)
	NewAccount    func(creds telegram.Credentials, sessionFile string) (Account, error)
	// ServiceInstalled reports whether the systemd unit exists; StartService enables and
	// restarts it, StopService stops it.
	ServiceInstalled func(ctx context.Context) bool
	StartService     func(ctx context.Context) error
	StopService      func(ctx context.Context) error
	// Wait sleeps for d or until ctx ends; nil uses a real timer.
	Wait func(ctx context.Context, d time.Duration) error
}

type session struct {
	ctx  context.Context
	opts Options
	env  Env
	in   *bufio.Reader
	t    *texts
	// currentRoutes are the saved routes being edited.
	currentRoutes []config.Route
	// stopped is set while the guide holds the service stopped, so the bot's chats can be read.
	stopped bool
}

type sim struct {
	ICCID  string
	Number string
}

// Run walks through the configuration and saves it when confirmed.
func Run(ctx context.Context, opts Options, env Env) error {
	// Reject unusable options before any prompt.
	if opts.Language != "" && opts.Language != config.LanguageChinese && opts.Language != config.LanguageEnglish {
		return errors.New("language must be zh-CN or en")
	}
	specs, err := parseRoutes(opts.Routes)
	if err != nil {
		return err
	}
	if env.Wait == nil {
		env.Wait = wait
	}
	s := &session{ctx: ctx, opts: opts, env: env, in: bufio.NewReader(env.In)}

	// Choose the language first so every later message uses it.
	existing, loadErr := loadExisting(opts.ConfigPath)
	language, err := s.chooseLanguage(existing)
	if err != nil {
		return err
	}
	s.t = textsFor(language)

	// Start from the saved configuration, or from a new one.
	next, err := s.startingPoint(existing, loadErr)
	if err != nil {
		return err
	}
	next.Language = language
	s.currentRoutes = next.Routes

	// While the guide reads the bot's chats it holds the service stopped; start it
	// again however the guide ends.
	defer s.resumeService()

	// The bot delivers notifications; the optional account places phone calls.
	bot, botName, err := s.chooseBot(next)
	if err != nil {
		return err
	}
	accountName, err := s.choosePhone(next)
	if err != nil {
		return err
	}

	// Find the SIMs and decide their recipients.
	sims, err := s.findSIMs(next, specs)
	if err != nil {
		return err
	}
	p, err := newPlan(specs, sims, s.numberOf)
	if err != nil {
		return err
	}
	names, err := s.askRecipients(bot, sims, p)
	if err != nil {
		return err
	}
	routes, kept := compose(next.Routes, p, sims)
	s.noteUnconfigured(next.Routes, p, sims)
	next.Routes = routes
	if err := s.askNumbers(next.Routes, sims); err != nil {
		return err
	}
	if kept > 0 {
		s.say(s.t.keptRoutes, kept)
	}

	// Confirm what will be written.
	s.summarize(next, botName, accountName, sims, names)
	if !opts.Yes {
		save, err := s.confirm(s.t.askSave, true)
		if err != nil {
			return err
		}
		if !save {
			s.say("%s", s.t.noChanges)
			return nil
		}
	}

	// Write both files only after they pass the service's own validation.
	if err := ctx.Err(); err != nil {
		return err
	}
	numbers := make(map[string]string, len(sims))
	for _, item := range sims {
		numbers[item.ICCID] = item.Number
	}
	document, credentials, err := render(next, numbers, s.t)
	if err != nil {
		return err
	}
	if err := writeFiles(opts.ConfigPath, next.SecretsFile, document, credentials); err != nil {
		return err
	}
	s.say(s.t.saved, opts.ConfigPath, next.SecretsFile)

	// Apply the new settings to the service.
	return s.updateService()
}

// updateService enables and restarts the service, but only when the saved file is the one it reads.
func (s *session) updateService() error {
	if !s.ownsService() {
		s.say(s.t.serviceNotChanged, s.opts.ConfigPath)
		return nil
	}
	s.stopped = false

	// Cancellation must not abandon a half-applied change, so use a fresh bounded context.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), serviceTimeout)
	defer cancel()
	if !s.env.ServiceInstalled(ctx) {
		s.say("%s", s.t.serviceNotInstalled)
		return nil
	}
	if err := s.env.StartService(ctx); err != nil {
		s.say("%s: %v", s.t.restartFailed, err)
		return fmt.Errorf("start service: %w", err)
	}
	s.say("%s", s.t.serviceStarted)
	return nil
}

// ownsService reports whether the guide edits the file the service reads.
func (s *session) ownsService() bool {
	return filepath.Clean(s.opts.ConfigPath) == filepath.Clean(s.opts.ServiceConfig)
}

// pauseService stops the running service, whose bot would otherwise take the
// messages the guide lists chats from.
func (s *session) pauseService() {
	if s.stopped || !s.ownsService() || s.env.StopService == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), serviceTimeout)
	defer cancel()
	if !s.env.ServiceInstalled(ctx) {
		return
	}
	if err := s.env.StopService(ctx); err != nil {
		return // The list may then come up empty; IDs can still be typed.
	}
	s.stopped = true
	s.say("%s", s.t.servicePaused)
}

// resumeService starts the service the guide stopped when nothing else did.
func (s *session) resumeService() {
	if !s.stopped {
		return
	}
	s.stopped = false
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), serviceTimeout)
	defer cancel()
	if err := s.env.StartService(ctx); err != nil {
		s.say("%s: %v", s.t.restartFailed, err)
	}
}

func wait(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func loadExisting(path string) (*config.Config, error) {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return config.Load(path)
}

func (s *session) chooseLanguage(existing *config.Config) (string, error) {
	// Options and non-interactive runs decide without asking.
	fallback := languageDefault
	if existing != nil {
		fallback = existing.Language
	}
	if s.opts.Language != "" {
		return s.opts.Language, nil
	}
	if s.opts.Yes {
		return fallback, nil
	}

	// Ask until the answer is understood.
	number := 1
	if fallback == config.LanguageEnglish {
		number = 2
	}
	for {
		fmt.Fprintf(s.env.Out, languagePrompt, number)
		line, err := s.readLine()
		if err != nil {
			return "", err
		}
		switch strings.ToLower(line) {
		case "":
			return fallback, nil
		case "1", "zh", "zh-cn":
			return config.LanguageChinese, nil
		case "2", "en":
			return config.LanguageEnglish, nil
		}
	}
}

func (s *session) startingPoint(existing *config.Config, loadErr error) (*config.Config, error) {
	// Edit a working configuration in place. The whole file is written again, without what the guide does not know.
	if existing != nil {
		switch {
		case existing.Role == config.RoleModem:
			return nil, errors.New("this machine has only the modems; run the guide on the one with the role server")
		case existing.Role != config.RoleServer && existing.Split():
			return nil, errors.New("the configuration has a link but no role that uses it; remove one or add the other in " + s.opts.ConfigPath)
		}
		next := *existing
		next.Routes = slices.Clone(existing.Routes)
		return &next, nil
	}

	// A broken file is replaced only on explicit request.
	if loadErr != nil {
		if s.opts.Yes {
			return nil, fmt.Errorf("existing configuration cannot be used: %w", loadErr)
		}
		s.say(s.t.badConfig, loadErr)
		again, err := s.confirm(s.t.startNew, false)
		if err != nil {
			return nil, err
		}
		if !again {
			return nil, errors.New("setup stopped; the existing configuration was not changed")
		}
	}

	fresh := config.Defaults()
	if s.opts.SecretsFile != "" {
		fresh.SecretsFile = s.opts.SecretsFile
	}
	if s.opts.SessionFile != "" {
		fresh.SessionFile = s.opts.SessionFile
	}

	keepSecrets(fresh)
	return fresh, nil
}

// keepSecrets fills in the credentials of cfg's secrets file when that is still valid.
func keepSecrets(cfg *config.Config) {
	data, err := os.ReadFile(cfg.SecretsFile)
	if err != nil || len(data) > 1<<20 {
		return
	}
	saved, err := config.Parse([]byte(fmt.Sprintf("version: %d\n", config.Version)), data)
	if err != nil {
		return
	}
	cfg.BotToken, cfg.Account, cfg.GeminiKey = saved.BotToken, saved.Account, saved.GeminiKey
}

// chooseBot settles the bot token: from --token-file, else the saved one, else a prompt.
// It returns the bot and its username.
func (s *session) chooseBot(next *config.Config) (Bot, string, error) {
	// A token from the command line wins over the saved one and is never re-prompted.
	token, err := providedToken(s.opts.TokenFile)
	if err != nil {
		return nil, "", err
	}
	if token != "" {
		bot, username, err := s.verify(token)
		if unreachable(err) {
			return nil, "", errUnreachable
		}
		if err != nil {
			return nil, "", fmt.Errorf("bot token from the token file: %w", err)
		}
		next.BotToken = token
		s.say(s.t.botReady, username)
		return bot, username, nil
	}

	// Keep the saved bot; --token-file changes it. Only a refusal of the token leads to a new one.
	if next.BotToken != "" {
		bot, username, err := s.verifyReachable(next.BotToken)
		switch {
		case err == nil:
			s.say(s.t.botReady, username)
			return bot, username, nil
		case !refused(err):
			return nil, "", err
		case s.opts.Yes:
			return nil, "", fmt.Errorf("saved bot token: %w; use --token-file PATH", err)
		}
		s.say(s.t.savedRejected, err)
	}
	if s.opts.Yes {
		return nil, "", errors.New("no bot token available; use --token-file PATH")
	}

	// Ask for a new token a few times.
	for range tokenAttempts {
		s.say("%s", s.t.askToken)
		token, err := s.secret()
		if err != nil {
			return nil, "", err
		}
		if !config.ValidBotToken(token) {
			s.say("%s", s.t.badToken)
			continue
		}
		bot, username, err := s.verifyReachable(token)
		if errors.Is(err, errUnreachable) || errors.Is(err, context.Canceled) {
			return nil, "", err
		}
		if err != nil {
			s.say(s.t.tokenRejected, err)
			continue
		}
		next.BotToken = token
		s.say(s.t.botReady, username)
		return bot, username, nil
	}
	return nil, "", errors.New(s.t.tooManyTokens)
}

// verify checks the token format and asks Telegram who owns it. Its errors never contain the token.
func (s *session) verify(token string) (Bot, string, error) {
	if !config.ValidBotToken(token) {
		return nil, "", errors.New("not a valid bot token")
	}
	bot, err := s.env.NewBot(token)
	if err != nil {
		return nil, "", err
	}
	username, err := bot.Me(s.ctx)
	if err != nil {
		return nil, "", err
	}
	return bot, username, nil
}

// verifyReachable is verify, offering to retry for as long as Telegram cannot be reached.
func (s *session) verifyReachable(token string) (Bot, string, error) {
	for {
		bot, username, err := s.verify(token)
		if !unreachable(err) {
			return bot, username, err
		}
		if err := s.retryUnreachable(); err != nil {
			return nil, "", err
		}
	}
}

// refused reports an answer from Telegram that trying again would not change.
func refused(err error) bool {
	var failure *telegram.Error
	return errors.As(err, &failure) && failure.Permanent
}

// providedToken reads the token from the first line of path; it returns "" when no file is given.
func providedToken(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open token file: %w", err)
	}
	defer file.Close()
	line, err := bufio.NewReader(io.LimitReader(file, maxTokenFile)).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("read token file: %w", err)
	}
	return strings.TrimSpace(line), nil
}

// choosePhone decides whether phone calls are set up, signing their account in when
// they are. It returns the account's name for the summary, or "" without phone calls.
// --api-file sets them up; saved settings are kept; otherwise the guide asks.
func (s *session) choosePhone(next *config.Config) (string, error) {
	if s.opts.APIFile == "" && !next.Calls() {
		if s.opts.Yes {
			return "", nil
		}
		want, err := s.confirm(s.t.askCalls, false)
		if err != nil || !want {
			return "", err
		}
	}
	return s.chooseAccount(next)
}

// chooseAccount settles the API application and makes sure the account is signed in.
// It returns the account's display name. A saved setup whose account is signed out can
// also be turned off, or is kept as it is by a non-interactive run.
func (s *session) chooseAccount(next *config.Config) (string, error) {
	saved := next.Calls()
	creds, err := s.apiCredentials(next.Account)
	if err != nil {
		return "", err
	}
	next.Account = creds
	if err := prepareSessionDir(next.SessionFile); err != nil {
		return "", err
	}
	account, err := s.env.NewAccount(creds, next.SessionFile)
	if err != nil {
		return "", err
	}

	// Reuse a saved login; a network failure says nothing about it, so let the user decide.
	for {
		name, err := account.Me(s.ctx)
		if err == nil {
			s.say(s.t.accountReady, name)
			return name, nil
		}
		if telegram.NotLoggedIn(err) {
			break
		}
		if !unreachable(err) {
			return "", fmt.Errorf("check the Telegram account: %w", err)
		}
		if err := s.retryUnreachable(); err != nil {
			return "", err
		}
	}
	// Without a terminal nobody can type a login code. The service runs without calls
	// while a saved account is signed out, so only a new setup has to fail.
	switch {
	case s.opts.Yes && saved:
		s.say("%s", s.t.keptSignedOut)
		return s.t.signedOut, nil
	case s.opts.Yes:
		return "", errors.New("the Telegram account is not signed in; run sudo djisimbox setup once interactively")
	case saved && s.opts.APIFile == "":
		again, err := s.confirm(s.t.askSignIn, true)
		if err != nil {
			return "", err
		}
		if !again {
			next.Account = telegram.Credentials{}
			return "", nil
		}
	}

	// Sign in; the code and password stay in this process.
	s.say("%s", s.t.needLogin)
	for range loginAttempts {
		name, err := account.Login(s.ctx, telegram.Prompts{
			Phone: func() (string, error) {
				s.say("%s", s.t.askPhone)
				return s.readLine()
			},
			Code: func(sentTo string) (string, error) {
				where := map[string]string{"app": s.t.codeSentApp, "sms": s.t.codeSentSMS}[sentTo]
				if where == "" {
					where = s.t.codeSentOther
				}
				s.say(s.t.askCode, where)
				return s.readLine()
			},
			Password: func() (string, error) {
				s.say("%s", s.t.askPassword)
				return s.secret()
			},
		})
		if err == nil {
			if err := giveToService(next.SessionFile); err != nil {
				return "", err
			}
			s.say(s.t.accountReady, name)
			return name, nil
		}
		if s.ctx.Err() != nil {
			return "", s.ctx.Err()
		}
		if unreachable(err) {
			if err := s.retryUnreachable(); err != nil {
				return "", err
			}
			continue
		}
		s.say(s.t.loginRejected, err)
	}
	return "", errors.New("login failed")
}

// apiCredentials takes the api_id and api_hash from --api-file, the saved secrets, or a prompt.
func (s *session) apiCredentials(saved telegram.Credentials) (telegram.Credentials, error) {
	provided, err := providedCredentials(s.opts.APIFile)
	if err != nil {
		return telegram.Credentials{}, err
	}
	if provided != (telegram.Credentials{}) {
		if !config.ValidCredentials(provided) {
			return telegram.Credentials{}, errors.New("the API file needs TG_API_ID and a 32-character TG_API_HASH")
		}
		return provided, nil
	}
	if config.ValidCredentials(saved) {
		return saved, nil
	}
	if s.opts.Yes {
		return telegram.Credentials{}, errors.New("no Telegram API settings available; use --api-file PATH")
	}
	for range apiAttempts {
		s.say("%s", s.t.askAPIID)
		line, err := s.readLine()
		if err != nil {
			return telegram.Credentials{}, err
		}
		id, _ := strconv.Atoi(line)
		s.say("%s", s.t.askAPIHash)
		hash, err := s.secret()
		if err != nil {
			return telegram.Credentials{}, err
		}
		creds := telegram.Credentials{APIID: id, APIHash: strings.ToLower(hash)}
		if config.ValidCredentials(creds) {
			return creds, nil
		}
		s.say("%s", s.t.badAPI)
	}
	return telegram.Credentials{}, errors.New(s.t.tooManyAPI)
}

func (s *session) retryUnreachable() error {
	if s.opts.Yes {
		return errUnreachable
	}
	s.say("%s", s.t.cannotReach)
	again, err := s.confirm(s.t.retryPrompt, true)
	if err != nil {
		return err
	}
	if !again {
		return errUnreachable
	}
	return nil
}

var errUnreachable = errors.New("cannot reach Telegram: check the network connection")

// unreachable reports a transport failure, as opposed to an answer from Telegram or a local rejection.
func unreachable(err error) bool {
	var failure *telegram.Error
	return errors.As(err, &failure) && failure.Code == 0 && !failure.Permanent
}

// providedCredentials reads TG_API_ID and TG_API_HASH lines from path; it returns zero values when no file is given.
func providedCredentials(path string) (telegram.Credentials, error) {
	if path == "" {
		return telegram.Credentials{}, nil
	}
	file, err := os.Open(path)
	if err != nil {
		return telegram.Credentials{}, fmt.Errorf("open API file: %w", err)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxAPIFile))
	if err != nil {
		return telegram.Credentials{}, fmt.Errorf("read API file: %w", err)
	}
	var creds telegram.Credentials
	for _, line := range strings.Split(string(data), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		value = strings.Trim(strings.TrimSpace(value), `"'`)
		switch {
		case !ok:
		case strings.TrimSpace(key) == "TG_API_ID":
			creds.APIID, _ = strconv.Atoi(value)
		case strings.TrimSpace(key) == "TG_API_HASH":
			creds.APIHash = strings.ToLower(value)
		}
	}
	return creds, nil
}

func (s *session) findSIMs(saved *config.Config, specs []routeSpec) ([]sim, error) {
	// The server has no modems, so the SIMs are those of the configuration.
	if saved.Role == config.RoleServer {
		sims := make([]sim, 0, len(saved.Routes))
		for _, route := range saved.Routes {
			sims = append(sims, sim{ICCID: route.ICCID, Number: route.Number})
		}
		s.listSIMs(sims)
		return sims, nil
	}
	for {
		// List the modems once they are ready, and say what each of them offers.
		devices, err := s.waitModems(specs)
		if err != nil {
			return nil, err
		}
		sims := simsOf(devices)
		s.listSIMs(sims)
		s.reportUnusable(devices)
		if s.opts.Yes || len(sims) > 0 {
			return sims, nil
		}

		// Wait for the user to connect a SIM.
		s.say("%s", s.t.noSIM)
		line, err := s.readLine()
		if err != nil {
			return nil, err
		}
		if strings.EqualFold(line, "q") {
			return nil, errors.New(s.t.noSIMQuit)
		}
	}
}

// waitModems lists the modems, polling while one is still starting. Without a terminal
// nobody can retry, so it also waits for the list to settle and the routes to resolve.
// It gives up waiting after pollAttempts and returns what there is.
func (s *session) waitModems(specs []routeSpec) ([]modem.Device, error) {
	var listed []string
	quiet := 0
	for attempt := 1; ; attempt++ {
		// List the modems and count the polls during which the list stayed the same.
		devices, err := s.env.Devices(s.ctx)
		if err != nil {
			return nil, fmt.Errorf("list modems: %w", err)
		}
		paths := make([]string, 0, len(devices))
		for _, device := range devices {
			paths = append(paths, string(device.Path))
		}
		slices.Sort(paths) // Modems are listed in no particular order.
		quiet++
		if attempt == 1 || !slices.Equal(paths, listed) {
			listed, quiet = paths, 0
		}

		// Stop once nothing more is expected.
		ready := !slices.ContainsFunc(devices, starting)
		if s.opts.Yes {
			ready = ready && quiet >= quietPolls && s.simsReady(specs, len(devices), simsOf(devices))
		}
		if ready || attempt >= pollAttempts {
			return devices, nil
		}
		if attempt == 1 {
			s.say("%s", s.t.waitingSIM)
		}
		if err := s.env.Wait(s.ctx, pollInterval); err != nil {
			return nil, err
		}
	}
}

// starting reports a modem that may still be about to show its SIM.
func starting(device modem.Device) bool {
	return device.SIMID == "" && device.State != modemFailed && device.State <= modemInitializing
}

// simsOf returns the SIMs of the modems; only a SIM with an identifier can be routed.
func simsOf(devices []modem.Device) []sim {
	var sims []sim
	for _, device := range devices {
		if device.SIMID != "" {
			sims = append(sims, sim{ICCID: device.SIMID, Number: device.OwnNumber})
		}
	}
	return sims
}

// reportUnusable names the modems without a SIM and counts those still to be converted.
func (s *session) reportUnusable(devices []modem.Device) {
	for _, device := range devices {
		if device.SIMID != "" {
			continue
		}
		// The last element of the path is the number mmcli knows the modem by.
		name := path.Base(string(device.Path))
		if device.Model != "" {
			name = fmt.Sprintf(s.t.modemModel, name, device.Model)
		}
		s.say(s.t.emptyModem, name)
	}
	if count := s.env.FactoryModems(); count > 0 {
		s.say(s.t.factoryModems, count)
	}
}

// simsReady reports whether the routes can be resolved; ICCID routes never need a listed modem.
func (s *session) simsReady(specs []routeSpec, modems int, sims []sim) bool {
	if _, err := newPlan(specs, sims, s.numberOf); err != nil {
		return false
	}
	if modems > 0 {
		return true
	}
	return len(specs) > 0 &&
		!slices.ContainsFunc(specs, func(spec routeSpec) bool { return !config.ValidICCID(spec.target) })
}

func (s *session) listSIMs(sims []sim) {
	if len(sims) == 0 {
		return
	}
	s.say("%s", s.t.simsFound)
	for _, item := range sims {
		s.say("  %s", s.simLabel(s.numberOf(item), item.ICCID))
	}
}

func (s *session) simLabel(number, iccid string) string {
	if number == "" {
		number = s.t.numberUnknown
	}
	return fmt.Sprintf(s.t.simLabel, number, iccid[max(0, len(iccid)-4):])
}

// askRecipients prompts for every connected SIM that the options did not settle.
// It returns the chat names seen, for display.
func (s *session) askRecipients(bot Bot, sims []sim, p *plan) (map[int64]string, error) {
	// Only list chats when someone has to choose from them.
	var pending []sim
	for _, item := range sims {
		if _, done := p.set[item.ICCID]; !done {
			pending = append(pending, item)
		}
	}
	names := map[int64]string{}
	if s.opts.Yes || len(pending) == 0 {
		return names, nil
	}
	s.pauseService()
	list := &chatList{names: names}
	s.refreshChats(bot, list)

	// Ask per SIM.
	for _, item := range pending {
		recipients, decided, err := s.askSIM(bot, item, list)
		if err != nil {
			return nil, err
		}
		if decided {
			p.put(item.ICCID, recipients)
		}
	}
	return names, nil
}

// chatList is the list the user picks numbers from, and every name seen so far.
type chatList struct {
	chats []telegram.Chat
	names map[int64]string
}

// refreshChats loads and prints the people who recently wrote to the bot; a failure
// only empties the list.
func (s *session) refreshChats(bot Bot, list *chatList) {
	chats, err := bot.RecentChats(s.ctx)
	list.chats = chats
	for _, chat := range list.chats {
		list.names[chat.ID] = chat.Name
	}
	switch {
	case err != nil:
		s.say("%s", s.t.chatsFailed)
	case len(list.chats) == 0:
		s.say("%s", s.t.chatsEmpty)
	default:
		s.say("%s", s.t.chatsHeader)
		for i, chat := range list.chats {
			s.say("  %d) %s", i+1, chatLabel(chat))
		}
	}
}

func chatLabel(chat telegram.Chat) string {
	if chat.Name == "" {
		return strconv.FormatInt(chat.ID, 10)
	}
	return fmt.Sprintf("%s (%d)", chat.Name, chat.ID)
}

// askSIM returns the recipients for one SIM; decided is false when the current state stays as it is.
func (s *session) askSIM(bot Bot, item sim, list *chatList) (recipients []string, decided bool, err error) {
	cfgRoute := s.currentRoute(item.ICCID)
	for {
		// Show the SIM and its current recipients.
		s.say("")
		s.say("%s", s.simLabel(s.numberOf(item), item.ICCID))
		if cfgRoute != nil {
			s.say(s.t.currentRecips, s.recipientNames(cfgRoute.Recipients, list))
			s.say("%s", s.t.hintKeep)
		} else {
			s.say("%s", s.t.hintSkip)
		}
		line, err := s.readLine()
		if err != nil {
			return nil, false, err
		}

		// Interpret the answer.
		switch {
		case line == "":
			return nil, false, nil
		case strings.EqualFold(line, "r"):
			s.refreshChats(bot, list)
		case line == "-":
			return nil, true, nil
		default:
			ids, bad := parseChoice(line, list.chats)
			if bad != "" {
				s.say(s.t.badRecipients, bad)
				continue
			}
			return ids, true, nil
		}
	}
}

// askNumbers asks for the phone number of each forwarded SIM that reports none and
// has none configured, so notices can name it by number rather than by ICCID.
func (s *session) askNumbers(routes []config.Route, sims []sim) error {
	if s.opts.Yes {
		return nil
	}
	for i, route := range routes {
		if route.Number != "" || !slices.ContainsFunc(sims, func(item sim) bool { return item.ICCID == route.ICCID && item.Number == "" }) {
			continue
		}
		for {
			s.say(s.t.askNumber, s.simLabel("", route.ICCID))
			line, err := s.readLine()
			if err != nil {
				return err
			}
			number := strings.NewReplacer(" ", "", "-", "").Replace(line)
			if number == "" || config.ValidNumber(number) {
				routes[i].Number = number
				break
			}
			s.say("%s", s.t.badNumber)
		}
	}
	return nil
}

// numberOf is a SIM's phone number as it reports it, else as configured.
func (s *session) numberOf(item sim) string {
	if item.Number != "" {
		return item.Number
	}
	if route := s.currentRoute(item.ICCID); route != nil {
		return route.Number
	}
	return ""
}

// currentRoute returns the saved route for iccid, if any.
func (s *session) currentRoute(iccid string) *config.Route {
	for _, route := range s.currentRoutes {
		if route.ICCID == iccid {
			return &route
		}
	}
	return nil
}
