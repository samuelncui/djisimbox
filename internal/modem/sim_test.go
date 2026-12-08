package modem

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

// TestMissingSIMIsReportedOnce: a modem without a SIM is skipped on every pass but
// logged only once, and again only after a SIM came and went.
func TestMissingSIMIsReportedOnce(t *testing.T) {
	var logs bytes.Buffer
	c := &Client{log: slog.New(slog.NewTextHandler(&logs, nil))}
	empty := Device{Path: root + "/Modem/1"}
	for range 3 {
		if c.simPresent(empty) {
			t.Fatal("a modem without a SIM was reconciled")
		}
	}
	if n := strings.Count(logs.String(), "no SIM"); n != 1 {
		t.Fatalf("missing SIM logged %d times, want 1", n)
	}
	if !c.simPresent(Device{Path: empty.Path, SIMID: "8900000000000005678"}) {
		t.Fatal("a modem with a SIM was skipped")
	}
	c.simPresent(empty)
	if n := strings.Count(logs.String(), "no SIM"); n != 2 {
		t.Fatalf("a removed SIM was not reported again: %d", n)
	}
}
