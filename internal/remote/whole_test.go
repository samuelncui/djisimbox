package remote

import (
	"context"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/samuelncui/djisimbox/internal/link"
	"github.com/samuelncui/djisimbox/internal/local"
	"github.com/samuelncui/djisimbox/internal/modem"
	"github.com/samuelncui/djisimbox/internal/simbox"
	"github.com/samuelncui/djisimbox/internal/voice"
)

// oneModem is a modem with one SIM, one call and one SMS.
type oneModem struct {
	local.Modems
	mu     sync.Mutex
	handle func(context.Context, modem.Message) error
	state  int32
	done   []string
}

func (m *oneModem) Run(ctx context.Context, handle func(context.Context, modem.Message) error) error {
	m.mu.Lock()
	m.handle = handle
	m.mu.Unlock()
	<-ctx.Done()
	return nil
}

func (m *oneModem) Devices(context.Context) ([]modem.Device, error) {
	return []modem.Device{{Path: "/Modem/0", Sysfs: "/sys/1", SIMID: iccid, State: 8, Voice: true}}, nil
}

// do notes what was asked for, and moves the call to a state.
func (m *oneModem) do(what string, state int32) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.done, m.state = append(m.done, what), state
	return nil
}

func (m *oneModem) did(what string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Contains(m.done, what)
}

func (m *oneModem) CallState(context.Context, dbus.ObjectPath) (int32, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state, nil
}
func (m *oneModem) Accept(context.Context, dbus.ObjectPath) error {
	return m.do("accept", modem.CallActive)
}
func (m *oneModem) Hangup(context.Context, dbus.ObjectPath) error {
	return m.do("hangup", modem.CallTerminated)
}
func (m *oneModem) DeleteCall(context.Context, dbus.ObjectPath, dbus.ObjectPath) error {
	return m.do("remove", modem.CallTerminated)
}
func (m *oneModem) Delete(_ context.Context, message modem.Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.done = append(m.done, "delete "+message.SourceKey)
	return nil
}

func (m *oneModem) comes(t *testing.T, message modem.Message) {
	t.Helper()
	message.SIMID, message.Modem = iccid, "/Modem/0"
	m.mu.Lock()
	handle := m.handle
	m.mu.Unlock()
	if err := handle(context.Background(), message); err != nil {
		t.Fatal(err)
	}
}

// oneCard is the sound card of that modem.
type oneCard struct{ *fakeCard }

func (c oneCard) Close() error                                         { c.close(); return nil }
func (c oneCard) Prepare(context.Context, string) (bool, error)        { return false, nil }
func (c oneCard) Pair(context.Context, string) (voice.Path, error)     { return voice.Path{Card: 3}, nil }
func (c oneCard) Open(context.Context, voice.Path) (local.Line, error) { return c, nil }

func TestARealBoxBehindTheLink(t *testing.T) {
	// The two halves as they run on two machines, but for the modem.
	modems, card := &oneModem{state: modem.CallRingingIn}, oneCard{&fakeCard{closed: make(chan struct{})}}
	key, w := link.NewKey(), &watcher{}
	server := NewServer(key, quiet())
	web := httptest.NewServer(server)
	defer web.Close()
	side := NewModemSide(key, local.New(modems, card, local.DefaultTimes, quiet()), quiet())
	ctx, cancel := context.WithCancel(context.Background())
	var both sync.WaitGroup
	both.Go(func() { _ = server.Run(ctx, w) })
	both.Go(func() { _ = side.Run(ctx, []string{"ws://" + strings.TrimPrefix(web.URL, "http://")}, 2) })
	defer both.Wait()
	defer cancel()
	s := &setup{t: t}
	s.waitFor("the SIM", func() bool { sim, _ := w.live.SIM(iccid); return sim.Online && sim.Calls })

	// A call rings, is answered from here, and has sound both ways.
	modems.comes(t, modem.Message{Kind: modem.IncomingCall, SourceKey: "call-1", Sender: "+6591234567", Path: "/Call/1"})
	s.waitFor("the ringing", func() bool { return w.live.Call("call-1").State == simbox.Ringing })
	if err := server.Answer(ctx, "call-1"); err != nil {
		t.Fatal(err)
	}
	s.waitFor("the call", func() bool { return w.live.Call("call-1").State == simbox.Active })
	sound, err := server.Sound("call-1")
	if err != nil {
		t.Fatal(err)
	}
	frame, peak := make([]int16, voice.FrameSamples), int16(0)
	for range 25 {
		if err := errors.Join(sound.Write(slices.Repeat([]int16{6000, 6000, -6000, -6000}, voice.FrameSamples/4)), sound.Read(frame)); err != nil {
			t.Fatal(err)
		}
		peak = max(peak, slices.Max(frame))
	}
	if peak < 4000 || card.peak.Load() < 3000 {
		t.Errorf("peak %d here, %d there", peak, card.peak.Load())
	}

	// Hanging up here ends it there, and nothing of it is left.
	if err := server.HangUp(ctx, "call-1"); err != nil || !modems.did("hangup") || !modems.did("remove") {
		t.Errorf("error %v, or something was not done", err)
	}
	s.waitFor("the end", func() bool { return w.live.Call("call-1").State == simbox.Ended })

	// An SMS stays on the modem until it was dealt with here.
	modems.comes(t, modem.Message{Kind: modem.SMS, SourceKey: "sms-1", Sender: "10086", Text: "hi"})
	s.waitFor("both notices", func() bool { return slices.Equal(w.ids(), []string{"call-1", "sms-1"}) })
	time.Sleep(20 * time.Millisecond)
	if modems.did("delete sms-1") {
		t.Error("deleted before it was released")
	}
	server.Release("sms-1")
	s.waitFor("the deletion", func() bool { return modems.did("delete sms-1") })
}
