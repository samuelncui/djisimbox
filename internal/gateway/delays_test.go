package gateway

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/samuelncui/djisimbox/internal/modem"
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
	_, sim = h.modem.counts()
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

// slowLine takes until released to turn its routing off.
type slowLine struct {
	*fakeLine
	release chan struct{}
}

func (l slowLine) Close() error {
	err := l.fakeLine.Close()
	<-l.release
	return err
}

type slowAudio struct {
	*fakeAudio
	line slowLine
}

func (a slowAudio) Open(context.Context, voice.Path, func()) (Line, error) { return a.line, nil }

func TestBothCallsEndWhileTheRoutingTurnsOff(t *testing.T) {
	h := newHarness(t)
	peer := newFakePeer(t)
	h.tg.answer = peer
	line := slowLine{fakeLine: h.audio.line, release: make(chan struct{})}
	h.gw.audio = slowAudio{fakeAudio: h.audio, line: line}
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ring()
	}()

	h.waitFor("audio on Telegram", func() bool { return peer.sent() > 0 })
	h.modem.set(modem.CallTerminated)
	h.waitFor("both calls ended", func() bool { sim, tg := h.ended(); return sim == 1 && tg == 1 })
	close(line.release)
	<-done
}

// cardAudio opens the line the way the service does.
type cardAudio struct {
	*fakeAudio
	cards SoundCards
}

func (a cardAudio) Open(ctx context.Context, path voice.Path, end func()) (Line, error) {
	return a.cards.Open(ctx, path, end)
}

// silentRoute is an adb whose route session never becomes active and runs until told to stop,
// or until the test's directory is gone.
const silentRoute = `#!/bin/sh
dir=$(dirname "$0")
touch "$dir/started"
while [ -e "$dir/started" ] && [ ! -e "$dir/stop" ]; do sleep 0.02; done
`

func TestBothCallsEndBeforeAFailedRouteIsCleanedUp(t *testing.T) {
	number := "+6591234567"
	for name, j := range map[string]job{
		"incoming": {ring: &Ring{User: user, Call: modem.Message{Modem: modemPath, Path: callPath, Sender: number}}},
		"outgoing": {dial: &dial{user: user, number: number}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.tg.answer, h.modem.dialTo = newFakePeer(t), modem.CallActive
			if j.dial != nil {
				j.dial.route = h.gw.cfg.Routes[0]
			}
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "adb"), []byte(silentRoute), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

			// The first thing the cleanup does is ask the modem to stop the route.
			var cleanups, sim, tg int
			h.gw.audio = cardAudio{h.audio, SoundCards{ADB: func(context.Context, ...string) ([]byte, error) {
				cleanups++
				sim, tg = h.ended()
				return nil, os.WriteFile(filepath.Join(dir, "stop"), nil, 0o600)
			}}}
			done := make(chan struct{})
			go func() {
				defer close(done)
				h.gw.handle(context.Background(), j)
			}()

			// The user gives up while the route is starting.
			h.waitFor("the route to start", func() bool { _, err := os.Stat(filepath.Join(dir, "started")); return err == nil })
			if !h.gw.hangUp(user) {
				t.Fatal("no call to hang up")
			}
			<-done
			if cleanups != 1 || sim != 1 || tg != 1 {
				t.Fatalf("%d cleanups; by then the SIM call was hung up %d times and Telegram %d times", cleanups, sim, tg)
			}
			if sim, tg := h.ended(); sim != 1 || tg != 1 {
				t.Fatalf("in the end, the SIM call was hung up %d times and Telegram %d times", sim, tg)
			}
		})
	}
}

func TestTheDurationLeavesOutTheCleanup(t *testing.T) {
	h := newHarness(t)
	peer := newFakePeer(t)
	close(peer.done)
	hangUp := func() { time.Sleep(200 * time.Millisecond) }
	if _, duration, _ := h.gw.bridge(context.Background(), h.audio.line, new(voice.Leveler), peer, callPath, hangUp); duration >= 200*time.Millisecond {
		t.Fatalf("a call that ended at once lasted %v", duration)
	}
}

// failingDial is a modem that cannot place calls.
type failingDial struct{ *fakeModem }

func (failingDial) Dial(context.Context, dbus.ObjectPath, string) (dbus.ObjectPath, error) {
	return "", errors.New("no network")
}

func TestAFailedDialEndsTheTelegramCall(t *testing.T) {
	h := newHarness(t)
	h.tg.answer = newFakePeer(t)
	h.gw.modem = failingDial{h.modem}
	h.gw.handle(context.Background(),
		job{dial: &dial{user: user, route: h.gw.cfg.Routes[0], number: "+6591234567"}})
	if sim, tg := h.ended(); sim != 0 || tg != 1 {
		t.Fatalf("hung up the SIM call %d times and Telegram %d times", sim, tg)
	}
	h.record()
}

// countingAudio counts the checks for the voice runtime.
type countingAudio struct {
	*fakeAudio
	checks *atomic.Int64
}

func (a countingAudio) Prepare(context.Context, string) (bool, error) {
	a.checks.Add(1)
	return false, nil
}

func TestTheRuntimeCheckPausesDuringACall(t *testing.T) {
	h := newHarness(t)
	audio := countingAudio{fakeAudio: h.audio, checks: new(atomic.Int64)}
	h.gw.audio, h.gw.prepareEvery = audio, 5*time.Millisecond
	setActive := func(s *session) {
		h.gw.mu.Lock()
		defer h.gw.mu.Unlock()
		h.gw.active = s
	}

	// No check starts while a call is in progress.
	setActive(&session{user: user})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.gw.keepPrepared(ctx)
	}()
	time.Sleep(50 * time.Millisecond)
	if n := audio.checks.Load(); n != 0 {
		t.Fatalf("checked %d times during a call", n)
	}

	// They go on after it.
	setActive(nil)
	h.waitFor("a check after the call", func() bool { return audio.checks.Load() > 0 })
	cancel()
	<-done
}
