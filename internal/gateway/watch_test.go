package gateway

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/samuelncui/djisimbox/internal/modem"
	"github.com/samuelncui/djisimbox/internal/telegram"
)

// modemsNow is a fakeModem whose modems the test changes.
type modemsNow struct {
	*fakeModem
	devices []modem.Device
	err     error
}

func (m *modemsNow) Devices(context.Context) ([]modem.Device, error) { return m.devices, m.err }

func TestRecipientsHearOfASIMThatCannotReceive(t *testing.T) {
	const ok, searching = int32(8), int32(7)
	h := newHarness(t)
	modems := &modemsNow{fakeModem: h.modem}
	h.gw.modem = modems
	watched, now := map[string]*simWatch{}, time.Now()
	h.tg.to = nil
	at := func(minutes time.Duration, a, b int32, want ...string) {
		t.Helper()
		modems.devices = nil
		if a != 0 {
			modems.devices = append(modems.devices, modem.Device{Path: modemPath, SIMID: iccidA, OwnNumber: "+6581234567", State: a})
		}
		if b != 0 {
			modems.devices = append(modems.devices, modem.Device{Path: modemB, SIMID: iccidB, State: b})
		}
		h.tg.sent, h.tg.to = nil, nil
		h.gw.checkSIMs(context.Background(), watched, now.Add(minutes*time.Minute))
		if !slices.Equal(h.tg.sent, want) {
			t.Fatalf("after %d minutes: sent %q, want %q", minutes, h.tg.sent, want)
		}
	}

	// A short loss is not worth a message, and a new one counts anew.
	at(0, ok, ok)
	at(1, 0, ok)
	at(5, ok, ok)
	at(6, 0, searching)
	at(10, 0, searching)

	// A lasting one is told once to every recipient of the SIM, by the number it had, with the reason.
	gone := "+6581234567 cannot receive SMS or calls. This started more than 5 minutes ago. Cause: " +
		"no connected modem has this SIM. I will tell you when it works again."
	silent := "work cannot receive SMS or calls. This started more than 5 minutes ago. Cause: " +
		"this SIM is not connected to the network of its carrier. I will tell you when it works again."
	at(11, 0, searching, gone, silent, silent)
	if !slices.Equal(h.tg.to, []string{"700000001", "700000001", "42"}) {
		t.Fatalf("told %q", h.tg.to)
	}
	at(60, 0, searching)

	// So is the end of it.
	at(61, ok, searching, "+6581234567 works again. It can receive SMS and calls.")
	at(62, ok, ok, "work works again. It can receive SMS and calls.", "work works again. It can receive SMS and calls.")
	at(63, ok, ok)
}

func TestEveryRecipientHearsOfItOnce(t *testing.T) {
	// One of two recipients cannot be reached at first, neither when the SIM goes nor when it comes back.
	h := newHarness(t)
	h.gw.cfg.Routes = h.gw.cfg.Routes[1:]
	modems := &modemsNow{fakeModem: h.modem}
	h.gw.modem = modems
	watched, now := map[string]*simWatch{}, time.Now()
	for minute, unreachable := range []string{"", "", "", "", "", "42", "", "", "42", "", ""} {
		if minute == 8 {
			modems.devices = []modem.Device{{Path: modemB, SIMID: iccidB, State: 8}}
		}
		h.tg.unreachable = unreachable
		h.gw.checkSIMs(context.Background(), watched, now.Add(time.Duration(minute)*time.Minute))
	}
	if want := []string{"700000001", "42", "700000001", "42"}; !slices.Equal(h.tg.to, want) {
		t.Fatalf("told %q: %q", h.tg.to, h.tg.sent)
	}
}

// blockedBot is a bot that every recipient has blocked.
type blockedBot struct {
	*fakeTelegram
	tries int
}

func (b *blockedBot) Send(context.Context, string, string, telegram.Keyboard) (int64, error) {
	b.tries++
	return 0, &telegram.Error{Code: 403, Permanent: true}
}

func TestABlockedBotTriesOnce(t *testing.T) {
	h := newHarness(t)
	h.gw.cfg.Routes = h.gw.cfg.Routes[:1]
	bot := &blockedBot{fakeTelegram: h.tg}
	h.gw.modem, h.gw.chat = &modemsNow{fakeModem: h.modem}, bot
	watched, now := map[string]*simWatch{}, time.Now()
	for minute := range 20 {
		h.gw.checkSIMs(context.Background(), watched, now.Add(time.Duration(minute)*time.Minute))
	}
	if bot.tries != 1 {
		t.Fatalf("tried %d times", bot.tries)
	}
}

func TestSIMsAreWatchedWhileRunning(t *testing.T) {
	h := newHarness(t)
	h.gw.modem = &modemsNow{fakeModem: h.modem}
	h.gw.watchEvery, h.gw.simLost = 5*time.Millisecond, 20*time.Millisecond
	h.run()
	h.waitFor("notices", func() bool { return len(h.tg.records()) == 3 }) // One SIM has one recipient, the other two.
}

func TestSIMNoticesAreTriedAgain(t *testing.T) {
	h := newHarness(t)
	h.gw.cfg.Routes = h.gw.cfg.Routes[:1]
	modems := &modemsNow{fakeModem: h.modem, err: errors.New("no answer")}
	h.gw.modem = modems
	watched, now := map[string]*simWatch{}, time.Now()

	// Neither the loss nor the return gets through at first.
	h.tg.unreachable = "700000001"
	h.gw.checkSIMs(context.Background(), watched, now)
	h.gw.checkSIMs(context.Background(), watched, now.Add(5*time.Minute))
	h.tg.unreachable = ""
	h.gw.checkSIMs(context.Background(), watched, now.Add(6*time.Minute))
	modems.devices, modems.err = []modem.Device{{Path: modemPath, SIMID: iccidA, State: 8}}, nil
	h.tg.unreachable = "700000001"
	h.gw.checkSIMs(context.Background(), watched, now.Add(7*time.Minute))
	h.tg.unreachable = ""
	h.gw.checkSIMs(context.Background(), watched, now.Add(8*time.Minute))
	h.gw.checkSIMs(context.Background(), watched, now.Add(9*time.Minute))
	if want := []string{"ICCID ending 5678 cannot receive SMS or calls. This started more than 5 minutes ago. Cause: unknown, but the log of the device has the details. " +
		"I will tell you when it works again.", "ICCID ending 5678 works again. It can receive SMS and calls."}; !slices.Equal(h.tg.sent, want) {
		t.Fatalf("sent %q", h.tg.sent)
	}
}
