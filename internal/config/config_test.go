package config

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

// testHash and testToken stand in for an api_hash and a bot token; errors must never echo them.
const (
	testHash  = "abababababababababababababababab"
	testToken = "123456789:synthetic_test_token_0123456789"
)

func TestRecipientsAreCanonicalBeforeDelivery(t *testing.T) {
	// Numeric aliases accepted by parsing must become valid Telegram user IDs.
	document := baseDocument()
	document["routes"] = []Route{{ICCID: "89000000000000000001", Name: "SIM",
		Recipients: []string{"+00123", " 456"}}}
	path := writeFixture(t, document, validSecrets(), 0600)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	route, ok := cfg.Route("89000000000000000001")
	if !ok || route.Recipients[0] != "123" || route.Recipients[1] != "456" {
		t.Fatal("numeric aliases reached the delivery client")
	}
}

func TestLoadDefaultsAndSIMRoutes(t *testing.T) {
	// Give two SIMs independent recipients reached through the one account.
	document := baseDocument()
	document["routes"] = []Route{
		{ICCID: "89000000000000000001", Name: "Personal", Recipients: []string{"123456789"}},
		{ICCID: "89000000000000000002", Name: "工作", Recipients: []string{"100000000001", "987654321"}},
	}
	path := writeFixture(t, document, validSecrets(), 0600)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	// Omitted values use service defaults while routes preserve recipient order.
	if cfg.RuntimeDir != "/run/djisimbox" || cfg.MaxPending != 10000 || cfg.MaxBytes != 16777216 ||
		cfg.SessionFile != "/var/lib/djisimbox/telegram-session.json" {
		t.Fatalf("unexpected defaults: runtime_dir=%q session_file=%q max_pending=%d max_bytes=%d",
			cfg.RuntimeDir, cfg.SessionFile, cfg.MaxPending, cfg.MaxBytes)
	}
	if cfg.Account.APIID != 123456 || cfg.Account.APIHash != testHash {
		t.Fatal("account credentials were not loaded")
	}
	personal, ok := cfg.Route("89000000000000000001")
	if !ok || personal.Name != "Personal" || len(personal.Recipients) != 1 || personal.Recipients[0] != "123456789" {
		t.Fatal("personal SIM did not map to its recipient")
	}
	work, ok := cfg.Route("89000000000000000002")
	if !ok || work.Name != "工作" || len(work.Recipients) != 2 || work.Recipients[0] != "100000000001" {
		t.Fatal("work SIM did not map to its ordered recipients")
	}
	if _, ok := cfg.Route("89000000000000000003"); ok {
		t.Fatal("unknown SIM unexpectedly received a route")
	}
}

func TestLoadHandWrittenYAML(t *testing.T) {
	// Operators write comments and unquoted numbers; ICCIDs and user IDs must keep their exact digits.
	dir := t.TempDir()
	secretPath := filepath.Join(dir, "secrets.yaml")
	if err := os.WriteFile(secretPath, []byte("# Telegram\ntelegram:\n  bot_token: "+testToken+"\n  api_id: 123456\n  api_hash: "+testHash+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.yaml")
	document := "version: 2 # format version\nsecrets_file: " + secretPath + "\nroutes:\n" +
		"  # name omitted: notifications show the SIM's own number\n" +
		"  - iccid: 89000000000000000101\n    recipients:\n      - 700000001\n" +
		"  - iccid: 89000000000000000102\n    name: 工作卡\n    recipients: [1234567890]\n"
	if err := os.WriteFile(path, []byte(document), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	// The unnamed route stays unnamed so delivery can choose the SIM's own number.
	first, ok := cfg.Route("89000000000000000101")
	if !ok || first.Name != "" || first.Recipients[0] != "700000001" {
		t.Fatalf("unquoted ICCID or user ID changed: %+v", first)
	}
	second, ok := cfg.Route("89000000000000000102")
	if !ok || second.Name != "工作卡" || second.Recipients[0] != "1234567890" {
		t.Fatalf("flow-style recipient changed: %+v", second)
	}
	if cfg.Account.APIHash != testHash {
		t.Fatal("unquoted api_hash was not loaded")
	}
}

func TestLanguage(t *testing.T) {
	// Omitted language keeps Chinese notifications; only the two supported languages are accepted.
	for _, tc := range []struct {
		value string
		want  string
		valid bool
	}{
		{"", LanguageChinese, true},
		{LanguageEnglish, LanguageEnglish, true},
		{LanguageChinese, LanguageChinese, true},
		{"fr", "", false},
		{"EN", "", false},
	} {
		t.Run(tc.value, func(t *testing.T) {
			document := baseDocument()
			if tc.value != "" {
				document["language"] = tc.value
			}
			cfg, err := Load(writeFixture(t, document, validSecrets(), 0600))
			if !tc.valid {
				if err == nil {
					t.Fatal("unsupported language accepted")
				}
				return
			}
			if err != nil || cfg.Language != tc.want {
				t.Fatalf("language=%q err=%v", cfg.Language, err)
			}
		})
	}
}

func TestParseValidatesDocumentsInMemory(t *testing.T) {
	// Setup validates generated files before writing them; the same rules apply as for Load.
	document := []byte("version: 2\nlanguage: en\nroutes:\n  - iccid: \"89000000000000000001\"\n" +
		"    recipients: [\"123456789\"]\n")
	cfg, err := Parse(document, []byte(validSecrets()))
	if err != nil || cfg.Language != LanguageEnglish || cfg.Account.APIID != 123456 {
		t.Fatalf("Parse: cfg=%+v err=%v", cfg, err)
	}
	if _, err := Parse(document, []byte(`{"telegram":{}}`)); err == nil {
		t.Fatal("a missing bot token was accepted")
	}
	if _, err := Parse([]byte("version: 3\n"), []byte(validSecrets())); err == nil {
		t.Fatal("invalid configuration was accepted")
	}
	_, err = Parse([]byte("version: 1\n"), []byte(validSecrets()))
	if err == nil || !strings.Contains(err.Error(), "djisimbox setup") {
		t.Fatalf("a configuration of an earlier format must point to setup: %v", err)
	}
}

func TestPublishedExamplesLoad(t *testing.T) {
	// Copy the packaged examples privately and point the config at the example secrets.
	dir := t.TempDir()
	secrets, err := os.ReadFile("../../examples/secrets.yaml")
	if err != nil {
		t.Fatal(err)
	}
	secretPath := filepath.Join(dir, "secrets.yaml")
	if err := os.WriteFile(secretPath, secrets, 0600); err != nil {
		t.Fatal(err)
	}
	document, err := os.ReadFile("../../examples/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, append(document, []byte("secrets_file: "+secretPath+"\n")...), 0600); err != nil {
		t.Fatal(err)
	}

	// The examples must stay valid for the loader users run.
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("examples do not load: %v", err)
	}
	if _, ok := cfg.Route("89000000000000000001"); !ok {
		t.Fatal("example route is missing")
	}
}

func TestLoadReportsYAMLLineWithoutValues(t *testing.T) {
	// A misspelled key points to its line without echoing the key, which could be a pasted credential.
	path := writeFixture(t, baseDocument(), validSecrets(), 0600)
	if err := os.WriteFile(path, []byte("version: 2\nroutes: []\n"+testHash+": true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := Load(path)
	if err == nil {
		t.Fatal("unknown field was accepted")
	}
	if !strings.Contains(err.Error(), "line 3") || strings.Contains(err.Error(), testHash) {
		t.Fatalf("unexpected error text: %v", err)
	}
}

func TestLoadEmptyRoutesQuarantinesAllSIMs(t *testing.T) {
	// An operator can start safely before any SIM mapping exists.
	document := baseDocument()
	document["routes"] = []Route{}
	path := writeFixture(t, document, validSecrets(), 0400)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, ok := cfg.Route("89000000000000000001"); ok {
		t.Fatal("empty routing configuration matched a SIM")
	}
}

func TestLoadConfigurationValidation(t *testing.T) {
	// Every case changes one valid configuration rule while keeping secrets valid.
	cases := []struct {
		name   string
		change func(map[string]any)
	}{
		{"missing version", func(doc map[string]any) { delete(doc, "version") }},
		{"earlier version", func(doc map[string]any) { doc["version"] = 1 }},
		{"unsupported version", func(doc map[string]any) { doc["version"] = 3 }},
		{"relative session", func(doc map[string]any) { doc["session_file"] = "session.json" }},
		{"unclean session", func(doc map[string]any) { doc["session_file"] = "/var/lib/../session.json" }},
		{"relative runtime", func(doc map[string]any) { doc["runtime_dir"] = "djisimbox" }},
		{"empty runtime", func(doc map[string]any) { doc["runtime_dir"] = "" }},
		{"unclean runtime", func(doc map[string]any) { doc["runtime_dir"] = "/run/../tmp/djisimbox" }},
		{"repeated slash runtime", func(doc map[string]any) { doc["runtime_dir"] = "/run//djisimbox" }},
		{"trailing slash runtime", func(doc map[string]any) { doc["runtime_dir"] = "/run/djisimbox/" }},
		{"NUL runtime", func(doc map[string]any) { doc["runtime_dir"] = "/run/djisimbox\x00" }},
		{"relative secrets", func(doc map[string]any) { doc["secrets_file"] = "credentials.json" }},
		{"empty secrets", func(doc map[string]any) { doc["secrets_file"] = "" }},
		{"zero pending", func(doc map[string]any) { doc["max_pending"] = 0 }},
		{"negative pending", func(doc map[string]any) { doc["max_pending"] = -1 }},
		{"excess pending", func(doc map[string]any) { doc["max_pending"] = 1000001 }},
		{"zero bytes", func(doc map[string]any) { doc["max_bytes"] = 0 }},
		{"negative bytes", func(doc map[string]any) { doc["max_bytes"] = -1 }},
		{"insufficient bytes", func(doc map[string]any) { doc["max_bytes"] = 1023 }},
		{"excess bytes", func(doc map[string]any) { doc["max_bytes"] = 1073741825 }},
		{"removed database", func(doc map[string]any) { doc["database"] = "/var/lib/djisimbox/messages.db" }},
		{"removed retention", func(doc map[string]any) { doc["retention_days"] = 30 }},
		{"unknown field", func(doc map[string]any) { doc["typo"] = "private value" }},
		{"inline credentials", func(doc map[string]any) { doc["telegram"] = map[string]any{"api_id": 1, "api_hash": testHash} }},
		{"removed bots", func(doc map[string]any) { doc["bots"] = map[string]string{"default": "x"} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Apply the invalid field after installing the private fixture's path.
			path := writeFixture(t, baseDocument(), validSecrets(), 0600)
			document := readDocument(t, path)
			tc.change(document)
			writeDocument(t, path, document)
			if _, err := Load(path); err == nil {
				t.Fatal("invalid configuration was accepted")
			}
		})
	}
}

func TestLoadAcceptedBoundaries(t *testing.T) {
	// Exercise the inclusive limits and count display names in runes, not bytes.
	cases := []struct {
		name    string
		pending int
		bytes   int64
		iccid   string
		userID  string
	}{
		{"minimum", 1, 1024, "890000000000000001", "1"},
		{"maximum", 1000000, 1073741824, "8900000000000000000001", "9223372036854775807"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Each endpoint remains a usable route after loading.
			document := baseDocument()
			document["max_pending"] = tc.pending
			document["max_bytes"] = tc.bytes
			document["routes"] = []Route{{
				ICCID: tc.iccid, Name: strings.Repeat("中", 80),
				Recipients: []string{tc.userID},
			}}
			path := writeFixture(t, document, validSecrets(), 0600)
			cfg, err := Load(path)
			if err != nil {
				t.Fatalf("boundary configuration: %v", err)
			}
			if _, ok := cfg.Route(tc.iccid); !ok {
				t.Fatal("accepted SIM was absent from the routing index")
			}
			if cfg.MaxPending != tc.pending || cfg.MaxBytes != tc.bytes {
				t.Fatal("explicit queue limits were not preserved")
			}
		})
	}
}

func TestLoadRouteValidation(t *testing.T) {
	// Invalid routing must fail before any message can be sent to a recipient.
	cases := []struct {
		name   string
		change func(*Route)
	}{
		{"short ICCID", func(route *Route) { route.ICCID = "123" }},
		{"long ICCID", func(route *Route) { route.ICCID = strings.Repeat("1", 23) }},
		{"nondigit ICCID", func(route *Route) { route.ICCID = "8900000000000000000x" }},
		{"blank name", func(route *Route) { route.Name = "  " }},
		{"long name", func(route *Route) { route.Name = strings.Repeat("中", 81) }},
		{"multiline name", func(route *Route) { route.Name = "SIM\nsecond line" }},
		{"unicode line separator", func(route *Route) { route.Name = "SIM\u2028second line" }},
		{"control in name", func(route *Route) { route.Name = "SIM\x00name" }},
		{"no recipients", func(route *Route) { route.Recipients = nil }},
		{"empty user", func(route *Route) { route.Recipients[0] = "" }},
		{"username", func(route *Route) { route.Recipients[0] = "@example" }},
		{"zero chat", func(route *Route) { route.Recipients[0] = "0" }},
		{"overflow user", func(route *Route) { route.Recipients[0] = "9223372036854775808" }},
		{"duplicate recipient", func(route *Route) { route.Recipients = append(route.Recipients, route.Recipients[0]) }},
		{"equivalent user", func(route *Route) { route.Recipients = append(route.Recipients, "+123456789") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Keep the secret and other routes valid to isolate the rejected rule.
			route := baseRoute()
			tc.change(&route)
			document := baseDocument()
			document["routes"] = []Route{route}
			path := writeFixture(t, document, validSecrets(), 0600)
			if _, err := Load(path); err == nil {
				t.Fatal("invalid SIM route was accepted")
			}
		})
	}
}

func TestLoadRejectsDuplicateSIM(t *testing.T) {
	// One SIM cannot silently replace an earlier recipient mapping.
	document := baseDocument()
	document["routes"] = []Route{baseRoute(), baseRoute()}
	path := writeFixture(t, document, validSecrets(), 0600)
	if _, err := Load(path); err == nil {
		t.Fatal("duplicate SIM routes were accepted")
	}
}

func TestLoadStrictYAMLAndNoSecretLeakage(t *testing.T) {
	// Exercise decoder failures whose underlying errors can contain dynamic values.
	cases := []struct {
		name    string
		secrets string
	}{
		{"unknown field", `{"telegram":{"api_id":123456,"api_hash":"` + testHash + `"},"` + testHash + `":true}`},
		{"unknown nested field", `{"telegram":{"api_id":123456,"` + testHash + `":true}}`},
		{"trailing object", validSecrets() + ` {"api_hash":"` + testHash + `"}`},
		{"trailing null", validSecrets() + ` null`},
		{"trailing garbage", validSecrets() + testHash},
		{"not object", `"` + testHash + `"`},
		{"null", `null`},
		{"removed bots", `{"bots":{"default":"` + testToken + `"}}`},
		{"missing bot token", `{"telegram":{"api_id":123456,"api_hash":"` + testHash + `"}}`},
		{"malformed bot token", `{"telegram":{"bot_token":"123456789:short"}}`},
		{"missing api_id", `{"telegram":{"bot_token":"` + testToken + `","api_hash":"` + testHash + `"}}`},
		{"zero api_id", `{"telegram":{"bot_token":"` + testToken + `","api_id":0,"api_hash":"` + testHash + `"}}`},
		{"short api_hash", `{"telegram":{"bot_token":"` + testToken + `","api_id":123456,"api_hash":"abababababababab"}}`},
		{"uppercase api_hash", `{"telegram":{"bot_token":"` + testToken + `","api_id":123456,"api_hash":"` + strings.ToUpper(testHash) + `"}}`},
		{"second document", validSecrets() + "\n---\ntelegram:\n  api_hash: \"" + testHash + "\"\n"},
		{"duplicate key", "telegram:\n  api_hash: \"" + testHash + "\"\n  api_hash: \"" + testHash + "\"\n"},
		{"list", "- " + testHash + "\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Errors are safe for production logs regardless of a malformed body.
			path := writeFixture(t, baseDocument(), tc.secrets, 0600)
			_, err := Load(path)
			if err == nil {
				t.Fatal("invalid secrets were accepted")
			}
			for _, sensitive := range []string{testHash, "89000000000000000001", "123456789", "synthetic_test_token", "short"} {
				if strings.Contains(err.Error(), sensitive) {
					t.Fatal("error exposed credential or routing data")
				}
			}
		})
	}
}

func TestLoadStrictConfigYAML(t *testing.T) {
	// Config decoding also sanitizes untrusted keys and rejects extra documents.
	cases := []string{
		`{"version":2,"` + testHash + `":true}`,
		`{"version":2,"routes":{"` + testHash + `":true}}`,
		`{"version":2} {}`,
		`{"version":2} null`,
		`null`,
		`[]`,
		"~\n",
		"# only a comment\n",
		"version: 2\n---\nversion: 2\n",
		"version: 2\nversion: 2\n",
	}
	for _, data := range cases {
		// Keep each malformed document isolated from previous decoder state.
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := Load(path)
		if err == nil {
			t.Fatalf("invalid configuration YAML was accepted: %q", data)
		}
		if strings.Contains(err.Error(), testHash) {
			t.Fatal("config decoder exposed an untrusted key")
		}
	}
}

func TestLoadPrivateSecretsPermissions(t *testing.T) {
	// Read-only owner credentials work; any group or other access is rejected.
	for _, mode := range []os.FileMode{0400, 0600, 0640, 0604, 0644, 0700} {
		t.Run(mode.String(), func(t *testing.T) {
			// Assert the same permissions policy independently of the current umask.
			path := writeFixture(t, baseDocument(), validSecrets(), mode)
			_, err := Load(path)
			if mode.Perm()&0077 == 0 {
				if err != nil {
					t.Fatalf("private file was rejected: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("shared credential file was accepted")
			}
		})
	}
}

func TestLoadFileBounds(t *testing.T) {
	// Oversized files are rejected before parsing or exposing their contents.
	path := writeFixture(t, baseDocument(), strings.Repeat(" ", maxFileSize+1), 0600)
	if _, err := Load(path); err == nil {
		t.Fatal("oversized credentials were accepted")
	}
	if err := os.WriteFile(path, []byte(strings.Repeat(" ", maxFileSize+1)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("oversized configuration was accepted")
	}

	// Neither directory inputs nor missing files are valid YAML documents.
	if _, err := Load(t.TempDir()); err == nil {
		t.Fatal("directory configuration was accepted")
	}
	if _, err := Load(filepath.Join(t.TempDir(), "absent.yaml")); err == nil {
		t.Fatal("missing configuration was accepted")
	}
}

func baseDocument() map[string]any {
	return map[string]any{"version": 2, "routes": []Route{baseRoute()}}
}

func baseRoute() Route {
	return Route{
		ICCID: "89000000000000000001", Name: "Test SIM",
		Recipients: []string{"123456789"},
	}
}

func validSecrets() string {
	return `{"telegram":{"bot_token":"` + testToken + `","api_id":123456,"api_hash":"` + testHash + `"}}`
}

func writeFixture(t *testing.T, document map[string]any, credentials string, mode os.FileMode) string {
	t.Helper()
	// Materialize private credentials separately from the routing document.
	dir := t.TempDir()
	secretPath := filepath.Join(dir, "secrets.yaml")
	if err := os.WriteFile(secretPath, []byte(credentials), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(secretPath, mode); err != nil {
		t.Fatal(err)
	}
	document["secrets_file"] = secretPath

	// Return the actual on-disk path so tests use the public load boundary.
	path := filepath.Join(dir, "config.yaml")
	writeDocument(t, path, document)
	return path
}

func writeDocument(t *testing.T, path string, document map[string]any) {
	t.Helper()
	// Marshal fixtures with the standard schema rather than string interpolation.
	data, err := yaml.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func readDocument(t *testing.T, path string) map[string]any {
	t.Helper()
	// Decode a fixture so individual invalid fields can be changed after setup.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := yaml.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	return document
}

func TestBotOnlyWithoutAccount(t *testing.T) {
	// Without the phone-call account the bot still delivers.
	route := baseRoute()
	route.Recipients = []string{"123456789", "700000001"}
	document := baseDocument()
	document["routes"] = []Route{route}
	cfg, err := Load(writeFixture(t, document, `{"telegram":{"bot_token":"`+testToken+`"}}`, 0600))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Calls() || cfg.BotToken != testToken {
		t.Fatalf("calls %v, token set %v", cfg.Calls(), cfg.BotToken == testToken)
	}
	if got, _ := cfg.Route("89000000000000000001"); got.Recipients[0] != "123456789" {
		t.Fatalf("recipients %v", got.Recipients)
	}
	full, err := Load(writeFixture(t, baseDocument(), validSecrets(), 0600))
	if err != nil || !full.Calls() {
		t.Fatalf("calls %v, %v", full != nil && full.Calls(), err)
	}
}

func TestRouteNumberLabels(t *testing.T) {
	route := baseRoute()
	route.Name, route.Number = "", "+6581234567"
	document := baseDocument()
	document["routes"] = []Route{route}
	cfg, err := Load(writeFixture(t, document, validSecrets(), 0600))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := cfg.Route("89000000000000000001")
	// The number the SIM reports wins; the configured one stands in; the ICCID is last.
	for _, test := range []struct{ own, want string }{{"+6590000000", "+6590000000"}, {"", "+6581234567"}} {
		if label := got.Label(LanguageEnglish, test.own); label != test.want {
			t.Errorf("own %q: label %q", test.own, label)
		}
	}
	if label := (Route{ICCID: "89000000000000000001"}).Label(LanguageEnglish, ""); label != "ICCID ending 0001" {
		t.Errorf("label %q", label)
	}
	route.Number = "call me"
	document["routes"] = []Route{route}
	if _, err := Load(writeFixture(t, document, validSecrets(), 0600)); err == nil || strings.Contains(err.Error(), "call me") {
		t.Fatalf("got %v", err)
	}
}

func TestHexadecimalICCID(t *testing.T) {
	// Operators may use A-F after the sixth character; ModemManager reports them in upper case.
	load := func(iccids ...string) (*Config, error) {
		document := baseDocument()
		var routes []Route
		for _, iccid := range iccids {
			routes = append(routes, Route{ICCID: iccid, Recipients: []string{"123456789"}})
		}
		document["routes"] = routes
		return Load(writeFixture(t, document, validSecrets(), 0600))
	}
	cfg, err := load("8900000000abcdef0001")
	if err != nil {
		t.Fatal(err)
	}
	if route, ok := cfg.Route("8900000000ABCDEF0001"); !ok || route.ICCID != "8900000000ABCDEF0001" {
		t.Fatalf("letters were not normalised: %+v", cfg.Routes)
	}
	if _, err := load("8900000000abcdef0001", "8900000000ABCDEF0001"); err == nil {
		t.Fatal("one SIM was configured twice")
	}
	for _, iccid := range []string{"89000A00000000000001", "8900000000ABCDEG0001", "89000000000000000"} {
		if _, err := load(iccid); err == nil {
			t.Errorf("ICCID %q accepted", iccid)
		}
	}
}

func TestRecipientsAreUsers(t *testing.T) {
	for _, recipient := range []string{"-1001234567", "0", "@example"} {
		document := baseDocument()
		document["routes"] = []Route{{ICCID: "89000000000000000001", Recipients: []string{recipient}}}
		_, err := Load(writeFixture(t, document, validSecrets(), 0600))
		if err == nil || !strings.Contains(err.Error(), "user ID") || !strings.Contains(err.Error(), "groups") {
			t.Errorf("recipient %q: error = %v", recipient, err)
		}
	}
}

func TestLabelTellsSIMsApart(t *testing.T) {
	// Two routes share a name, one of them typed with spaces around it; a third has its own.
	document := baseDocument()
	document["routes"] = []Route{
		{ICCID: "89000000000000001111", Name: "Work ", Recipients: []string{"123456789"}},
		{ICCID: "89000000000000002222", Name: "work", Recipients: []string{"123456789"}},
		{ICCID: "89000000000000003333", Name: "My\u3000Home", Recipients: []string{"123456789"}},
	}
	cfg, err := Load(writeFixture(t, document, validSecrets(), 0600))
	if err != nil {
		t.Fatal(err)
	}
	var labels []string
	for _, route := range cfg.Routes {
		labels = append(labels, route.Label(LanguageEnglish, "+6591234567"))
	}
	if want := []string{"Work · ICCID ending 1111", "work · ICCID ending 2222", "My Home"}; !slices.Equal(labels, want) {
		t.Fatalf("labels = %q, want %q", labels, want)
	}
}

func TestCallsPerSIM(t *testing.T) {
	const document = "version: 2\nroutes:\n  - iccid: \"89000000000000000001\"\n    recipients: [\"123456789\"]\n"
	credentials := []byte("telegram:\n  bot_token: \"123456789:synthetic_test_token_0123456789\"\n")
	for setting, off := range map[string]bool{"": false, "    calls: true\n": false, "    calls: false\n": true} {
		cfg, err := Parse([]byte(document+setting), credentials)
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.Routes[0].CallsOff(); got != off {
			t.Errorf("%q: calls off = %t", setting, got)
		}
	}
	if _, err := Parse([]byte(document+"    calls: never\n"), credentials); err == nil {
		t.Error("a word was accepted for calls")
	}
}

func TestAssistant(t *testing.T) {
	const secrets = "telegram:\n  bot_token: \"" + testToken + "\"\n  api_id: 1\n  api_hash: " + testHash + "\n"
	const key = "gemini:\n  api_key: synthetic-key\n"
	document := func(language, route, more string) []byte {
		return []byte("version: 2\nlanguage: " + language + "\nroutes:\n  - iccid: \"89000000000000000001\"\n" + route +
			"    recipients: [\"123\"]\n" + more)
	}
	const rules = "    assistant_file: /etc/djisimbox/assistant.txt\n"

	// The voice follows the language of the notifications, and one setting leaves the others alone.
	for _, test := range []struct {
		language, more, voice, spoken string
		limit                         time.Duration
	}{
		{"zh-CN", "", "zh-cn-techagent-1", "zh-CN", 3 * time.Minute},
		{"en", "", "Kore", "en-US", 3 * time.Minute},
		{"zh-CN", "assistant:\n  voice: zh-cn-concierge-1\n", "zh-cn-concierge-1", "zh-CN", 3 * time.Minute},
		{"en", "assistant:\n  language: de-DE\n  limit: 90s\n", "Kore", "de-DE", 90 * time.Second},
	} {
		cfg, err := Parse(document(test.language, rules, test.more), []byte(secrets+key))
		if err != nil {
			t.Errorf("%+v: %v", test, err)
			continue
		}
		voice, spoken := cfg.Speaker("")
		if voice != test.voice || spoken != test.spoken || cfg.Assistant.Limit != test.limit || cfg.GeminiKey != "synthetic-key" {
			t.Errorf("%+v gave %q, %q, %v", test, voice, spoken, cfg.Assistant.Limit)
		}
		if !cfg.Assisted(cfg.Routes[0]) {
			t.Errorf("%+v: the AI cannot answer", test)
		}
	}

	// A call in another language gets a voice of that language, and one in the same language the owner's voice.
	for _, test := range []struct{ more, language, voice, spoken string }{
		{"assistant:\n  voice: zh-cn-concierge-1\n", "zh-CN", "zh-cn-concierge-1", "zh-CN"},
		{"assistant:\n  voice: zh-cn-concierge-1\n", "en", "Kore", "en-US"},
		{"assistant:\n  voice: zh-cn-concierge-1\n", "en-SG", "Kore", "en-US"},
		{"assistant:\n  voice: zh-cn-concierge-1\n", "cmn-CN", "zh-cn-concierge-1", "zh-CN"},
		{"assistant:\n  voice: zh-cn-concierge-1\n", "ja-JP", "Kore", "ja-JP"},
		{"assistant:\n  voice: Puck\n  language: en-GB\n", "en", "Puck", "en-GB"},
	} {
		cfg, err := Parse(document("zh-CN", rules, test.more), []byte(secrets+key))
		if err != nil {
			t.Fatal(err)
		}
		if voice, spoken := cfg.Speaker(test.language); voice != test.voice || spoken != test.spoken {
			t.Errorf("%+v gave %q, %q", test, voice, spoken)
		}
	}

	// It answers only calls that would also ring the recipient, on a SIM that has rules for it.
	for _, test := range []struct{ route, secrets string }{
		{"", secrets + key},
		{rules + "    calls: false\n", secrets + key},
		{rules, "telegram:\n  bot_token: \"" + testToken + "\"\n" + key},
	} {
		cfg, err := Parse(document("en", test.route, ""), []byte(test.secrets))
		if err != nil {
			t.Errorf("%q: %v", test.route, err)
		} else if cfg.Assisted(cfg.Routes[0]) {
			t.Errorf("%q: the AI can answer", test.route)
		}
	}

	// Settings that could not work are refused, without quoting the key.
	for name, test := range map[string]struct{ route, more, secrets string }{
		"no key":        {rules, "", secrets},
		"bad key":       {rules, "", secrets + "gemini:\n  api_key: \"synthetic\\nkey\"\n"},
		"relative path": {"    assistant_file: assistant.txt\n", "", secrets + key},
		"no time":       {rules, "assistant:\n  limit: 5s\n", secrets + key},
		"too long":      {rules, "assistant:\n  limit: 1h\n", secrets + key},
		"no unit":       {rules, "assistant:\n  limit: soon\n", secrets + key},
	} {
		if _, err := Parse(document("en", test.route, test.more), []byte(test.secrets)); err == nil || strings.Contains(err.Error(), "synthetic") {
			t.Errorf("%s: error %v", name, err)
		}
	}
}

func TestRoles(t *testing.T) {
	key := strings.Repeat("A", 42) + "Q="
	bot, linkKey := "telegram:\n  bot_token: \""+testToken+"\"\n", "link_key: \""+key+"\"\n"
	const both = "version: 2\nlink:\n  listen: 127.0.0.1:8000\n  connect: [\"wss://server.example.com/secret-path\", \"ws://192.0.2.1:8000\"]\n"

	// One file can serve every role, and the role given to LoadRole goes before that in the file.
	dir := t.TempDir()
	load := func(document, secrets, role string) (*Config, error) {
		config, credentials := filepath.Join(dir, "config.yaml"), filepath.Join(dir, "secrets.yaml")
		if err := errors.Join(os.WriteFile(config, []byte(document+"secrets_file: "+credentials+"\n"), 0600), os.WriteFile(credentials, []byte(secrets), 0600)); err != nil {
			t.Fatal(err)
		}
		return LoadRole(config, role)
	}
	for _, test := range []struct{ inFile, given, want string }{
		{"", "", RoleAll}, {"role: modem\n", "", RoleModem}, {"role: server\n", "", RoleServer},
		{"", RoleModem, RoleModem}, {"role: modem\n", RoleServer, RoleServer}, {"role: server\n", RoleAll, RoleAll},
	} {
		cfg, err := load(both+test.inFile, bot+linkKey, test.given)
		if err != nil {
			t.Errorf("%+v: %v", test, err)
			continue
		}
		if cfg.Role != test.want || !cfg.Split() || len(cfg.Link.Connect) != 2 || cfg.Link.Connections != 4 {
			t.Errorf("%+v: role %q, link %+v", test, cfg.Role, cfg.Link)
		}

		// The credentials stay with the role that uses them.
		if (cfg.LinkKey.String() == key) != (test.want != RoleAll) || (cfg.BotToken == testToken) != (test.want != RoleModem) {
			t.Errorf("%+v: wrong credentials", test)
		}
	}
	if cfg, err := load("version: 2\n", bot, ""); err != nil || cfg.Role != RoleAll || cfg.Split() {
		t.Errorf("without a role: %+v, %v", cfg, err)
	}

	// The machine with the modems needs only the way to the server.
	if _, err := load("version: 2\nrole: modem\nlink:\n  connect: [\"wss://server.example.com\"]\n", linkKey, ""); err != nil {
		t.Error(err)
	}

	// What a role lacks is refused, without a word of what may be secret.
	for name, test := range map[string]struct{ document, secrets, role string }{
		"unknown role":     {both, bot + linkKey, "synthetic"},
		"nothing to dial":  {"version: 2\nlink:\n  listen: 127.0.0.1:8000\n", bot + linkKey, RoleModem},
		"nowhere to be":    {"version: 2\nlink:\n  connect: [\"ws://192.0.2.1:8000\"]\n", bot + linkKey, RoleServer},
		"modem's key":      {both, bot, RoleModem},
		"server's key":     {both, bot, RoleServer},
		"bad key":          {both, bot + "link_key: synthetic\n", RoleServer},
		"server's bot":     {both, linkKey, RoleServer},
		"not a socket":     {"version: 2\nlink:\n  connect: [\"https://server.example.com/secret-path\"]\n", bot + linkKey, RoleModem},
		"no port":          {"version: 2\nlink:\n  listen: 127.0.0.1\n", bot + linkKey, ""},
		"no connection":    {both + "  connections: 0\n", bot + linkKey, RoleModem},
		"unknown settings": {both + "  board: synthetic\n", bot + linkKey, ""},
	} {
		_, err := load(test.document, test.secrets, test.role)
		if err == nil || strings.Contains(err.Error(), "secret-path") || strings.Contains(err.Error(), "synthetic") || strings.Contains(err.Error(), key) {
			t.Errorf("%s: error %v", name, err)
		}
	}
}

func TestAgents(t *testing.T) {
	const secrets = "telegram:\n  bot_token: \"" + testToken + "\"\n"
	document := func(agents string) []byte {
		return []byte("version: 2\nroutes:\n  - iccid: \"89000000000000000001\"\n    recipients: [\"123\"]\n" + agents)
	}
	const listen = "agents:\n  listen: 127.0.0.1:8001\n"
	token := strings.Repeat("0a", 32)
	cfg, err := Parse(document(listen), []byte(secrets+"agents:\n  token: "+token+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Agents != (Agents{Listen: "127.0.0.1:8001"}) || cfg.AgentsToken != token {
		t.Errorf("agents %+v", cfg.Agents)
	}

	// Nobody is served by accident, or without a token that is hard to guess.
	if cfg, err := Parse(document(""), []byte(secrets)); err != nil || cfg.Agents != (Agents{}) {
		t.Errorf("without agents: %v", err)
	}
	for name, test := range map[string][2]string{
		"no token":    {listen, ""},
		"short token": {listen, "agents:\n  token: abc\n"},
		"no port":     {"agents:\n  listen: 127.0.0.1\n", "agents:\n  token: " + token + "\n"},
	} {
		if _, err := Parse(document(test[0]), []byte(secrets+test[1])); err == nil || strings.Contains(err.Error(), "abc") {
			t.Errorf("%s: error %v", name, err)
		}
	}
}
