package gateway

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/djisimbox/internal/simbox"
	"github.com/samuelncui/djisimbox/internal/telegram"
)

func TestRecipientsHearOfASIMThatCannotReceive(t *testing.T) {
	const absent, ok, searching = 0, 1, 2
	h := newHarness(t)
	watched, now := map[string]*simWatch{}, time.Now()
	h.tg.to = nil
	at := func(minutes time.Duration, a, b int, want ...string) {
		t.Helper()
		var sims []simbox.SIM
		if a != absent {
			sims = append(sims, simbox.SIM{ICCID: iccidA, Number: "+6581234567", Online: a == ok})
		}
		if b != absent {
			sims = append(sims, simbox.SIM{ICCID: iccidB, Online: b == ok})
		}
		h.gw.State(simbox.State{SIMs: sims})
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

func TestTheReasonIsTheRightOne(t *testing.T) {
	for problem, want := range map[simbox.Problem]string{
		simbox.ProblemLink:   "the device with the modems cannot be reached",
		simbox.ProblemModems: "the log of the device has the details",
		"":                   "no connected modem has this SIM",
	} {
		h := newHarness(t)
		h.gw.cfg.Routes = h.gw.cfg.Routes[:1]
		h.gw.State(simbox.State{Problem: problem})
		watched, now := map[string]*simWatch{}, time.Now()
		h.gw.checkSIMs(context.Background(), watched, now)
		h.gw.checkSIMs(context.Background(), watched, now.Add(5*time.Minute))
		if len(h.tg.sent) != 1 || !strings.Contains(h.tg.sent[0], want) {
			t.Errorf("%q: sent %q", problem, h.tg.sent)
		}

		// Whoever asks for a call learns the same.
		h.tg.sent = nil
		h.gw.outgoing(context.Background(), dial{user: user, route: h.gw.cfg.Routes[0], number: "+6591234567"})
		if len(h.tg.sent) != 1 || !strings.Contains(h.tg.sent[0], want) {
			t.Errorf("%q: replied %q", problem, h.tg.sent)
		}
	}
}

func TestEveryRecipientHearsOfItOnce(t *testing.T) {
	// One of two recipients cannot be reached at first, neither when the SIM goes nor when it comes back.
	h := newHarness(t)
	h.gw.cfg.Routes = h.gw.cfg.Routes[1:]
	h.gw.State(simbox.State{})
	watched, now := map[string]*simWatch{}, time.Now()
	for minute, unreachable := range []string{"", "", "", "", "", "42", "", "", "42", "", ""} {
		if minute == 8 {
			h.gw.State(simbox.State{SIMs: []simbox.SIM{{ICCID: iccidB, Online: true}}})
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
	h.gw.chat = bot
	h.gw.State(simbox.State{})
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
	h.gw.State(simbox.State{})
	h.gw.watchEvery, h.gw.simLost = 5*time.Millisecond, 20*time.Millisecond
	h.run()
	h.waitFor("notices", func() bool { return len(h.tg.records()) == 3 }) // One SIM has one recipient, the other two.
}

func TestSIMNoticesAreTriedAgain(t *testing.T) {
	h := newHarness(t)
	h.gw.cfg.Routes = h.gw.cfg.Routes[:1]
	h.gw.State(simbox.State{Problem: simbox.ProblemModems})
	watched, now := map[string]*simWatch{}, time.Now()

	// Neither the loss nor the return gets through at first.
	h.tg.unreachable = "700000001"
	h.gw.checkSIMs(context.Background(), watched, now)
	h.gw.checkSIMs(context.Background(), watched, now.Add(5*time.Minute))
	h.tg.unreachable = ""
	h.gw.checkSIMs(context.Background(), watched, now.Add(6*time.Minute))
	h.gw.State(simbox.State{SIMs: []simbox.SIM{{ICCID: iccidA, Online: true}}})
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
