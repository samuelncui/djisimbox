package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// output runs a command and returns what it prints.
func output(t *testing.T, args ...string) (string, error) {
	t.Helper()
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	stdout := os.Stdout
	os.Stdout = write
	err = execute(args, slog.New(slog.DiscardHandler))
	os.Stdout = stdout
	write.Close()
	text, readErr := io.ReadAll(read)
	if readErr != nil {
		t.Fatal(readErr)
	}
	return string(text), err
}

func TestHelpAndMistakes(t *testing.T) {
	// Whoever asks, or does not know what to ask, learns all commands and roles.
	for _, args := range [][]string{{}, {"help"}, {"--help"}, {"-h"}, {"run", "--help"}, {"check", "-h"}, {"status", "--help"}} {
		text, err := output(t, args...)
		if err != nil {
			t.Errorf("%v: %v", args, err)
		}
		for _, want := range []string{"run ", "check ", "status ", "setup ", "version ", "--config", "--role", "all ", "modem ", "server ", "--verbose"} {
			if !strings.Contains(text, "  "+want) {
				t.Errorf("%v: no %q in the help", args, want)
			}
		}
	}

	// A mistake does not start anything.
	for name, args := range map[string][]string{
		"command": {"board"}, "option": {"run", "--rolle", "modem"}, "argument": {"run", "modem"}, "verbose": {"check", "--verbose"},
	} {
		if text, err := output(t, args...); err == nil || text != "" || !strings.Contains(err.Error(), "djisimbox help") {
			t.Errorf("%s: printed %q, error %v", name, text, err)
		}
	}
}

func TestTheRoleDecidesWhatIsChecked(t *testing.T) {
	// The runtime directory has to be in memory.
	memory, err := os.MkdirTemp("/dev/shm", "djisimbox-test-")
	if err != nil {
		t.Skip("no tmpfs at /dev/shm")
	}
	t.Cleanup(func() { _ = os.RemoveAll(memory) })
	dir := t.TempDir()
	write := func(name, text string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	rules := write("assistant.txt", "Take a message.\n")
	secrets := write("secrets.yaml", "telegram:\n  bot_token: \"123456:"+strings.Repeat("a", 35)+"\"\n  api_id: 1\n  api_hash: \""+
		strings.Repeat("0", 32)+"\"\ngemini:\n  api_key: synthetic\nlink_key: \""+strings.Repeat("A", 42)+"Q=\"\n")
	config := write("config.yaml", "version: 2\nruntime_dir: "+filepath.Join(memory, "run")+"\nsecrets_file: "+secrets+
		"\nlink:\n  listen: 127.0.0.1:8000\nroutes:\n  - iccid: \"89000000000000000001\"\n    assistant_file: "+rules+"\n    recipients: [\"123456789\"]\n")

	// The server has no modems to look at.
	text, err := output(t, "check", "--config", config, "--role", "server")
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(text), &got); err != nil {
		t.Fatal(err)
	}
	if got["role"] != "server" || got["listen"] != "127.0.0.1:8000" || got["configured_sims"] != 1.0 || got["modems"] != nil {
		t.Errorf("printed %s", text)
	}

	// What the role lacks is an error, and so are rules that nobody could follow.
	if _, err := output(t, "check", "--config", config, "--role", "modem"); err == nil || !strings.Contains(err.Error(), "link.connect") {
		t.Errorf("error %v", err)
	}
	write("assistant.txt", " \n")
	if _, err := output(t, "check", "--config", config, "--role", "server"); err == nil || !strings.Contains(err.Error(), "assistant_file") {
		t.Errorf("error %v", err)
	}
}
