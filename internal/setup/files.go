package setup

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/samuelncui/djisimbox/internal/atomicfile"
	"github.com/samuelncui/djisimbox/internal/config"
	"github.com/samuelncui/djisimbox/internal/link"
)

const serviceAccount = "djisimbox"

// render produces both documents and checks them with the service's own validation.
func render(cfg *config.Config, numbers map[string]string, t *texts) (document, credentials []byte, err error) {
	// Settings that differ from the defaults must survive a rerun.
	defaults := config.Defaults()

	// Write the routing document with the phone number above each SIM for readability.
	var b strings.Builder
	b.WriteString(t.configHeader)
	fmt.Fprintf(&b, "version: %d\nlanguage: %s\n\n", config.Version, scalar(cfg.Language))
	if len(cfg.Routes) == 0 {
		b.WriteString("routes: []\n")
	} else {
		b.WriteString("routes:\n")
	}
	for _, route := range cfg.Routes {
		if number := cleanNumber(numbers[route.ICCID]); number != "" {
			fmt.Fprintf(&b, "  # %s\n", number)
		}
		fmt.Fprintf(&b, "  - iccid: %s\n", scalar(route.ICCID))
		if route.Name != "" {
			fmt.Fprintf(&b, "    name: %s\n", scalar(route.Name))
		}
		if route.Number != "" {
			fmt.Fprintf(&b, "    number: %s\n", scalar(route.Number))
		}
		if route.CallsOff() {
			b.WriteString("    calls: false\n")
		}
		if route.AssistantFile != "" {
			fmt.Fprintf(&b, "    assistant_file: %s\n", scalar(route.AssistantFile))
		}
		b.WriteString("    recipients:\n")
		for _, recipient := range route.Recipients {
			fmt.Fprintf(&b, "      - %s\n", scalar(recipient))
		}
	}
	if cfg.Role != defaults.Role {
		fmt.Fprintf(&b, "\nrole: %s\n", scalar(cfg.Role))
		fmt.Fprintf(&b, "link:\n  listen: %s\n", scalar(cfg.Link.Listen))
	}
	if cfg.Agents != defaults.Agents {
		b.WriteString("\nagents:\n")
		if cfg.Agents.Listen != "" {
			fmt.Fprintf(&b, "  listen: %s\n", scalar(cfg.Agents.Listen))
		}
		if cfg.Agents.CallWithoutApproval {
			b.WriteString("  call_without_approval: true\n")
		}
	}
	if cfg.Assistant != defaults.Assistant {
		fmt.Fprintf(&b, "\nassistant:\n  limit: %s\n", cfg.Assistant.Limit)
		if cfg.Assistant.Voice != "" {
			fmt.Fprintf(&b, "  voice: %s\n", scalar(cfg.Assistant.Voice))
		}
		if cfg.Assistant.Language != "" {
			fmt.Fprintf(&b, "  language: %s\n", scalar(cfg.Assistant.Language))
		}
	}
	if cfg.SecretsFile != defaults.SecretsFile {
		fmt.Fprintf(&b, "\nsecrets_file: %s\n", scalar(cfg.SecretsFile))
	}
	if cfg.SessionFile != defaults.SessionFile {
		fmt.Fprintf(&b, "\nsession_file: %s\n", scalar(cfg.SessionFile))
	}
	if cfg.MaxPending != defaults.MaxPending {
		fmt.Fprintf(&b, "\nmax_pending: %d\n", cfg.MaxPending)
	}
	if cfg.MaxBytes != defaults.MaxBytes {
		fmt.Fprintf(&b, "\nmax_bytes: %d\n", cfg.MaxBytes)
	}
	if cfg.RuntimeDir != defaults.RuntimeDir {
		fmt.Fprintf(&b, "\nruntime_dir: %s\n", scalar(cfg.RuntimeDir))
	}
	document = []byte(b.String())

	// Marshal credentials as data so no character can alter the document structure.
	type telegramSecrets struct {
		BotToken string `yaml:"bot_token"`
		APIID    int    `yaml:"api_id,omitempty"`
		APIHash  string `yaml:"api_hash,omitempty"`
	}
	type geminiSecrets struct {
		APIKey string `yaml:"api_key"`
	}
	type agentsSecrets struct {
		Token string `yaml:"token"`
	}
	secrets := struct {
		Telegram telegramSecrets `yaml:"telegram"`
		Gemini   *geminiSecrets  `yaml:"gemini,omitempty"`
		Agents   *agentsSecrets  `yaml:"agents,omitempty"`
		LinkKey  string          `yaml:"link_key,omitempty"`
	}{Telegram: telegramSecrets{cfg.BotToken, cfg.Account.APIID, cfg.Account.APIHash}}
	if cfg.GeminiKey != "" {
		secrets.Gemini = &geminiSecrets{cfg.GeminiKey}
	}
	if cfg.LinkKey != (link.Key{}) {
		secrets.LinkKey = cfg.LinkKey.String()
	}
	if cfg.AgentsToken != "" {
		secrets.Agents = &agentsSecrets{cfg.AgentsToken}
	}
	body, err := yaml.Marshal(secrets)
	if err != nil {
		return nil, nil, fmt.Errorf("encode credentials: %w", err)
	}
	credentials = append([]byte("# The bot token, the API application of the phone-call account when calls are set up, the key of Gemini for the AI on calls,\n# the token of AI agents, and the key that both machines of a split installation have.\n"+
		"# Keep this file private: mode 0600.\n"), body...)

	// Refuse to write anything the service would reject at startup.
	if _, err := config.Parse(document, credentials); err != nil {
		return nil, nil, fmt.Errorf("validate generated files: %w", err)
	}
	return document, credentials, nil
}

// scalar encodes one string as a YAML scalar, quoting it when needed.
func scalar(value string) string {
	encoded, err := yaml.Marshal(value)
	if err != nil {
		return strconv.Quote(value)
	}
	return strings.TrimSuffix(string(encoded), "\n")
}

// cleanNumber keeps a phone number safe to place inside a one-line comment.
func cleanNumber(number string) string {
	return strings.Map(func(char rune) rune {
		if (char >= '0' && char <= '9') || strings.ContainsRune("+ -()", char) {
			return char
		}
		return -1
	}, number)
}

// writeFiles stores credentials first so the routing file is never loaded without them.
func writeFiles(configPath, secretsPath string, document, credentials []byte) error {
	// Create directories the service account can traverse.
	for _, dir := range []string{filepath.Dir(secretsPath), filepath.Dir(configPath)} {
		if err := ensureDir(dir); err != nil {
			return err
		}
	}

	// Replace each file atomically so a crash never leaves a partial file.
	if err := writeAtomic(secretsPath, credentials); err != nil {
		return fmt.Errorf("write secrets: %w", err)
	}
	if err := writeAtomic(configPath, document); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	return nil
}

func ensureDir(dir string) error {
	if _, err := os.Stat(dir); err == nil {
		return nil
	}
	if err := os.MkdirAll(dir, 0750); err != nil {
		return fmt.Errorf("create directory: %w", err)
	}
	if err := os.Chmod(dir, 0750); err != nil {
		return fmt.Errorf("set directory mode: %w", err)
	}
	if _, gid, ok := serviceIDs(); ok {
		if err := os.Chown(dir, -1, gid); err != nil {
			return fmt.Errorf("set directory group: %w", err)
		}
	}
	return nil
}

// writeAtomic replaces a file the service reads, and gives it to the service account.
func writeAtomic(path string, data []byte) error {
	uid, gid, ok := serviceIDs()
	if !ok {
		uid, gid = -1, -1
	}
	return atomicfile.Write(path, data, uid, gid)
}

// prepareSessionDir creates the session file's directory, private to the service account.
func prepareSessionDir(sessionFile string) error {
	dir := filepath.Dir(sessionFile)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create session directory: %w", err)
	}
	return giveToService(dir)
}

// giveToService hands a file written by root during setup to the service account.
func giveToService(path string) error {
	uid, gid, ok := serviceIDs()
	if !ok {
		return nil
	}
	if err := os.Chown(path, uid, gid); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("set owner of %s: %w", path, err)
	}
	return nil
}

// serviceIDs finds the service account, when it exists, so the service can read its files.
func serviceIDs() (uid, gid int, ok bool) {
	account, err := user.Lookup(serviceAccount)
	if err != nil {
		return 0, 0, false
	}
	uid, uidErr := strconv.Atoi(account.Uid)
	gid, gidErr := strconv.Atoi(account.Gid)
	return uid, gid, uidErr == nil && gidErr == nil
}
