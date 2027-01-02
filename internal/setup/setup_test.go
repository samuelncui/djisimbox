package setup

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/djisimbox/internal/config"
	"github.com/samuelncui/djisimbox/internal/modem"
	"github.com/samuelncui/djisimbox/internal/telegram"
)

const (
	token    = "123456789:abababababababababababab"
	apiID    = "123456"
	apiHash  = "abababababababababababababababab"
	phone    = "+6581234567"
	code     = "98899"
	password = "two-step-secret"
	iccidA   = "89860000000000000001"
	iccidB   = "89860000000000000002"
	iccidC   = "89860000000000000003"
	numberA  = "+6591234567"
	numberB  = "+8613800000001"
)

// fakeAccount stands in for the Telegram account and records what the guide asked it.
type fakeAccount struct {
	name         string
	loggedIn     bool
	needPassword bool
	// failLogins rejects that many login attempts before one succeeds.
	failLogins int
	meErr      error

	mes, logins            int
	phones, codes, secrets []string
}

func (a *fakeAccount) Me(context.Context) (string, error) {
	a.mes++
	if a.meErr != nil {
		return "", a.meErr
	}
	if !a.loggedIn {
		return "", &telegram.Error{Code: 401, Permanent: true}
	}
	return a.name, nil
}

func (a *fakeAccount) Login(_ context.Context, prompts telegram.Prompts) (string, error) {
	a.logins++
	number, err := prompts.Phone()
	if err != nil {
		return "", err
	}
	got, err := prompts.Code("app")
	if err != nil {
		return "", err
	}
	a.phones, a.codes = append(a.phones, number), append(a.codes, got)
	if a.needPassword {
		secret, err := prompts.Password()
		if err != nil {
			return "", err
		}
		a.secrets = append(a.secrets, secret)
	}
	if a.failLogins > 0 {
		a.failLogins--
		return "", &telegram.Error{Code: 400, Permanent: true}
	}
	a.loggedIn = true
	return a.name, nil
}

// fakeBot stands in for the bot: its name and the chats that wrote to it.
type fakeBot struct {
	name     string
	chats    []telegram.Chat
	chatsErr error
	lists    int
	// meErrs fail that many Me calls, in order.
	meErrs []error
	// later replaces chats from the second listing on, as when someone writes meanwhile.
	later []telegram.Chat
}

func (b *fakeBot) Me(context.Context) (string, error) {
	if len(b.meErrs) > 0 {
		err := b.meErrs[0]
		b.meErrs = b.meErrs[1:]
		return "", err
	}
	return b.name, nil
}

func (b *fakeBot) RecentChats(context.Context) ([]telegram.Chat, error) {
	b.lists++
	if b.lists > 1 && b.later != nil {
		return b.later, b.chatsErr
	}
	return b.chats, b.chatsErr
}

type harness struct {
	t         *testing.T
	dir       string
	out       bytes.Buffer
	devices   []modem.Device
	bot       *fakeBot
	tokens    []string
	account   *fakeAccount
	creds     []telegram.Credentials
	sessions  []string
	installed bool
	starts    int
	stops     int
	waits     int
	// appearAfter hides the SIMs until that many waits happened.
	appearAfter int
	// listing overrides devices by the number of waits so far.
	listing func(waits int) []modem.Device
	factory int
}

func newHarness(t *testing.T) *harness {
	return &harness{
		t:       t,
		dir:     t.TempDir(),
		devices: []modem.Device{{SIMID: iccidA, OwnNumber: numberA}},
		bot:     &fakeBot{name: "example_bot", chats: []telegram.Chat{{ID: 700000001, Name: "Bob Stone"}}},
		account: &fakeAccount{name: "Phone Box"},
	}
}

// signedIn makes the account already logged in, as after an earlier setup.
func (h *harness) signedIn() *harness {
	h.account.loggedIn = true
	return h
}

func (h *harness) configPath() string  { return filepath.Join(h.dir, "config.yaml") }
func (h *harness) secretsPath() string { return filepath.Join(h.dir, "secrets.yaml") }
func (h *harness) sessionPath() string { return filepath.Join(h.dir, "state", "telegram-session.json") }

func (h *harness) env(in io.Reader) Env {
	return Env{
		In:  in,
		Out: &h.out,
		Devices: func(context.Context) ([]modem.Device, error) {
			if h.listing != nil {
				return h.listing(h.waits), nil
			}
			if h.waits < h.appearAfter {
				return nil, nil
			}
			return h.devices, nil
		},
		FactoryModems: func() int { return h.factory },
		NewBot: func(value string) (Bot, error) {
			h.tokens = append(h.tokens, value)
			return h.bot, nil
		},
		NewAccount: func(creds telegram.Credentials, sessionFile string) (Account, error) {
			h.creds = append(h.creds, creds)
			h.sessions = append(h.sessions, sessionFile)
			return h.account, nil
		},
		ServiceInstalled: func(context.Context) bool { return h.installed },
		StartService: func(context.Context) error {
			h.starts++
			return nil
		},
		StopService: func(context.Context) error {
			h.stops++
			return nil
		},
		Wait: func(context.Context, time.Duration) error {
			h.waits++
			return nil
		},
	}
}

func (h *harness) options(opts Options) Options {
	opts.ConfigPath = h.configPath()
	opts.SecretsFile = h.secretsPath()
	opts.SessionFile = h.sessionPath()
	if opts.ServiceConfig == "" {
		opts.ServiceConfig = h.configPath()
	}
	return opts
}

func (h *harness) run(input string, opts Options) error {
	h.out.Reset()
	err := Run(context.Background(), h.options(opts), h.env(strings.NewReader(input)))
	for _, secret := range []string{token, apiHash, code, password} {
		if strings.Contains(h.out.String(), secret) || (err != nil && strings.Contains(err.Error(), secret)) {
			h.t.Errorf("%q leaked into output or an error", secret)
		}
	}
	return err
}

func (h *harness) load() *config.Config {
	h.t.Helper()
	cfg, err := config.Load(h.configPath())
	if err != nil {
		h.t.Fatalf("saved configuration does not load: %v", err)
	}
	return cfg
}

func (h *harness) read(path string) string {
	h.t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		h.t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func (h *harness) mustRun(input string, opts Options) {
	h.t.Helper()
	if err := h.run(input, opts); err != nil {
		h.t.Fatalf("Run() error: %v\noutput:\n%s", err, h.out.String())
	}
}

func (h *harness) apiFile() string {
	h.t.Helper()
	path := filepath.Join(h.dir, "api.env")
	if err := os.WriteFile(path, []byte("TG_API_ID="+apiID+"\nTG_API_HASH="+apiHash+"\n"), 0600); err != nil {
		h.t.Fatal(err)
	}
	return path
}

// fresh answers the language prompt, the bot token, yes to phone calls, then the API
// settings and login of a new setup.
func fresh(language string) string {
	return language + "\n" + token + "\ny\n" + apiID + "\n" + apiHash + "\n" + phone + "\n" + code + "\n"
}

func (h *harness) tokenFile() string {
	h.t.Helper()
	path := filepath.Join(h.dir, "token")
	if err := os.WriteFile(path, []byte(token+"\n"), 0600); err != nil {
		h.t.Fatal(err)
	}
	return path
}

func assertRecipients(t *testing.T, cfg *config.Config, iccid string, want ...string) {
	t.Helper()
	route, ok := cfg.Route(iccid)
	if len(want) == 0 {
		if ok {
			t.Errorf("route %s exists, want none", iccid)
		}
		return
	}
	if !ok || strings.Join(route.Recipients, ",") != strings.Join(want, ",") {
		t.Errorf("route %s = %v (found %v), want %v", iccid, route.Recipients, ok, want)
	}
}

func (h *harness) firstRun() {
	h.t.Helper()
	// Chinese, API settings, login, first contact in the list, save.
	h.mustRun(fresh("1")+"1\n\n", Options{})
}

func TestFirstRunChinese(t *testing.T) {
	h := newHarness(t)
	h.firstRun()

	// Both files are private, valid, and explained with comments.
	for _, path := range []string{h.configPath(), h.secretsPath()} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Errorf("%s: mode %v, err %v; want 0600", path, info.Mode().Perm(), err)
		}
	}
	cfg := h.load()
	assertRecipients(t, cfg, iccidA, "700000001")
	if cfg.Language != config.LanguageChinese || cfg.Account.APIID != 123456 || cfg.Account.APIHash != apiHash {
		t.Errorf("language %q or API settings not saved", cfg.Language)
	}
	if cfg.SessionFile != h.sessionPath() || len(h.sessions) != 1 || h.sessions[0] != h.sessionPath() {
		t.Errorf("session file %q not used: %v", cfg.SessionFile, h.sessions)
	}
	if info, err := os.Stat(filepath.Dir(h.sessionPath())); err != nil || info.Mode().Perm() != 0700 {
		t.Errorf("session directory not private: %v", err)
	}
	if h.account.logins != 1 || h.account.phones[0] != phone || h.account.codes[0] != code {
		t.Errorf("login answers not passed through: %+v", h.account)
	}
	text := h.read(h.configPath())
	if !strings.Contains(text, "# +6591234567") || !strings.Contains(text, "# DJI SIM Box") {
		t.Errorf("config lacks comments:\n%s", text)
	}
	if strings.Contains(text, "\n    name:") || !strings.Contains(h.read(h.secretsPath()), "# ") {
		t.Errorf("unexpected name or missing secrets comment")
	}
	for _, want := range []string{"Bob Stone (700000001)", "Telegram 账号：Phone Box", "验证码（已发到"} {
		if !strings.Contains(h.out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, h.out.String())
		}
	}
}

func TestRerunKeepsEverything(t *testing.T) {
	h := newHarness(t)
	h.firstRun()
	before := h.read(h.configPath())

	// Enter at every prompt: language, recipients, save. The saved login is reused.
	h.mustRun("\n\n\n", Options{})
	if after := h.read(h.configPath()); after != before {
		t.Errorf("config changed on a no-op rerun:\n%s\nvs\n%s", before, after)
	}
	if h.account.logins != 1 || h.creds[1] != h.creds[0] {
		t.Errorf("rerun logged in again (%d) or changed API settings", h.account.logins)
	}

	// A SIM kept out of phone calls by hand stays so.
	if err := os.WriteFile(h.configPath(), []byte(strings.Replace(before, "    recipients:", "    calls: false\n    recipients:", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	h.mustRun("\n\n\n", Options{})
	if route, _ := h.load().Route(iccidA); !route.CallsOff() {
		t.Errorf("calls turned on by a rerun:\n%s", h.read(h.configPath()))
	}

	// So do the settings of the AI and of the agents, with their credentials.
	assistant := strings.NewReplacer("    recipients:", "    assistant_file: /etc/djisimbox/assistant.txt\n    recipients:",
		"\nsecrets_file:", "\nagents:\n  listen: 127.0.0.1:8001\n  call_without_approval: true\n\nassistant:\n  limit: 2m0s\n  voice: zh-cn-concierge-1\n  language: zh-CN\n\nsecrets_file:").Replace(before)
	if err := errors.Join(os.WriteFile(h.configPath(), []byte(assistant), 0600),
		os.WriteFile(h.secretsPath(), []byte(h.read(h.secretsPath())+"gemini:\n  api_key: synthetic-key\nagents:\n  token: "+strings.Repeat("0a", 32)+"\n"), 0600)); err != nil {
		t.Fatal(err)
	}
	secrets := h.read(h.secretsPath())
	h.mustRun("\n\n\n", Options{})
	if after := h.read(h.configPath()); after != assistant {
		t.Errorf("config changed on a no-op rerun:\n%s\nvs\n%s", assistant, after)
	}
	if cfg := h.load(); cfg.GeminiKey != "synthetic-key" || cfg.AgentsToken != strings.Repeat("0a", 32) {
		t.Errorf("key lost; secrets were %d bytes and are %d", len(secrets), len(h.read(h.secretsPath())))
	}
}

func TestChangeRecipients(t *testing.T) {
	h := newHarness(t)
	h.firstRun()

	// Mix a list number and raw IDs; switch to English.
	h.mustRun("2\n1, 99887766 100123\n\n", Options{})
	cfg := h.load()
	assertRecipients(t, cfg, iccidA, "700000001", "99887766", "100123")
	if cfg.Language != config.LanguageEnglish {
		t.Errorf("language = %q, want en", cfg.Language)
	}
}

func TestRemoveRoute(t *testing.T) {
	h := newHarness(t)
	h.firstRun()
	h.mustRun("\n-\n\n", Options{})
	assertRecipients(t, h.load(), iccidA)
}

func TestDisconnectedRoutesKept(t *testing.T) {
	h := newHarness(t)
	h.firstRun()

	// Only another SIM is connected now; it reports no number, so the guide asks for one.
	h.devices = []modem.Device{{SIMID: iccidB}}
	h.mustRun("\n12345\nabc\n+65 9876-5432\n\n", Options{})
	cfg := h.load()
	assertRecipients(t, cfg, iccidA, "700000001")
	assertRecipients(t, cfg, iccidB, "12345")
	if route, _ := cfg.Route(iccidB); route.Number != "+6598765432" || route.Label("en", "") != "+6598765432" {
		t.Errorf("number %q, label %q", route.Number, route.Label("en", ""))
	}
	if !strings.Contains(h.out.String(), "号码应为数字") {
		t.Errorf("bad number not rejected:\n%s", h.out.String())
	}
	if !strings.Contains(h.out.String(), "另有 1 张") {
		t.Errorf("kept count not reported:\n%s", h.out.String())
	}
	if !strings.Contains(h.out.String(), "号码未知") {
		t.Errorf("unknown number not shown")
	}

	// A rerun shows the configured number and does not ask again.
	h.mustRun("\n\n\n", Options{})
	if !strings.Contains(h.out.String(), "+6598765432（ICCID 尾号 0002）") || strings.Contains(h.out.String(), "读不到本机号码") {
		t.Errorf("configured number not used:\n%s", h.out.String())
	}
}

func TestInvalidRecipientInputReprompts(t *testing.T) {
	h := newHarness(t)
	// Words, zero and group chats are not users.
	h.mustRun(fresh("2")+"abc\n0\n-1001234567\n1\n\n", Options{})
	assertRecipients(t, h.load(), iccidA, "700000001")
	if strings.Count(h.out.String(), "Not understood") != 3 {
		t.Errorf("expected three rejections:\n%s", h.out.String())
	}
}

func TestEmptyContactListRefreshes(t *testing.T) {
	h := newHarness(t)
	h.bot.chats = nil
	// r refreshes the list; a typed ID then ends the prompt.
	h.mustRun(fresh("2")+"r\n5555\n\n", Options{})
	assertRecipients(t, h.load(), iccidA, "5555")
	if strings.Count(h.out.String(), "Nobody listed yet") != 2 {
		t.Errorf("list was not refreshed:\n%s", h.out.String())
	}
}

func TestContactListFailureAllowsTypedIDs(t *testing.T) {
	h := newHarness(t)
	h.bot.chatsErr = errors.New("failed")
	h.mustRun(fresh("2")+"5555\n\n", Options{})
	assertRecipients(t, h.load(), iccidA, "5555")
	if !strings.Contains(h.out.String(), "cannot be listed") {
		t.Errorf("failure not explained:\n%s", h.out.String())
	}
}

func TestNoSIMWaits(t *testing.T) {
	h := newHarness(t)
	h.devices = nil
	if err := h.run(fresh("2")+"\nq\n", Options{}); err == nil {
		t.Fatal("expected quit error")
	}
	if strings.Count(h.out.String(), "No SIM found") != 2 {
		t.Errorf("no-SIM prompt not repeated:\n%s", h.out.String())
	}
}

func TestBadAPISettingsGiveUp(t *testing.T) {
	h := newHarness(t)
	// A word for api_id, a short hash, and a zero api_id.
	err := h.run("2\nabc\n"+apiHash+"\n123\nshort\n0\n"+apiHash+"\n", Options{})
	if err == nil || !strings.Contains(err.Error(), "3 attempts") {
		t.Fatalf("Run() error = %v, want give-up error", err)
	}
	if strings.Count(h.out.String(), "Try again") != 3 || len(h.creds) != 0 {
		t.Errorf("rejections=%d accounts=%d", strings.Count(h.out.String(), "Try again"), len(h.creds))
	}
	if _, err := os.Stat(h.configPath()); err == nil {
		t.Error("config written after failure")
	}
}

func TestLoginRejectedThenAccepted(t *testing.T) {
	h := newHarness(t)
	h.account.failLogins = 1
	h.mustRun(fresh("2")+phone+"\n"+code+"\n1\n\n", Options{})
	assertRecipients(t, h.load(), iccidA, "700000001")
	if h.account.logins != 2 || strings.Count(h.out.String(), "did not accept the login") != 1 {
		t.Errorf("logins=%d, output:\n%s", h.account.logins, h.out.String())
	}

	// Three rejections stop setup without writing anything.
	h = newHarness(t)
	h.account.failLogins = 3
	err := h.run(fresh("2")+phone+"\n"+code+"\n"+phone+"\n"+code+"\n", Options{})
	if err == nil || h.account.logins != 3 {
		t.Errorf("err=%v logins=%d", err, h.account.logins)
	}
	if _, err := os.Stat(h.configPath()); err == nil {
		t.Error("config written after failed logins")
	}
}

func TestTwoStepPassword(t *testing.T) {
	h := newHarness(t)
	h.account.needPassword = true
	h.mustRun(fresh("2")+password+"\n1\n\n", Options{})
	if len(h.account.secrets) != 1 || h.account.secrets[0] != password {
		t.Errorf("password not passed to the login: %v", h.account.secrets)
	}
	if !strings.Contains(h.out.String(), "Two-step verification password") {
		t.Errorf("password prompt missing:\n%s", h.out.String())
	}
}

func TestBrokenConfigDeclined(t *testing.T) {
	h := newHarness(t)
	if err := os.WriteFile(h.configPath(), []byte("version: 7\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := h.run("n\n", Options{Language: "en"}); err == nil {
		t.Fatal("expected an error when the user declines a new configuration")
	}
	if h.read(h.configPath()) != "version: 7\n" {
		t.Error("broken config was changed")
	}
	if _, err := os.Stat(h.secretsPath()); err == nil {
		t.Error("secrets written")
	}
	if !strings.Contains(h.out.String(), "cannot be used") {
		t.Errorf("error not shown:\n%s", h.out.String())
	}
}

func TestBrokenConfigStartOver(t *testing.T) {
	h := newHarness(t)
	// A file of an earlier format is replaced the same way as any unusable one.
	if err := os.WriteFile(h.configPath(), []byte("version: 1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	h.mustRun("y\n"+token+"\ny\n"+apiID+"\n"+apiHash+"\n"+phone+"\n"+code+"\n1\n\n", Options{Language: "en"})
	assertRecipients(t, h.load(), iccidA, "700000001")
	if !strings.Contains(h.out.String(), "djisimbox setup") {
		t.Errorf("explanation missing:\n%s", h.out.String())
	}
}

func TestBrokenConfigKeepsSavedSecrets(t *testing.T) {
	h := newHarness(t).signedIn()
	if err := os.WriteFile(h.configPath(), []byte("version: 7\n"), 0600); err != nil {
		t.Fatal(err)
	}
	secrets := "telegram:\n  bot_token: " + token + "\n  api_id: 654321\n  api_hash: " + apiHash + "\n"
	if err := os.WriteFile(h.secretsPath(), []byte(secrets), 0600); err != nil {
		t.Fatal(err)
	}

	// Start over without being asked for the bot token or the API settings again.
	h.mustRun("y\n1\n\n", Options{Language: "en"})
	if cfg := h.load(); cfg.BotToken != token || cfg.Account.APIID != 654321 || h.creds[0].APIID != 654321 {
		t.Errorf("saved secrets not reused: %+v", h.creds)
	}
}

func TestEnglishPrompts(t *testing.T) {
	h := newHarness(t)
	h.mustRun(token+"\ny\n"+apiID+"\n"+apiHash+"\n"+phone+"\n"+code+"\n1\n\n", Options{Language: "en"})
	for _, want := range []string{"Paste the bot token", "Bot verified: @example_bot", "Set up phone calls too?",
		"api_id of the gateway account", "Phone number with country code", "Login code (sent to the Telegram app",
		"Telegram account: Phone Box", "People who recently wrote to the bot", "Phone calls: Phone Box", "Save? [Y/n]"} {
		if !strings.Contains(h.out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, h.out.String())
		}
	}
	if strings.Contains(h.out.String(), "Language / 语言") {
		t.Error("language prompt shown despite -language")
	}
}

func TestDeclineSave(t *testing.T) {
	h := newHarness(t)
	h.installed = true
	h.mustRun(fresh("2")+"1\nn\n", Options{})
	if _, err := os.Stat(h.configPath()); err == nil {
		t.Error("config written")
	}
	// The service the guide stopped to read the bot's chats runs again.
	if h.stops != 1 || h.starts != 1 || !strings.Contains(h.out.String(), "No changes saved") {
		t.Errorf("stops=%d restarts=%d, output:\n%s", h.stops, h.starts, h.out.String())
	}
}

func TestRestartOnlyWhenActive(t *testing.T) {
	for _, active := range []bool{false, true} {
		h := newHarness(t)
		h.installed = active
		h.mustRun(fresh("2")+"1\n\n", Options{})
		want := 0
		if active {
			want = 1
		}
		if h.starts != want {
			t.Errorf("active=%v: restarts = %d, want %d", active, h.starts, want)
		}
	}
}

func TestYesFirstRunRoutes(t *testing.T) {
	h := newHarness(t).signedIn()
	h.devices = []modem.Device{{SIMID: iccidA, OwnNumber: numberA}, {SIMID: iccidB, OwnNumber: numberB}}
	h.installed = true

	// ICCID, phone number, and a SIM that is not connected yet.
	h.mustRun("", Options{Yes: true, Language: "en", TokenFile: h.tokenFile(), APIFile: h.apiFile(), Routes: []string{
		iccidA + "=111,222", numberB + "=333", iccidC + "=444",
	}})
	cfg := h.load()
	assertRecipients(t, cfg, iccidA, "111", "222")
	assertRecipients(t, cfg, iccidB, "333")
	assertRecipients(t, cfg, iccidC, "444")
	if h.starts != 1 {
		t.Errorf("restarts = %d, want 1", h.starts)
	}

	// A rerun without options keeps everything.
	before := h.read(h.configPath())
	h.mustRun("", Options{Yes: true})
	if h.read(h.configPath()) != before {
		t.Error("-yes rerun changed the config")
	}

	// Later options override earlier ones; "-" removes.
	h.mustRun("", Options{Yes: true, Routes: []string{"all=555", numberA + "=-"}})
	cfg = h.load()
	assertRecipients(t, cfg, iccidA)
	assertRecipients(t, cfg, iccidB, "555")
	assertRecipients(t, cfg, iccidC, "444")
}

func TestYesAllAndNote(t *testing.T) {
	h := newHarness(t).signedIn()
	h.devices = []modem.Device{{SIMID: iccidA, OwnNumber: numberA}, {SIMID: iccidB}}
	h.mustRun("", Options{Yes: true, TokenFile: h.tokenFile(), APIFile: h.apiFile(), Routes: []string{"all=9"}})
	cfg := h.load()
	assertRecipients(t, cfg, iccidA, "9")
	assertRecipients(t, cfg, iccidB, "9")

	// A SIM without route or option is reported, not configured.
	h2 := newHarness(t).signedIn()
	h2.mustRun("", Options{Yes: true, Language: "en", TokenFile: h2.tokenFile(), APIFile: h2.apiFile()})
	if !strings.Contains(h2.out.String(), "no recipients yet") {
		t.Errorf("note missing:\n%s", h2.out.String())
	}
}

func TestRouteTargetsMustResolve(t *testing.T) {
	h := newHarness(t).signedIn()
	opts := Options{Yes: true, TokenFile: h.tokenFile(), APIFile: h.apiFile()}
	opts.Routes = []string{"+000=1"}
	if err := h.run("", opts); err == nil {
		t.Error("unknown phone number accepted")
	}
	h.devices = nil
	opts.Routes = []string{"all=1"}
	if err := h.run("", opts); err == nil {
		t.Error("all accepted with no SIM")
	}
	opts.Routes = []string{"bad"}
	if err := h.run("", opts); err == nil {
		t.Error("malformed route accepted")
	}
	opts.Routes = []string{"all=-1001234567"}
	if err := h.run("", opts); err == nil {
		t.Error("group chat accepted as a recipient")
	}
	if _, err := os.Stat(h.configPath()); err == nil {
		t.Error("config written after errors")
	}
}

func TestBadAPIFileFails(t *testing.T) {
	h := newHarness(t).signedIn()
	path := filepath.Join(h.dir, "api.env")
	secret := "not-a-hash-value-xyz"
	if err := os.WriteFile(path, []byte("TG_API_ID=abc\nTG_API_HASH="+secret+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	err := h.run("", Options{Yes: true, TokenFile: h.tokenFile(), APIFile: path})
	if err == nil || strings.Contains(err.Error(), secret) || strings.Contains(h.out.String(), secret) {
		t.Errorf("Run() error = %v; want an error without the file's values", err)
	}

	// Non-interactive runs cannot type a login code.
	h = newHarness(t)
	err = h.run("", Options{Yes: true, TokenFile: h.tokenFile(), APIFile: h.apiFile()})
	if err == nil || !strings.Contains(err.Error(), "interactively") || h.account.logins != 0 {
		t.Errorf("err=%v logins=%d", err, h.account.logins)
	}
}

func TestYesWithoutTokenFails(t *testing.T) {
	h := newHarness(t)
	err := h.run("", Options{Yes: true})
	if err == nil || !strings.Contains(err.Error(), "--token-file") {
		t.Errorf("Run() error = %v, want token-file hint", err)
	}
}

func TestBotOnlyWithoutPhoneCalls(t *testing.T) {
	// Non-interactive: no API file means no phone calls, and no login.
	h := newHarness(t)
	h.mustRun("", Options{Yes: true, Language: "en", TokenFile: h.tokenFile(), Routes: []string{"all=700000001"}})
	cfg := h.load()
	if cfg.Calls() || cfg.BotToken != token || h.account.mes != 0 || len(h.creds) != 0 {
		t.Errorf("calls=%v token kept=%v account used=%d/%d", cfg.Calls(), cfg.BotToken == token, h.account.mes, len(h.creds))
	}
	if strings.Contains(h.read(h.secretsPath()), "api_") || !strings.Contains(h.out.String(), "Phone calls: not set up") {
		t.Errorf("secrets or summary mention calls:\n%s", h.out.String())
	}

	// Interactive: answering no to phone calls does the same.
	h = newHarness(t)
	h.mustRun(token+"\n\n1\n\n", Options{Language: "en"})
	if cfg := h.load(); cfg.Calls() {
		t.Error("phone calls set up after declining")
	}
	assertRecipients(t, h.load(), iccidA, "700000001")
}

func TestCancelDuringPrompt(t *testing.T) {
	h := newHarness(t)
	reader, writer := io.Pipe()
	defer writer.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, h.options(Options{Language: "en"}), h.env(reader)) }()

	// Cancel while the api_id prompt waits for input that never comes.
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Run() error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after cancellation")
	}
	if _, err := os.Stat(h.configPath()); err == nil || h.starts != 0 {
		t.Error("files written or service touched after cancellation")
	}
}

func TestServiceUntouchedForCustomConfig(t *testing.T) {
	h := newHarness(t)
	h.installed = true
	h.mustRun(fresh("2")+"1\n\n", Options{ServiceConfig: "/etc/djisimbox/config.yaml"})
	if h.starts != 0 || !strings.Contains(h.out.String(), "was not changed") {
		t.Errorf("starts=%d, output:\n%s", h.starts, h.out.String())
	}
}

func TestListNumberMustBeInRange(t *testing.T) {
	h := newHarness(t)
	h.bot.chats = []telegram.Chat{{ID: 1111, Name: "A"}, {ID: 2222, Name: "B"}, {ID: 3333, Name: "C"}}
	h.mustRun(fresh("2")+"4\n0\n3\n\n", Options{})
	assertRecipients(t, h.load(), iccidA, "3333")
	if strings.Count(h.out.String(), "Not understood") != 2 {
		t.Errorf("out-of-range numbers were not rejected:\n%s", h.out.String())
	}

	// Without a list, a short number cannot be a user ID either.
	h = newHarness(t)
	h.bot.chats = nil
	h.mustRun(fresh("2")+"1\n1001234\n\n", Options{})
	assertRecipients(t, h.load(), iccidA, "1001234")
}

func TestYesWaitsForSIM(t *testing.T) {
	h := newHarness(t).signedIn()
	h.appearAfter = 3
	h.mustRun("", Options{Yes: true, Language: "en", TokenFile: h.tokenFile(), APIFile: h.apiFile(), Routes: []string{"all=1"}})
	assertRecipients(t, h.load(), iccidA, "1")
	if h.waits != 3+5 || strings.Count(h.out.String(), "Waiting for the modems") != 1 {
		t.Errorf("waits=%d, output:\n%s", h.waits, h.out.String())
	}

	// A SIM that never appears ends in an error after the full polling window.
	h = newHarness(t).signedIn()
	h.devices = nil
	if err := h.run("", Options{Yes: true, TokenFile: h.tokenFile(), APIFile: h.apiFile(), Routes: []string{"all=1"}}); err == nil || h.waits != pollAttempts-1 {
		t.Errorf("err=%v waits=%d, want error after %d waits", err, h.waits, pollAttempts-1)
	}
}

func TestUnreachableTelegram(t *testing.T) {
	h := newHarness(t)
	h.account.meErr = &telegram.Error{}

	// Declining the retry stops at once.
	err := h.run(fresh("2")+"n\n", Options{})
	if err == nil || !strings.Contains(err.Error(), "cannot reach Telegram") || h.account.mes != 1 {
		t.Errorf("err=%v checks=%d", err, h.account.mes)
	}
	if !strings.Contains(h.out.String(), "Cannot reach Telegram") || h.account.logins != 0 {
		t.Errorf("wrong explanation or a login was attempted:\n%s", h.out.String())
	}

	// Retrying asks Telegram again.
	h = newHarness(t)
	h.account.meErr = &telegram.Error{}
	_ = h.run("2\n"+token+"\ny\n"+apiID+"\n"+apiHash+"\ny\nn\n", Options{})
	if h.account.mes != 2 {
		t.Errorf("checks = %d, want 2", h.account.mes)
	}

	// Non-interactive runs fail with the same message.
	h = newHarness(t)
	h.account.meErr = &telegram.Error{}
	err = h.run("", Options{Yes: true, TokenFile: h.tokenFile(), APIFile: h.apiFile()})
	if err == nil || !strings.Contains(err.Error(), "cannot reach Telegram") {
		t.Errorf("err = %v", err)
	}
}

func TestHexadecimalICCID(t *testing.T) {
	// Some operators' SIM numbers contain letters, which ModemManager reports in upper case.
	const reported, typed = "8900000000ABCDEF0001", "8900000000abcdef0001"
	h := newHarness(t)
	h.devices = []modem.Device{{SIMID: reported, OwnNumber: numberA}}
	h.mustRun(fresh("2")+"1\n\n", Options{})
	assertRecipients(t, h.load(), reported, "700000001")

	// --route finds the same SIM however its letters are typed.
	h.mustRun("", Options{Yes: true, Routes: []string{typed + "=555"}})
	cfg := h.load()
	assertRecipients(t, cfg, reported, "555")
	if len(cfg.Routes) != 1 {
		t.Errorf("routes = %+v, want one", cfg.Routes)
	}
}

func TestRefreshWithRecipients(t *testing.T) {
	h := newHarness(t)
	h.firstRun()

	// A SIM that already has recipients can refresh the list and pick someone new by number.
	h.bot.lists = 0
	h.bot.later = []telegram.Chat{{ID: 700000002, Name: "Carol Reed"}, {ID: 700000001, Name: "Bob Stone"}}
	h.mustRun("2\nr\n1\n\n", Options{})
	assertRecipients(t, h.load(), iccidA, "700000002")
	for _, want := range []string{"type r to refresh the list", "Carol Reed (700000002)", "-> Carol Reed (700000002)"} {
		if !strings.Contains(h.out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, h.out.String())
		}
	}

	// Enter keeps the recipients even while the list is empty.
	h.bot.chats, h.bot.later, h.bot.lists = nil, nil, 0
	h.mustRun("2\n\n\n", Options{})
	assertRecipients(t, h.load(), iccidA, "700000002")
	if h.bot.lists != 1 || !strings.Contains(h.out.String(), "type r") {
		t.Errorf("lists=%d, output:\n%s", h.bot.lists, h.out.String())
	}
}

func TestYesWaitsForEveryModem(t *testing.T) {
	// The second modem shows up, then reads its SIM, some polls after the first.
	first := modem.Device{Path: "/org/freedesktop/ModemManager1/Modem/0", State: 8, SIMID: iccidA}
	starting := modem.Device{Path: "/org/freedesktop/ModemManager1/Modem/1", State: 1}
	second := modem.Device{Path: starting.Path, State: 8, SIMID: iccidB}
	h := newHarness(t).signedIn()
	h.listing = func(waits int) []modem.Device {
		switch {
		case waits < 2:
			return []modem.Device{first}
		case waits < 9:
			return []modem.Device{first, starting}
		}
		return []modem.Device{second, first}
	}
	h.mustRun("", Options{Yes: true, TokenFile: h.tokenFile(), Routes: []string{"all=1"}})
	cfg := h.load()
	assertRecipients(t, cfg, iccidA, "1")
	assertRecipients(t, cfg, iccidB, "1")
}

func TestModemWithoutSIM(t *testing.T) {
	devices := []modem.Device{
		{Path: "/org/freedesktop/ModemManager1/Modem/0", State: 8, SIMID: iccidA},
		{Path: "/org/freedesktop/ModemManager1/Modem/1", Model: "QDC507", State: -1},
	}

	// An empty modem is named in both languages and does not cost the full wait.
	for language, want := range map[string]string{
		"en":    "No SIM card read from modem 1 (QDC507).",
		"zh-CN": "没有读到 SIM 卡的调制解调器：1（QDC507）。",
	} {
		h := newHarness(t).signedIn()
		h.devices = devices
		h.mustRun("", Options{Yes: true, Language: language, TokenFile: h.tokenFile(), Routes: []string{"all=1"}})
		if !strings.Contains(h.out.String(), want) || h.waits >= pollAttempts-1 {
			t.Errorf("%s: waits=%d, output:\n%s", language, h.waits, h.out.String())
		}
	}

	// A modem that never finishes starting is waited for, then named.
	h := newHarness(t).signedIn()
	h.devices = []modem.Device{devices[0], {Path: devices[1].Path, State: 1}}
	h.mustRun("", Options{Yes: true, Language: "en", TokenFile: h.tokenFile(), Routes: []string{"all=1"}})
	if h.waits != pollAttempts-1 || !strings.Contains(h.out.String(), "No SIM card read from modem 1.") {
		t.Errorf("waits=%d, output:\n%s", h.waits, h.out.String())
	}
}

func TestGuideWaitsForStartingModem(t *testing.T) {
	h := newHarness(t)
	h.listing = func(waits int) []modem.Device {
		second := modem.Device{Path: "/org/freedesktop/ModemManager1/Modem/1", State: 1}
		if waits >= 2 {
			second.State, second.SIMID = 8, iccidB
		}
		return []modem.Device{{Path: "/org/freedesktop/ModemManager1/Modem/0", State: 8, SIMID: iccidA}, second}
	}

	// Both SIMs are asked about, without waiting longer than the modem needed.
	h.mustRun(fresh("2")+"1\n1\n\n\n\n", Options{})
	assertRecipients(t, h.load(), iccidB, "700000001")
	if h.waits != 2 {
		t.Errorf("waits = %d, want 2", h.waits)
	}
}

func TestRouteByConfiguredNumber(t *testing.T) {
	h := newHarness(t).signedIn()
	h.devices = []modem.Device{{SIMID: iccidB}}
	h.mustRun(token+"\nn\n1\n"+numberB+"\n\n", Options{Language: "en"})

	// The SIM reports no number, so the configured one, which the guide shows, selects it.
	h.mustRun("", Options{Yes: true, Routes: []string{numberB + "=555"}})
	assertRecipients(t, h.load(), iccidB, "555")
}

func TestSavedTokenCheck(t *testing.T) {
	refused := &telegram.Error{Code: 401, Permanent: true}
	setup := func() *harness {
		h := newHarness(t)
		h.mustRun(token+"\n\n1\n\n", Options{Language: "en"})
		return h
	}

	// Telegram cannot be reached: offer a retry.
	h := setup()
	h.bot.meErrs = []error{&telegram.Error{}}
	h.mustRun("\n\n\n\n\n", Options{})
	if !strings.Contains(h.out.String(), "Cannot reach Telegram") || !strings.Contains(h.out.String(), "Bot verified: @example_bot") {
		t.Errorf("no retry:\n%s", h.out.String())
	}

	// Telegram refuses the token: ask for a new one.
	h = setup()
	h.bot.meErrs = []error{refused}
	h.mustRun("\n"+token+"\n\n\n\n", Options{})
	if !strings.Contains(h.out.String(), "did not accept the saved bot token") || strings.Contains(h.out.String(), "@\n") {
		t.Errorf("no new token asked:\n%s", h.out.String())
	}

	// A non-interactive run fails either way.
	for _, tc := range []struct {
		failure error
		want    string
	}{{refused, "--token-file"}, {&telegram.Error{}, "cannot reach Telegram"}} {
		h = setup()
		h.bot.meErrs = []error{tc.failure}
		if err := h.run("", Options{Yes: true}); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("error = %v, want %q", err, tc.want)
		}
	}
}

func TestSignedOutAccount(t *testing.T) {
	setup := func() *harness {
		h := newHarness(t)
		h.firstRun()
		h.account.loggedIn = false
		return h
	}

	// Phone calls can be turned off without signing in; the rest stays.
	h := setup()
	config := h.read(h.configPath())
	h.mustRun("\nn\n\n\n", Options{})
	cfg := h.load()
	if cfg.Calls() || cfg.BotToken != token || h.account.logins != 1 || h.read(h.configPath()) != config {
		t.Errorf("calls=%v logins=%d", cfg.Calls(), h.account.logins)
	}
	if strings.Contains(h.read(h.secretsPath()), "api_") {
		t.Error("API settings kept")
	}

	// Enter signs in again.
	h = setup()
	h.mustRun("\n\n"+phone+"\n"+code+"\n\n\n", Options{})
	if !h.load().Calls() || h.account.logins != 2 {
		t.Errorf("logins = %d, want 2", h.account.logins)
	}

	// A non-interactive rerun keeps the settings and says that calls are off until a login.
	h = setup()
	h.mustRun("", Options{Yes: true, Language: "en", APIFile: h.apiFile()})
	if !h.load().Calls() || h.account.logins != 1 || !strings.Contains(h.out.String(), "signed out") {
		t.Errorf("logins=%d, output:\n%s", h.account.logins, h.out.String())
	}
}

func TestFactoryModemNote(t *testing.T) {
	// With no SIM the note comes with each retry prompt.
	h := newHarness(t)
	h.devices, h.factory = nil, 1
	_ = h.run(fresh("2")+"\nq\n", Options{})
	if strings.Count(h.out.String(), "modem/unlock.md") != 2 || !strings.Contains(h.out.String(), "in Chinese") {
		t.Errorf("note missing:\n%s", h.out.String())
	}

	// With working modems it follows the SIM list once.
	h = newHarness(t)
	h.factory = 2
	h.mustRun(fresh("1")+"1\n\n", Options{})
	out := h.out.String()
	if strings.Count(out, "modem/unlock.md") != 1 || !strings.Contains(out, "2 个出厂状态") ||
		strings.Index(out, "modem/unlock.md") < strings.Index(out, "发现的 SIM 卡") {
		t.Errorf("note wrong:\n%s", out)
	}
}

func TestTheServerOfASplitInstallation(t *testing.T) {
	// The modems are on another machine, which the guide does not ask for them.
	h := newHarness(t)
	h.firstRun()
	h.listing = func(int) []modem.Device { t.Error("looked for modems"); return nil }
	config := strings.Replace(h.read(h.configPath()), "\nsecrets_file:", "\nrole: server\nlink:\n  listen: 127.0.0.1:8000\n\nsecrets_file:", 1)
	key := "link_key: " + strings.Repeat("A", 42) + "Q=\n"
	if err := errors.Join(os.WriteFile(h.configPath(), []byte(config), 0600),
		os.WriteFile(h.secretsPath(), []byte(h.read(h.secretsPath())+key), 0600)); err != nil {
		t.Fatal(err)
	}
	before := h.load()
	h.mustRun("\n\n+6581234567\n\n", Options{})
	after := h.load()
	if after.Role != "server" || after.Link.Listen != before.Link.Listen || after.LinkKey != before.LinkKey ||
		after.Routes[0].Number != "+6581234567" || !slices.Equal(after.Routes[0].Recipients, before.Routes[0].Recipients) {
		t.Errorf("the guide wrote:\n%s", h.read(h.configPath()))
	}

	// The machine with the modems has nothing for the guide.
	board := "version: 2\nsecrets_file: " + h.secretsPath() + "\nrole: modem\nlink:\n  connect: [\"ws://192.0.2.1:8000\"]\n"
	for document, reason := range map[string]string{board: "role server", strings.Replace(board, "role: modem\n", "", 1): "no role"} {
		if err := os.WriteFile(h.configPath(), []byte(document), 0600); err != nil {
			t.Fatal(err)
		}
		if err := h.run("", Options{Yes: true}); err == nil || !strings.Contains(err.Error(), reason) || h.read(h.configPath()) != document {
			t.Errorf("%s: error %v", reason, err)
		}
	}
}
