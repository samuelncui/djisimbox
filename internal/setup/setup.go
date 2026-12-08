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
	apiAttempts     = 3
	loginAttempts   = 3
	pollInterval    = 2 * time.Second
	pollAttempts    = 30
	serviceTimeout  = 60 * time.Second
	maxAPIFile      = 4096
	languagePrompt  = "Language / 语言: 1) 中文  2) English [%d]: "
	languageDefault = config.LanguageChinese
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
	// APIFile names a file with TG_API_ID=... and TG_API_HASH=... lines.
	APIFile string
	// Routes are "SIM=USERS" entries: SIM is an ICCID, a phone number or "all"; USERS is a comma-separated user ID list or "-".
	Routes []string
	// Yes never prompts and saves directly.
	Yes bool
	// ServiceConfig is the configuration file the systemd service reads; the service is only touched when ConfigPath is the same file.
	ServiceConfig string
}

// Account is the part of the Telegram account the guide needs.
type Account interface {
	Me(ctx context.Context) (string, error)
	Login(ctx context.Context, prompts telegram.Prompts) (string, error)
	Contacts(ctx context.Context) ([]telegram.Chat, error)
}

// Env carries the guide's inputs, outputs and side effects so tests can replace them.
type Env struct {
	In         io.Reader
	Out        io.Writer
	Devices    func(ctx context.Context) ([]modem.Device, error)
	NewAccount func(creds telegram.Credentials, sessionFile string) (Account, error)
	// ServiceInstalled reports whether the systemd unit exists; StartService enables and restarts it.
	ServiceInstalled func(ctx context.Context) bool
	StartService     func(ctx context.Context) error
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

	// Sign in the account that will deliver notifications.
	account, accountName, err := s.chooseAccount(next)
	if err != nil {
		return err
	}

	// Find the SIMs and decide their recipients.
	sims, err := s.findSIMs(specs)
	if err != nil {
		return err
	}
	p, err := newPlan(specs, sims)
	if err != nil {
		return err
	}
	names, err := s.askRecipients(account, sims, p)
	if err != nil {
		return err
	}
	routes, kept := compose(next.Routes, p, sims)
	s.noteUnconfigured(next.Routes, p, sims)
	next.Routes = routes
	if kept > 0 {
		s.say(s.t.keptRoutes, kept)
	}

	// Confirm what will be written.
	s.summarize(next, accountName, sims, names)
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
	if filepath.Clean(s.opts.ConfigPath) != filepath.Clean(s.opts.ServiceConfig) {
		s.say(s.t.serviceNotChanged, s.opts.ConfigPath)
		return nil
	}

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
	// Edit a working configuration in place.
	if existing != nil {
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

	// Keep the API settings when the old secrets file is still valid.
	fresh.Account = savedCredentials(fresh.SecretsFile)
	return fresh, nil
}

// savedCredentials returns the API settings of a valid secrets file, or none.
func savedCredentials(path string) telegram.Credentials {
	data, err := os.ReadFile(path)
	if err != nil || len(data) > 1<<20 {
		return telegram.Credentials{}
	}
	parsed, err := config.Parse([]byte(fmt.Sprintf("version: %d\n", config.Version)), data)
	if err != nil {
		return telegram.Credentials{}
	}
	return parsed.Account
}

// chooseAccount settles the API application and makes sure the account is signed in.
// It returns a ready account and its display name.
func (s *session) chooseAccount(next *config.Config) (Account, string, error) {
	creds, err := s.apiCredentials(next.Account)
	if err != nil {
		return nil, "", err
	}
	next.Account = creds
	if err := prepareSessionDir(next.SessionFile); err != nil {
		return nil, "", err
	}
	account, err := s.env.NewAccount(creds, next.SessionFile)
	if err != nil {
		return nil, "", err
	}

	// Reuse a saved login; a network failure says nothing about it, so let the user decide.
	for {
		name, err := account.Me(s.ctx)
		if err == nil {
			s.say(s.t.accountReady, name)
			return account, name, nil
		}
		if telegram.NotLoggedIn(err) {
			break
		}
		if !unreachable(err) {
			return nil, "", fmt.Errorf("check the Telegram account: %w", err)
		}
		if err := s.retryUnreachable(); err != nil {
			return nil, "", err
		}
	}
	if s.opts.Yes {
		return nil, "", errors.New("the Telegram account is not signed in; run sudo djisimbox setup once interactively")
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
				return nil, "", err
			}
			s.say(s.t.accountReady, name)
			return account, name, nil
		}
		if s.ctx.Err() != nil {
			return nil, "", s.ctx.Err()
		}
		if unreachable(err) {
			if err := s.retryUnreachable(); err != nil {
				return nil, "", err
			}
			continue
		}
		s.say(s.t.loginRejected, err)
	}
	return nil, "", errors.New("login failed")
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
		return errors.New(errUnreachable)
	}
	s.say("%s", s.t.cannotReach)
	again, err := s.confirm(s.t.retryPrompt, true)
	if err != nil {
		return err
	}
	if !again {
		return errors.New(errUnreachable)
	}
	return nil
}

const errUnreachable = "cannot reach Telegram: check the network connection"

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

func (s *session) findSIMs(specs []routeSpec) ([]sim, error) {
	waited := false
	for attempt := 1; ; attempt++ {
		// List modems; only SIMs with an identifier can be routed.
		devices, err := s.env.Devices(s.ctx)
		if err != nil {
			return nil, fmt.Errorf("list modems: %w", err)
		}
		var sims []sim
		for _, device := range devices {
			if device.SIMID != "" {
				sims = append(sims, sim{ICCID: device.SIMID, Number: device.OwnNumber})
			}
		}

		// A non-interactive run right after boot may see modems before their SIMs are ready.
		if s.opts.Yes {
			if s.simsReady(specs, sims) || attempt >= pollAttempts {
				s.listSIMs(sims)
				return sims, nil
			}
			if !waited {
				s.say("%s", s.t.waitingSIM)
				waited = true
			}
			if err := s.env.Wait(s.ctx, pollInterval); err != nil {
				return nil, err
			}
			continue
		}
		if len(sims) > 0 {
			s.listSIMs(sims)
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

// simsReady reports whether the routes can be resolved; ICCID routes never need a connected SIM.
func (s *session) simsReady(specs []routeSpec, sims []sim) bool {
	if _, err := newPlan(specs, sims); err != nil {
		return false
	}
	if len(sims) > 0 {
		return true
	}
	return len(specs) > 0 && !slices.ContainsFunc(specs, func(spec routeSpec) bool { return !isICCID(spec.target) })
}

func (s *session) listSIMs(sims []sim) {
	if len(sims) == 0 {
		return
	}
	s.say("%s", s.t.simsFound)
	for _, item := range sims {
		s.say("  %s", s.simLabel(item.Number, item.ICCID))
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
func (s *session) askRecipients(account Account, sims []sim, p *plan) (map[int64]string, error) {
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
	list := &chatList{}
	s.refreshChats(account, list)
	for _, item := range list.chats {
		names[item.ID] = item.Name
	}

	// Ask per SIM.
	for _, item := range pending {
		recipients, decided, err := s.askSIM(account, item, list)
		if err != nil {
			return nil, err
		}
		if decided {
			p.put(item.ICCID, recipients)
		}
	}
	return names, nil
}

type chatList struct {
	chats  []telegram.Chat
	failed bool
}

// refreshChats loads and prints the account's contacts; a failure only disables the list.
func (s *session) refreshChats(account Account, list *chatList) {
	chats, err := account.Contacts(s.ctx)
	list.chats, list.failed = chats, err != nil
	switch {
	case list.failed:
		s.say("%s", s.t.chatsFailed)
	case len(chats) == 0:
		s.say("%s", s.t.chatsEmpty)
	default:
		s.say("%s", s.t.chatsHeader)
		for i, chat := range chats {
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
func (s *session) askSIM(account Account, item sim, list *chatList) (recipients []string, decided bool, err error) {
	cfgRoute := s.currentRoute(item.ICCID)
	for {
		// Show the SIM and its current recipients.
		s.say("")
		s.say("%s", s.simLabel(item.Number, item.ICCID))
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
		case line == "" && cfgRoute != nil:
			return nil, false, nil
		case line == "" && len(list.chats) == 0 && !list.failed:
			s.refreshChats(account, list)
		case line == "":
			return nil, false, nil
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

// currentRoute returns the saved route for iccid, if any.
func (s *session) currentRoute(iccid string) *config.Route {
	for _, route := range s.currentRoutes {
		if route.ICCID == iccid {
			return &route
		}
	}
	return nil
}
