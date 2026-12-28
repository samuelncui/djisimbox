// Package config loads and validates the service's routing and Telegram settings.
package config

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"github.com/samuelncui/djisimbox/internal/link"
	"github.com/samuelncui/djisimbox/internal/telegram"
)

const maxFileSize = 1 << 20

var (
	apiHashPattern  = regexp.MustCompile(`^[0-9a-f]{32}$`)
	botTokenPattern = regexp.MustCompile(`^[0-9]+:[A-Za-z0-9_-]{20,128}$`)
	// Some operators use hexadecimal digits in their part of an ICCID, after the sixth character.
	iccidPattern    = regexp.MustCompile(`^[0-9]{6}[0-9A-Fa-f]{12,16}$`)
	numberPattern   = regexp.MustCompile(`^\+?[0-9]{3,20}$`)
	yamlLinePattern = regexp.MustCompile(`line (\d+)`)
)

// Version is the configuration format this build reads.
const Version = 2

// Supported languages for notifications and setup prompts.
const (
	LanguageChinese = "zh-CN"
	LanguageEnglish = "en"
)

// Config is the validated, immutable configuration returned by Load.
type Config struct {
	Version     int    `yaml:"version"`
	Language    string `yaml:"language,omitempty"`
	RuntimeDir  string `yaml:"runtime_dir"`
	SecretsFile string `yaml:"secrets_file"`
	// SessionFile keeps the phone-call account's login; the service must be able to
	// write in its directory, where the file is replaced in one step.
	SessionFile string  `yaml:"session_file"`
	MaxPending  int     `yaml:"max_pending"`
	MaxBytes    int64   `yaml:"max_bytes"`
	Routes      []Route `yaml:"routes"`
	// Assistant is how the AI speaks and how long it may take, on the SIMs that have rules for it.
	Assistant Assistant `yaml:"assistant,omitempty"`
	// Listen makes this machine the hub of a board that has the modems: the address, such as 127.0.0.1:8000,
	// where it takes the board's connections. Empty means that the modems are plugged in here.
	Listen string `yaml:"listen,omitempty"`
	// BotToken is the bot that carries notifications, commands and buttons.
	BotToken string `yaml:"-"`
	// Account identifies the API application the phone-call account signs in through;
	// zero when phone calls are not set up.
	Account telegram.Credentials `yaml:"-"`
	// GeminiKey lets the AI answer calls; empty when it is not set up.
	GeminiKey string `yaml:"-"`
	// LinkKey is shared with the board; it is set together with Listen.
	LinkKey link.Key `yaml:"-"`

	routeIndexes map[string]int
}

// Route assigns a SIM to one or more people, by their Telegram user IDs; groups and
// channels are not supported. The bot sends them the SIM's notifications and takes
// their commands; the first one is rung for incoming calls.
// An empty Name lets notifications show the SIM's phone number instead: the one the
// SIM reports, else Number, for SIMs that do not store their own.
type Route struct {
	ICCID      string   `yaml:"iccid"`
	Name       string   `yaml:"name,omitempty"`
	Number     string   `yaml:"number,omitempty"`
	Recipients []string `yaml:"recipients"`
	// Calls set to false keeps the SIM out of phone calls: an incoming call gets only its
	// text notice, and nobody can call out from the SIM. Omitted means true.
	Calls *bool `yaml:"calls,omitempty"`
	// AssistantFile holds the owner's rules for the AI, in plain words. With it, the AI answers the calls to this
	// SIM and passes on to the first recipient those that the rules say.
	AssistantFile string `yaml:"assistant_file,omitempty"`

	// shared is set when another route has the same name.
	shared bool
}

// Label names the SIM in messages: its name, else its phone number as the SIM
// reports it (ownNumber) or as configured, else the last digits of its ICCID. Replies
// find the SIM by this label, so a name that several routes have gets those digits too.
func (r Route) Label(language, ownNumber string) string {
	label := telegram.SIMLabel(language, r.Name, cmp.Or(ownNumber, r.Number), r.ICCID)
	if r.shared {
		label += " · " + telegram.SIMLabel(language, "", "", r.ICCID)
	}
	return label
}

// CallsOff reports whether the SIM is kept out of phone calls.
func (r Route) CallsOff() bool { return r.Calls != nil && !*r.Calls }

// Assistant is how the AI that answers calls speaks.
type Assistant struct {
	// Voice is a prebuilt voice of Gemini, and Language the BCP 47 tag of the language it speaks natively.
	// Speaker fills in what is left out.
	Voice    string `yaml:"voice,omitempty"`
	Language string `yaml:"language,omitempty"`
	// Limit is how long the AI may talk before the call goes to the recipient anyway.
	Limit time.Duration `yaml:"limit,omitempty"`
}

// assistants are the defaults for each language of the notifications.
var assistants = map[string]Assistant{
	LanguageChinese: {Voice: "zh-cn-techagent-1", Language: "zh-CN"},
	LanguageEnglish: {Voice: "Kore", Language: "en-US"},
}

// Speaker is the AI's voice and its language, which follow the language of the notifications unless set.
func (c *Config) Speaker() (voice, language string) {
	preset := assistants[c.Language]
	return cmp.Or(c.Assistant.Voice, preset.Voice), cmp.Or(c.Assistant.Language, preset.Language)
}

// Assisted reports whether the AI answers the calls to a route's SIM.
func (c *Config) Assisted(r Route) bool {
	return c.GeminiKey != "" && c.Calls() && r.AssistantFile != "" && !r.CallsOff()
}

type secrets struct {
	Telegram struct {
		BotToken string `yaml:"bot_token"`
		APIID    int    `yaml:"api_id"`
		APIHash  string `yaml:"api_hash"`
	} `yaml:"telegram"`
	Gemini struct {
		APIKey string `yaml:"api_key"`
	} `yaml:"gemini"`
	LinkKey string `yaml:"link_key"`
}

// Load reads strict YAML configuration and a separate private secrets file.
// Errors deliberately exclude input values because callers may log them.
func Load(path string) (*Config, error) {
	// Read the routing document first; it names the private secrets file.
	document, err := readFile(path, "config", false)
	if err != nil {
		return nil, fmt.Errorf("load configuration: %w", err)
	}
	cfg, err := parseDocument(document)
	if err != nil {
		return nil, err
	}

	// Keep credentials in a private file.
	credentials, err := readFile(cfg.SecretsFile, "secrets", true)
	if err != nil {
		return nil, fmt.Errorf("load credentials: %w", err)
	}
	if err := cfg.attachSecrets(credentials); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Parse validates configuration and secrets documents held in memory, such as files about to be written.
func Parse(document, credentials []byte) (*Config, error) {
	cfg, err := parseDocument(document)
	if err != nil {
		return nil, err
	}
	if err := cfg.attachSecrets(credentials); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Defaults returns a new configuration with every default and no routes or credentials.
func Defaults() *Config {
	return &Config{
		Version:     Version,
		Language:    LanguageChinese,
		RuntimeDir:  "/run/djisimbox",
		SecretsFile: "/etc/djisimbox/secrets.yaml",
		SessionFile: "/var/lib/djisimbox/telegram-session.json",
		MaxPending:  10000,
		MaxBytes:    16777216,
		Assistant:   Assistant{Limit: 3 * time.Minute},
	}
}

func parseDocument(document []byte) (*Config, error) {
	// Seed defaults before decoding so explicit zero limits remain invalid.
	cfg := Defaults()
	cfg.Version = 0
	if err := decodeYAML(document, "config", cfg); err != nil {
		return nil, fmt.Errorf("load configuration: %w", err)
	}
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("validate configuration: %w", err)
	}
	return cfg, nil
}

func (c *Config) attachSecrets(credentials []byte) error {
	var parsed secrets
	if err := decodeYAML(credentials, "secrets", &parsed); err != nil {
		return fmt.Errorf("load credentials: %w", err)
	}
	if !ValidBotToken(parsed.Telegram.BotToken) {
		return errors.New("credentials need telegram.bot_token; run djisimbox setup")
	}
	account := telegram.Credentials{APIID: parsed.Telegram.APIID, APIHash: parsed.Telegram.APIHash}
	if account != (telegram.Credentials{}) && !ValidCredentials(account) {
		return errors.New("credentials for phone calls need telegram.api_id and a 32-character telegram.api_hash")
	}
	if !ValidGeminiKey(parsed.Gemini.APIKey) {
		return errors.New("credentials contain an invalid gemini.api_key")
	}
	if parsed.Gemini.APIKey == "" && slices.ContainsFunc(c.Routes, func(r Route) bool { return r.AssistantFile != "" }) {
		return errors.New("a route with assistant_file needs gemini.api_key in the credentials")
	}
	if c.Listen != "" {
		key, err := link.ParseKey(parsed.LinkKey)
		if err != nil {
			return fmt.Errorf("credentials: link_key: %w", err)
		}
		c.LinkKey = key
	}
	c.BotToken, c.Account, c.GeminiKey = parsed.Telegram.BotToken, account, parsed.Gemini.APIKey
	return nil
}

// Calls reports whether a Telegram account for phone calls is set up.
func (c *Config) Calls() bool {
	return c.Account != (telegram.Credentials{})
}

// ValidNumber reports whether number can be a route's phone number.
func ValidNumber(number string) bool {
	return numberPattern.MatchString(number)
}

// ValidICCID reports whether iccid can be a route's SIM number. Its letters may be in
// either case; ModemManager reports them in upper case, which configurations are converted to.
func ValidICCID(iccid string) bool {
	return iccidPattern.MatchString(iccid)
}

// ParseUserID accepts a Telegram user ID, a positive 64-bit integer, and returns its
// canonical form. Groups and channels have negative IDs and are not recipients.
func ParseUserID(value string) (string, bool) {
	id, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil || id <= 0 {
		return "", false
	}
	return strconv.FormatInt(id, 10), true
}

// ValidBotToken reports whether token has the format BotFather issues.
func ValidBotToken(token string) bool {
	return botTokenPattern.MatchString(token)
}

// ValidCredentials reports whether an api_id and api_hash have the format my.telegram.org issues.
func ValidCredentials(account telegram.Credentials) bool {
	return account.APIID > 0 && apiHashPattern.MatchString(account.APIHash)
}

// ValidGeminiKey reports whether key can go in a request header, as the key of Google AI Studio does; it may be empty.
func ValidGeminiKey(key string) bool {
	return !strings.ContainsFunc(key, func(char rune) bool { return char <= ' ' || char > '~' })
}

// Route looks up a configured SIM in constant time. An unknown SIM has no route.
func (c *Config) Route(iccid string) (Route, bool) {
	index, ok := c.routeIndexes[iccid]
	if !ok {
		return Route{}, false
	}
	return c.Routes[index], true
}

func (c *Config) validate() error {
	// Validate process-wide limits before building any routing state.
	if c.Version != Version {
		return fmt.Errorf("version must be %d; run djisimbox setup to write a new configuration", Version)
	}
	if c.Language != LanguageChinese && c.Language != LanguageEnglish {
		return errors.New("language must be zh-CN or en")
	}
	if !filepath.IsAbs(c.RuntimeDir) || filepath.Clean(c.RuntimeDir) != c.RuntimeDir {
		return errors.New("runtime_dir must be an absolute clean path")
	}
	if strings.IndexByte(c.RuntimeDir, 0) >= 0 {
		return errors.New("runtime_dir must not contain NUL characters")
	}
	if !filepath.IsAbs(c.SecretsFile) {
		return errors.New("secrets_file must be an absolute path")
	}
	if !filepath.IsAbs(c.SessionFile) || filepath.Clean(c.SessionFile) != c.SessionFile {
		return errors.New("session_file must be an absolute clean path")
	}
	if c.MaxPending < 1 || c.MaxPending > 1000000 {
		return errors.New("max_pending must be between 1 and 1000000")
	}
	if c.MaxBytes < 1024 || c.MaxBytes > 1073741824 {
		return errors.New("max_bytes must be between 1024 and 1073741824")
	}

	if _, _, err := net.SplitHostPort(c.Listen); c.Listen != "" && err != nil {
		return errors.New("listen must be an address and a port such as 127.0.0.1:8000")
	}
	if c.Assistant.Limit < 30*time.Second || c.Assistant.Limit > 10*time.Minute {
		return errors.New("assistant limit must be between 30s and 10m")
	}

	// Each SIM owns one explicit recipient set; absent routes stay quarantined.
	c.routeIndexes = make(map[string]int, len(c.Routes))
	names := make(map[string]int, len(c.Routes))
	for i, route := range c.Routes {
		if !ValidICCID(route.ICCID) {
			return fmt.Errorf("route %d has an invalid ICCID", i+1)
		}
		route.ICCID = strings.ToUpper(route.ICCID)
		c.Routes[i].ICCID = route.ICCID
		// Messages show every space in a label as a plain one, and replies are matched by it.
		c.Routes[i].Name = strings.Join(strings.Fields(route.Name), " ")
		names[strings.ToLower(c.Routes[i].Name)]++
		if _, ok := c.routeIndexes[route.ICCID]; ok {
			return fmt.Errorf("route %d has a duplicate ICCID", i+1)
		}
		if route.Name != "" && (strings.TrimSpace(route.Name) == "" || utf8.RuneCountInString(route.Name) > 80) {
			return fmt.Errorf("route %d name must be omitted or contain 1 to 80 characters", i+1)
		}
		if strings.ContainsFunc(route.Name, lineBreakOrControl) {
			return fmt.Errorf("route %d name must be a single line without control characters", i+1)
		}
		if route.Number != "" && !ValidNumber(route.Number) {
			return fmt.Errorf("route %d number must be a phone number such as +6581234567", i+1)
		}
		if route.AssistantFile != "" && !filepath.IsAbs(route.AssistantFile) {
			return fmt.Errorf("route %d assistant_file must be an absolute path", i+1)
		}
		if len(route.Recipients) == 0 {
			return fmt.Errorf("route %d must have at least one recipient", i+1)
		}
		if err := validateRecipients(route.Recipients); err != nil {
			return fmt.Errorf("route %d: %w", i+1, err)
		}
		c.routeIndexes[route.ICCID] = i
	}

	// Mark the routes whose name alone does not tell them apart.
	for i, route := range c.Routes {
		c.Routes[i].shared = route.Name != "" && names[strings.ToLower(route.Name)] > 1
	}
	return nil
}

// Board is the configuration of a machine that only has the modems, and leaves the rest to a hub.
type Board struct {
	// Hub are the addresses of the hub, wss:// or ws://. They may lead to it on different ways, which are all used.
	Hub []string `yaml:"hub"`
	// Key is the hub's link_key.
	Key string `yaml:"key"`
	// Connections is how many to keep up in all.
	Connections int    `yaml:"connections"`
	RuntimeDir  string `yaml:"runtime_dir"`

	LinkKey link.Key `yaml:"-"`
}

// LoadBoard reads the configuration of a board, which is private because it has the key.
func LoadBoard(path string) (*Board, error) {
	document, err := readFile(path, "config", true)
	if err != nil {
		return nil, fmt.Errorf("load configuration: %w", err)
	}
	b := &Board{Connections: 4, RuntimeDir: Defaults().RuntimeDir}
	if err := decodeYAML(document, "config", b); err != nil {
		return nil, fmt.Errorf("load configuration: %w", err)
	}

	// The addresses are not quoted in errors, because a path in them can be a secret of its own.
	if len(b.Hub) == 0 {
		return nil, errors.New("hub needs at least one address")
	}
	for i, address := range b.Hub {
		u, err := url.Parse(address)
		if err != nil || (u.Scheme != "ws" && u.Scheme != "wss") || u.Host == "" {
			return nil, fmt.Errorf("hub address %d must begin with wss:// or ws://", i+1)
		}
	}
	if b.Connections < 1 || b.Connections > 32 {
		return nil, errors.New("connections must be between 1 and 32")
	}
	if !filepath.IsAbs(b.RuntimeDir) || filepath.Clean(b.RuntimeDir) != b.RuntimeDir {
		return nil, errors.New("runtime_dir must be an absolute clean path")
	}
	if b.LinkKey, err = link.ParseKey(b.Key); err != nil {
		return nil, fmt.Errorf("key: %w", err)
	}
	return b, nil
}

func validateRecipients(recipients []string) error {
	// Canonical user IDs prevent duplicate delivery through alternate spellings.
	found := make(map[string]struct{}, len(recipients))
	for i, recipient := range recipients {
		key, ok := ParseUserID(recipient)
		if !ok {
			return fmt.Errorf("recipient %d must be a Telegram user ID, a positive number; groups and channels are not supported", i+1)
		}
		if _, ok := found[key]; ok {
			return fmt.Errorf("recipient %d is listed twice", i+1)
		}
		found[key] = struct{}{}
		recipients[i] = key
	}
	return nil
}

func readFile(path, kind string, private bool) ([]byte, error) {
	// Reject special files before opening, then verify the opened file itself.
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("%s file is unavailable", kind)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s file must be regular", kind)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("%s file could not be opened", kind)
	}
	defer file.Close()
	info, err = file.Stat()
	if err != nil {
		return nil, fmt.Errorf("%s file could not be inspected", kind)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s file must be regular", kind)
	}
	if private && info.Mode().Perm()&0077 != 0 {
		return nil, fmt.Errorf("%s file must have no group or other permissions", kind)
	}
	if info.Size() > maxFileSize {
		return nil, fmt.Errorf("%s file exceeds 1 MiB", kind)
	}

	// Bound reads even when a file grows after inspection.
	data, err := io.ReadAll(io.LimitReader(file, maxFileSize+1))
	if err != nil {
		return nil, fmt.Errorf("%s file could not be read", kind)
	}
	if len(data) > maxFileSize {
		return nil, fmt.Errorf("%s file exceeds 1 MiB", kind)
	}
	return data, nil
}

func decodeYAML(data []byte, kind string, target any) error {
	// Bounded documents must be UTF-8 text.
	if len(data) > maxFileSize {
		return fmt.Errorf("%s file exceeds 1 MiB", kind)
	}
	if !utf8.Valid(data) {
		return fmt.Errorf("%s file must be UTF-8 text", kind)
	}

	// Require exactly one top-level mapping; null, scalar and list documents are not empty settings.
	documents := yaml.NewDecoder(bytes.NewReader(data))
	var document yaml.Node
	if err := documents.Decode(&document); err != nil {
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("%s file must contain a YAML mapping", kind)
		}
		return yamlError(kind, err)
	}
	if len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
		return fmt.Errorf("%s file must contain a YAML mapping", kind)
	}
	err := documents.Decode(new(yaml.Node))
	if err == nil {
		return fmt.Errorf("%s file must contain one YAML document", kind)
	}
	if !errors.Is(err, io.EOF) {
		return yamlError(kind, err)
	}

	// Reject misspelled or removed fields rather than silently ignoring them.
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(target); err != nil {
		return yamlError(kind, err)
	}
	return nil
}

// yamlError keeps the reported line number but drops decoder text, which can quote keys or credential values.
func yamlError(kind string, err error) error {
	match := yamlLinePattern.FindStringSubmatch(err.Error())
	if match == nil {
		return fmt.Errorf("%s file contains invalid or unknown YAML fields", kind)
	}
	return fmt.Errorf("%s file contains invalid or unknown YAML fields at line %s", kind, match[1])
}

func lineBreakOrControl(char rune) bool {
	return unicode.IsControl(char) || char == '\u2028' || char == '\u2029'
}
