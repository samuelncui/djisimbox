package gateway

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/djisimbox/internal/simbox"
	"github.com/samuelncui/djisimbox/internal/telegram"
	"github.com/samuelncui/djisimbox/internal/voice"
)

// stuckChat is a bot whose requests get no answer until released.
type stuckChat struct {
	*fakeTelegram
	release chan struct{}
}

func (c stuckChat) Send(ctx context.Context, chat, text string, keyboard telegram.Keyboard) (int64, error) {
	<-c.release
	return c.fakeTelegram.Send(ctx, chat, text, keyboard)
}

func (c stuckChat) ClearKeyboard(ctx context.Context, chat string, id int64) error {
	<-c.release
	return c.fakeTelegram.ClearKeyboard(ctx, chat, id)
}

// ended reports how often each side of the call was hung up.
func (h *harness) ended() (sim, tg int) {
	_, sim = h.box.counts()
	h.tg.mu.Lock()
	defer h.tg.mu.Unlock()
	return sim, h.tg.ends
}

func TestACallDoesNotWaitForTheBot(t *testing.T) {
	// The bot does not answer while the call is up.
	h := newHarness(t)
	peer := newFakePeer(t)
	h.tg.answer = peer
	chat := stuckChat{fakeTelegram: h.tg, release: make(chan struct{})}
	h.gw.chat = chat
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ring()
	}()

	// The conversation starts, and both sides are hung up when it ends.
	h.waitFor("audio on Telegram", func() bool { return peer.sent() > 0 })
	close(peer.done)
	h.waitFor("both calls ended", func() bool { sim, tg := h.ended(); return sim == 1 && tg == 1 })

	// Once the bot answers, the keypad that came late is taken away and the record sent.
	close(chat.release)
	<-done
	if keypads, _, _, cleared := h.tg.shown(); len(keypads) != 1 || len(cleared) != 1 || cleared[0] != 101 {
		t.Fatalf("keypads %q, cleared %v", keypads, cleared)
	}
	h.record()
	if sim, tg := h.ended(); sim != 1 || tg != 1 {
		t.Fatalf("hung up the SIM call %d times and Telegram %d times", sim, tg)
	}
}

func TestTelegramEndsWhileTheBoxTidiesUp(t *testing.T) {
	h := newHarness(t)
	peer := newFakePeer(t)
	h.tg.answer = peer
	h.box.hangingUp = make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ring()
	}()
	h.waitFor("audio on Telegram", func() bool { return peer.sent() > 0 })
	h.box.set(simbox.Ended)
	h.waitFor("both calls ended", func() bool { sim, tg := h.ended(); return sim == 1 && tg == 1 })
	close(h.box.hangingUp)
	<-done
}

func TestTheDurationLeavesOutTheCleanup(t *testing.T) {
	h := newHarness(t)
	peer := newFakePeer(t)
	close(peer.done)
	call := h.arrives(iccidA, "+6591234567").call
	hangUp := func() { time.Sleep(200 * time.Millisecond); h.box.set(simbox.Ended) }
	if _, duration, _ := h.gw.bridge(context.Background(), h.box.line, new(voice.Leveler), peer, call.ID, hangUp); duration >= 200*time.Millisecond {
		t.Fatalf("a call that ended at once lasted %v", duration)
	}
}

func TestBothSidesEndAtOnceWhenOnlyTheSoundFails(t *testing.T) {
	h := newHarness(t)
	peer := newFakePeer(t)
	h.tg.answer = peer
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ring()
	}()
	h.waitFor("audio on Telegram", func() bool { return peer.sent() > 0 })
	failed := time.Now()
	h.box.line.Close()
	h.waitFor("both calls ended", func() bool { sim, tg := h.ended(); return sim == 1 && tg == 1 })
	if took := time.Since(failed); took > 300*time.Millisecond {
		t.Errorf("both sides stayed connected for %v", took)
	}
	<-done
	if !strings.Contains(h.logs.String(), simAudio) {
		t.Errorf("the reason is not in the log:\n%s", h.logs.String())
	}
}

func TestACallThatFailsIsNotAMissedOne(t *testing.T) {
	// The far end answered, but its sound could not be had.
	h := newHarness(t)
	h.tg.answer = newFakePeer(t)
	h.box.dialTo = simbox.Dialing
	go func() {
		h.waitFor("dial", func() bool { d, _, _ := h.box.snapshot(); return len(d) == 1 })
		h.box.mu.Lock()
		h.box.call.Failure = "no sound"
		h.box.mu.Unlock()
		h.box.set(simbox.Ended)
	}()
	h.gw.handle(context.Background(), job{dial: &dial{user: user, route: h.gw.cfg.Routes[0], number: "+6591234567"}})
	if record := h.record(); !strings.Contains(record, "Could not connect") || !strings.Contains(h.logs.String(), "no sound") {
		t.Fatalf("record %q, logs:\n%s", record, h.logs.String())
	}
}

func TestAFailedDialEndsTheTelegramCall(t *testing.T) {
	h := newHarness(t)
	h.tg.answer = newFakePeer(t)
	h.box.dialErr = errors.New("no network")
	h.gw.handle(context.Background(),
		job{dial: &dial{user: user, route: h.gw.cfg.Routes[0], number: "+6591234567"}})
	if sim, tg := h.ended(); sim != 1 || tg != 1 { // Nobody can tell whether it was placed.
		t.Fatalf("hung up the SIM call %d times and Telegram %d times", sim, tg)
	}
	h.record()
}
