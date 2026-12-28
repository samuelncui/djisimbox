package local

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/samuelncui/djisimbox/internal/modem"
	"github.com/samuelncui/djisimbox/internal/simbox"
	"github.com/samuelncui/djisimbox/internal/voice"
)

const (
	iccid     = "8900000000000005678"
	modemPath = dbus.ObjectPath("/Modem/0")
	callPath  = dbus.ObjectPath("/Call/1")
	sysfs     = "/sys/devices/usb1/1-1"
)

// fakeModems has one modem and one call, whose state the test decides.
type fakeModems struct {
	mu      sync.Mutex
	devices []modem.Device
	err     error
	// handle is that of Run, and ended makes Run return.
	handle func(context.Context, modem.Message) error
	ended  chan error
	state  int32
	// stateErr fails every look at the call, and dialErr every Dial.
	stateErr, dialErr, acceptErr error
	// accepting is how long Accept takes.
	accepting time.Duration
	done      []string
	// deleteErrs are the errors of the next deletions.
	deleteErrs []error
	report     func(modem.DeliveryReport)
	sendErr    error
}

func (m *fakeModems) Run(ctx context.Context, handle func(context.Context, modem.Message) error) error {
	m.mu.Lock()
	m.handle = handle
	m.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil
	case err := <-m.ended:
		return err
	}
}

func (m *fakeModems) Devices(context.Context) ([]modem.Device, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.devices), m.err
}

func (m *fakeModems) note(what string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.done = append(m.done, what)
}

func (m *fakeModems) noted() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.done)
}

func (m *fakeModems) set(state int32, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state, m.stateErr = state, err
}

func (m *fakeModems) Delete(_ context.Context, message modem.Message) error {
	m.note("delete " + message.SourceKey)
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.deleteErrs) > 0 {
		err := m.deleteErrs[0]
		m.deleteErrs = m.deleteErrs[1:]
		return err
	}
	return nil
}

func (m *fakeModems) Dial(_ context.Context, device dbus.ObjectPath, number string) (dbus.ObjectPath, error) {
	m.note("dial " + string(device) + " " + number)
	return callPath, m.dialErr
}

func (m *fakeModems) Accept(context.Context, dbus.ObjectPath) error {
	m.note("accept")
	time.Sleep(m.accepting)
	return m.acceptErr
}

func (m *fakeModems) Hangup(context.Context, dbus.ObjectPath) error {
	m.note("hangup")
	m.set(modem.CallTerminated, nil)
	return nil
}

func (m *fakeModems) SendDTMF(_ context.Context, _ dbus.ObjectPath, digits string) error {
	m.note("tones " + digits)
	return nil
}

func (m *fakeModems) CallState(context.Context, dbus.ObjectPath) (int32, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state, m.stateErr
}

func (m *fakeModems) DeleteCall(context.Context, dbus.ObjectPath, dbus.ObjectPath) error {
	m.note("remove")
	return nil
}

func (m *fakeModems) SendSMS(_ context.Context, device dbus.ObjectPath, number, text string, report func(modem.DeliveryReport)) error {
	m.note("sms " + string(device) + " " + number + " " + text)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.report = report
	return m.sendErr
}

// fakeAudio is a sound card.
type fakeAudio struct {
	mu                           sync.Mutex
	prepareErr, pairErr, openErr error
	prepared, opened             int
	// closing, when set, holds up the end of every line, and preparing that of Prepare.
	closing, preparing chan struct{}
	lines              []*fakeLine
}

func (a *fakeAudio) Prepare(context.Context, string) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.prepared++
	if a.preparing != nil {
		a.mu.Unlock()
		<-a.preparing
		a.mu.Lock()
	}
	return false, a.prepareErr
}

func (a *fakeAudio) Pair(context.Context, string) (voice.Path, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return voice.Path{Transport: 2, Card: 3}, a.pairErr
}

func (a *fakeAudio) Open(context.Context, voice.Path) (Line, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.opened++
	l := &fakeLine{audio: a, closed: make(chan struct{})}
	a.lines = append(a.lines, l)
	return l, a.openErr
}

func (a *fakeAudio) count() (prepared, opened int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.prepared, a.opened
}

type fakeLine struct {
	audio  *fakeAudio
	once   sync.Once
	closed chan struct{}
}

func (l *fakeLine) Read([]int16) error  { <-l.closed; return io.EOF }
func (l *fakeLine) Write([]int16) error { return nil }
func (l *fakeLine) Close() error {
	l.once.Do(func() {
		close(l.closed)
		if l.audio.closing != nil {
			<-l.audio.closing
		}
	})
	return nil
}

// watcher keeps what it is told.
type watcher struct {
	live    simbox.Live
	mu      sync.Mutex
	notices []simbox.Notice
	refuse  bool
}

func (w *watcher) State(s simbox.State) { w.live.Set(s) }

func (w *watcher) Notice(_ context.Context, n simbox.Notice) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.refuse {
		return errors.New("no room")
	}
	w.notices = append(w.notices, n)
	return nil
}

func (w *watcher) got() []simbox.Notice {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.notices)
}

type harness struct {
	t      *testing.T
	modems *fakeModems
	audio  *fakeAudio
	// cards take the place of audio when they are set, and noSound leaves both out.
	cards   Audio
	noSound bool
	// look is how often the modems are listed.
	look  time.Duration
	w     *watcher
	box   *Box
	logs  *logs
	ended chan error
}

// logs is a log that can be read while it is written.
type logs struct {
	mu   sync.Mutex
	text strings.Builder
}

func (l *logs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *logs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

func start(t *testing.T, change ...func(*harness)) *harness {
	h := &harness{t: t, look: 5 * time.Millisecond, w: &watcher{}, audio: &fakeAudio{}, logs: &logs{}, ended: make(chan error, 1),
		modems: &fakeModems{ended: make(chan error, 1), state: modem.CallRingingIn,
			devices: []modem.Device{{Path: modemPath, Sysfs: sysfs, SIMID: iccid, OwnNumber: "+6581234567", State: 8, Voice: true}}}}
	for _, c := range change {
		c(h)
	}
	times := Times{Look: h.look, Prepare: 10 * time.Millisecond, Poll: 2 * time.Millisecond, Answer: 60 * time.Millisecond,
		Silent: 60 * time.Millisecond, Keep: 100 * time.Millisecond}
	if h.cards == nil && !h.noSound {
		h.cards = h.audio
	}
	h.box = New(h.modems, h.cards, times, slog.New(slog.NewTextHandler(h.logs, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	go func() { h.ended <- h.box.Run(ctx, h.w) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-h.ended:
		case <-time.After(5 * time.Second):
			t.Error("the box does not stop")
		}
	})
	h.waitFor("the first state", func() bool { _, known := h.w.live.State(); return known })
	h.waitFor("the messages", func() bool { h.modems.mu.Lock(); defer h.modems.mu.Unlock(); return h.modems.handle != nil })
	return h
}

func (h *harness) waitFor(what string, true func() bool) {
	h.t.Helper()
	for deadline := time.Now().Add(3 * time.Second); !true(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			h.t.Fatalf("never: %s\n%s", what, h.logs)
		}
	}
}

func (h *harness) reaches(id string, phases ...simbox.Phase) simbox.Call {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := h.w.live.Wait(ctx, id, phases...)
	if err != nil {
		h.t.Fatalf("call %+v never got to %v\n%s", c, phases, h.logs)
	}
	return c
}

// comes hands over a message as the modem client does.
func (h *harness) comes(m modem.Message) error {
	h.modems.mu.Lock()
	handle := h.modems.handle
	h.modems.mu.Unlock()
	m.SIMID, m.Modem = iccid, modemPath
	return handle(context.Background(), m)
}

func (h *harness) rings() string {
	if err := h.comes(modem.Message{Kind: modem.IncomingCall, SourceKey: "call-1", Sender: "+6591234567", Path: callPath}); err != nil {
		h.t.Fatal(err)
	}
	h.reaches("call-1", simbox.Ringing)
	return "call-1"
}

func (h *harness) times(what string) int {
	return len(slices.DeleteFunc(h.modems.noted(), func(s string) bool { return s != what }))
}

func TestTheStateTellsOfTheSIMs(t *testing.T) {
	h := start(t)
	want := simbox.SIM{ICCID: iccid, Number: "+6581234567", Online: true, Calls: true}
	if sim, _ := h.w.live.SIM(iccid); sim != want {
		t.Errorf("SIM %+v", sim)
	}

	// It follows the modems: off the network, gone, not readable, and back.
	set := func(devices []modem.Device, err error) {
		h.modems.mu.Lock()
		defer h.modems.mu.Unlock()
		h.modems.devices, h.modems.err = devices, err
	}
	devices, _ := h.modems.Devices(context.Background())
	searching := slices.Clone(devices)
	searching[0].State = 7
	set(searching, nil)
	h.waitFor("offline", func() bool { sim, found := h.w.live.SIM(iccid); return found && !sim.Online })
	set(nil, nil)
	h.waitFor("gone", func() bool { _, found := h.w.live.SIM(iccid); return !found })
	set(nil, errors.New("no answer"))
	h.waitFor("the problem", func() bool { s, _ := h.w.live.State(); return s.Problem == simbox.ProblemModems })
	set(devices, nil)
	h.waitFor("back", func() bool {
		s, _ := h.w.live.State()
		sim, _ := h.w.live.SIM(iccid)
		return s.Problem == "" && sim == want
	})
}

func TestCallsNeedASoundCard(t *testing.T) {
	for name, change := range map[string]func(*harness){
		"no card":     func(h *harness) { h.audio.pairErr = errors.New("no sound card") },
		"no runtime":  func(h *harness) { h.audio.prepareErr = voice.ErrNoRuntime },
		"not a phone": func(h *harness) { h.modems.devices[0].Voice = false },
	} {
		h := start(t, change)
		if sim, found := h.w.live.SIM(iccid); !found || sim.Calls {
			t.Errorf("%s: SIM %+v", name, sim)
		}
		if name != "no card" {
			continue
		}

		// Nobody is called or answered without one.
		call := simbox.Call{ID: "out-1", ICCID: iccid, Number: "+6591234567"}
		if err := h.box.Dial(context.Background(), call); !errors.Is(err, simbox.ErrNoSound) {
			t.Errorf("dial: %v", err)
		}
		if err := h.box.Answer(context.Background(), h.rings()); !errors.Is(err, simbox.ErrNoSound) {
			t.Errorf("answer: %v", err)
		}
		if done := h.modems.noted(); len(done) != 0 {
			t.Errorf("done %q", done)
		}
	}
}

func TestRuntimeProblemsAreReportedOnce(t *testing.T) {
	h := start(t, func(h *harness) { h.audio.prepareErr = errors.New("modem kernel is not the one the runtime is for") })
	h.waitFor("more checks", func() bool { n, _ := h.audio.count(); return n > 3 })
	if n := strings.Count(h.logs.String(), "voice runtime not loaded"); n != 1 {
		t.Errorf("reported %d times:\n%s", n, h.logs)
	}
	h = start(t, func(h *harness) { h.audio.prepareErr = voice.ErrNoADB })
	h.waitFor("more checks", func() bool { n, _ := h.audio.count(); return n > 3 })
	if strings.Contains(h.logs.String(), "voice runtime") {
		t.Errorf("a modem without ADB was reported:\n%s", h.logs)
	}
}

func TestAnIncomingCall(t *testing.T) {
	// It is told as a call and as a notice.
	h := start(t)
	id := h.rings()
	want := simbox.Call{ID: id, ICCID: iccid, Direction: simbox.In, Number: "+6591234567", State: simbox.Ringing}
	if c := h.w.live.Call(id); c != want {
		t.Errorf("call %+v", c)
	}
	h.waitFor("the notice", func() bool { return len(h.w.got()) == 1 })
	if n := h.w.got()[0]; n.ID != id || n.Kind != simbox.KindCall || n.Sender != "+6591234567" {
		t.Errorf("notice %+v", n)
	}
	if _, err := h.box.Sound(id); !errors.Is(err, simbox.ErrNoCall) {
		t.Errorf("sound of a ringing call: %v", err)
	}

	// Meanwhile the modem's sound card is left alone.
	time.Sleep(20 * time.Millisecond)
	before, _ := h.audio.count()
	time.Sleep(40 * time.Millisecond)
	if after, _ := h.audio.count(); after != before {
		t.Errorf("checked %d times during a call", after-before)
	}

	// Once it is answered and connected, it has sound and takes tones.
	if err := h.box.Answer(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	h.modems.set(modem.CallActive, nil)
	h.reaches(id, simbox.Active)
	sound, err := h.box.Sound(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.box.Tones(context.Background(), id, "1#"); err != nil || h.times("tones 1#") != 1 {
		t.Errorf("tones: %v, done %q", err, h.modems.noted())
	}

	// When the far end hangs up, the sound ends and the call goes off the modem's list; after a while it is forgotten.
	h.modems.set(modem.CallTerminated, nil)
	if c := h.reaches(id, simbox.Ended); c.Failure != "" {
		t.Errorf("failure %q", c.Failure)
	}
	if err := sound.Read(make([]int16, 160)); err == nil {
		t.Error("sound after the end")
	}
	h.waitFor("the call to be removed", func() bool { return h.times("remove") == 1 })
	h.waitFor("the call to be forgotten", func() bool { s, _ := h.w.live.State(); return len(s.Calls) == 0 })
	if err := h.box.HangUp(context.Background(), id); err != nil {
		t.Errorf("hang up a call that is over: %v", err)
	}
	h.waitFor("the sound card to be looked after again", func() bool { n, _ := h.audio.count(); return n > before })
}

func TestACallThatRingsWhileTheServiceStarts(t *testing.T) {
	// Loading the voice runtime takes long, and the call has come before that. It can be answered at once.
	h := start(t, func(h *harness) { h.audio.preparing = make(chan struct{}) })
	defer close(h.audio.preparing)
	id := h.rings()
	if sim, _ := h.w.live.SIM(iccid); !sim.Calls {
		t.Errorf("SIM %+v", sim)
	}
	if err := h.box.Answer(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	h.modems.set(modem.CallActive, nil)
	h.reaches(id, simbox.Active)
}

func TestAnsweringNeedsNoNewLook(t *testing.T) {
	// Another modem makes trouble just when the user has picked up. What was found before is still good.
	h := start(t, func(h *harness) { h.look = time.Hour })
	id := h.rings()
	h.modems.mu.Lock()
	h.modems.err = errors.New("no answer")
	h.modems.mu.Unlock()
	h.audio.mu.Lock()
	h.audio.pairErr = errors.New("adb is busy")
	h.audio.mu.Unlock()
	if err := h.box.Answer(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	h.modems.set(modem.CallActive, nil)
	h.reaches(id, simbox.Active)
}

func TestAModemThatIsSlowToAnswer(t *testing.T) {
	// It takes longer for the answer itself than a call may take to connect after it.
	h := start(t, func(h *harness) { h.modems.accepting = 150 * time.Millisecond })
	id := h.rings()
	answered := make(chan error, 1)
	go func() { answered <- h.box.Answer(context.Background(), id) }()
	h.reaches(id, simbox.Connecting)
	if err := h.box.Answer(context.Background(), id); !errors.Is(err, simbox.ErrNoCall) {
		t.Errorf("answered twice: %v", err)
	}
	if err := <-answered; err != nil {
		t.Fatal(err)
	}
	h.modems.set(modem.CallActive, nil)
	h.reaches(id, simbox.Active)

	// One that refuses leaves nobody on the line.
	h = start(t, func(h *harness) { h.modems.acceptErr = errors.New("refused") })
	id = h.rings()
	if err := h.box.Answer(context.Background(), id); err == nil {
		t.Error("no error")
	}
	if c := h.reaches(id, simbox.Ended); !strings.Contains(c.Failure, "refused") {
		t.Errorf("call %+v", c)
	}
	h.waitFor("the call to be hung up", func() bool { return h.times("hangup") == 1 })
}

func TestWithoutCallsNobodyLooksForSoundCards(t *testing.T) {
	h := start(t, func(h *harness) { h.noSound = true })
	id := h.rings()
	h.waitFor("the notice", func() bool { return len(h.w.got()) == 1 })
	if sim, _ := h.w.live.SIM(iccid); sim.Calls || !sim.Online {
		t.Errorf("SIM %+v", sim)
	}
	if err := h.box.Answer(context.Background(), id); !errors.Is(err, simbox.ErrNoSound) {
		t.Errorf("error %v", err)
	}
	if strings.Contains(h.logs.String(), "WARN") {
		t.Errorf("logs:\n%s", h.logs)
	}

	// Where nobody can know that, a missing adb is no reason to complain either.
	h = start(t, func(h *harness) { h.audio.prepareErr = &exec.Error{Name: "adb", Err: exec.ErrNotFound} })
	h.waitFor("the check", func() bool { sim, _ := h.w.live.SIM(iccid); return !sim.Calls })
	if strings.Contains(h.logs.String(), "WARN") {
		t.Errorf("logs:\n%s", h.logs)
	}
}

func TestAnOutgoingCall(t *testing.T) {
	h := start(t, func(h *harness) { h.modems.state = modem.CallRingingOut })
	call := simbox.Call{ID: "out-1", ICCID: iccid, Number: "+6591234567"}
	if err := h.box.Dial(context.Background(), call); err != nil {
		t.Fatal(err)
	}
	if c := h.reaches("out-1", simbox.Dialing); c.Direction != simbox.Out || c.Number != "+6591234567" {
		t.Errorf("call %+v", c)
	}
	if err := h.box.Dial(context.Background(), call); err == nil {
		t.Error("placed twice under the same ID")
	}
	h.modems.set(modem.CallActive, nil)
	h.reaches("out-1", simbox.Active)

	// Hanging up waits until everything is tidied up.
	if err := h.box.HangUp(context.Background(), "out-1"); err != nil {
		t.Fatal(err)
	}
	if h.times("dial /Modem/0 +6591234567") != 1 || h.times("hangup") != 1 || h.times("remove") != 1 {
		t.Errorf("done %q", h.modems.noted())
	}
	select {
	case <-h.audio.lines[0].closed:
	default:
		t.Error("the line is open")
	}

	// What cannot be done is told.
	call.ID, call.ICCID = "out-2", "89000000000000000009"
	if err := h.box.Dial(context.Background(), call); !errors.Is(err, simbox.ErrNoSIM) {
		t.Errorf("error %v", err)
	}
	h.modems.dialErr = errors.New("no network")
	call.ID, call.ICCID = "out-3", iccid
	if err := h.box.Dial(context.Background(), call); err == nil {
		t.Error("no error")
	}
	if c := h.reaches("out-3", simbox.Ended); c.Failure == "" {
		t.Errorf("call %+v", c)
	}
}

func TestCallsThatFail(t *testing.T) {
	for name, test := range map[string]struct {
		before func(*harness)
		answer bool
		after  func(*harness)
		want   string
	}{
		"never connects":  {func(*harness) {}, true, func(*harness) {}, "not connected"},
		"no sound":        {func(h *harness) { h.audio.openErr = errors.New("no route") }, true, func(h *harness) { h.modems.set(modem.CallActive, nil) }, "no route"},
		"modem is gone":   {func(*harness) {}, false, func(h *harness) { h.modems.set(0, errors.New("no answer")) }, "does not answer"},
		"caller hangs up": {func(*harness) {}, false, func(h *harness) { h.modems.set(modem.CallTerminated, nil) }, ""},
		"a moment's doubt": {func(*harness) {}, false, func(h *harness) {
			h.modems.set(0, errors.New("busy"))
			time.Sleep(10 * time.Millisecond)
			h.modems.set(modem.CallTerminated, nil)
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			h := start(t, test.before)
			id := h.rings()
			if test.answer {
				if err := h.box.Answer(context.Background(), id); err != nil {
					t.Fatal(err)
				}
			}
			test.after(h)
			if c := h.reaches(id, simbox.Ended); !strings.Contains(c.Failure, test.want) || (test.want == "") != (c.Failure == "") {
				t.Errorf("failure %q", c.Failure)
			}
			h.waitFor("the call to be hung up", func() bool { return h.times("hangup") == 1 && h.times("remove") == 1 })
			if err := h.box.Answer(context.Background(), id); !errors.Is(err, simbox.ErrNoCall) {
				t.Errorf("answered a call that is over: %v", err)
			}
		})
	}
}

func TestTheNextCallWaitsForTheSoundCard(t *testing.T) {
	// Turning off the sound of a call takes long. The far end is hung up meanwhile.
	h := start(t, func(h *harness) { h.audio.closing = make(chan struct{}); h.modems.state = modem.CallActive })
	if err := h.box.Dial(context.Background(), simbox.Call{ID: "a", ICCID: iccid, Number: "+1"}); err != nil {
		t.Fatal(err)
	}
	h.reaches("a", simbox.Active)
	short, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := h.box.HangUp(short, "a"); !errors.Is(err, context.DeadlineExceeded) || h.times("hangup") != 1 {
		t.Errorf("error %v, done %q", err, h.modems.noted())
	}

	// The next one gets no sound before that is done, or the end of the first would stop it.
	h.modems.set(modem.CallActive, nil)
	if err := h.box.Dial(context.Background(), simbox.Call{ID: "b", ICCID: iccid, Number: "+2"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if _, opened := h.audio.count(); opened != 1 || h.w.live.Call("b").State != simbox.Dialing {
		t.Errorf("opened %d times, call %+v", opened, h.w.live.Call("b"))
	}
	close(h.audio.closing)
	h.reaches("b", simbox.Active)
}

// silentRoute is an adb whose route session never becomes active and runs until told to stop,
// or until the test's directory is gone.
const silentRoute = `#!/bin/sh
dir=$(dirname "$0")
touch "$dir/started"
while [ -e "$dir/started" ] && [ ! -e "$dir/stop" ]; do sleep 0.02; done
`

// cardAudio opens the line the way the service does.
type cardAudio struct {
	*fakeAudio
	cards SoundCards
}

func (a cardAudio) Open(ctx context.Context, path voice.Path) (Line, error) {
	return a.cards.Open(ctx, path)
}

func TestHangingUpStopsAStartingRoute(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "adb"), []byte(silentRoute), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// The first thing the cleanup does is ask the modem to stop the route, here only once the far end is hung up.
	cleaned := make(chan struct{}, 1)
	h := start(t, func(h *harness) {
		h.modems.state = modem.CallActive
		h.cards = cardAudio{h.audio, SoundCards{ADB: func(context.Context, ...string) ([]byte, error) {
			for h.times("hangup") == 0 {
				time.Sleep(time.Millisecond)
			}
			cleaned <- struct{}{}
			return nil, os.WriteFile(filepath.Join(dir, "stop"), nil, 0o600)
		}}}
	})
	if err := h.box.Dial(context.Background(), simbox.Call{ID: "a", ICCID: iccid, Number: "+1"}); err != nil {
		t.Fatal(err)
	}
	h.waitFor("the route to start", func() bool { _, err := os.Stat(filepath.Join(dir, "started")); return err == nil })
	if err := h.box.HangUp(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-cleaned:
	case <-time.After(3 * time.Second):
		t.Fatal("the route was not stopped")
	}
	if h.times("hangup") != 1 || h.w.live.Call("a").State != simbox.Ended {
		t.Errorf("done %q, call %+v", h.modems.noted(), h.w.live.Call("a"))
	}
}

func TestOriginalsAreDeletedOnceReleased(t *testing.T) {
	// The modem client hands an SMS over at every look, as long as it is on the modem.
	h := start(t)
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	sms := modem.Message{Kind: modem.SMS, SourceKey: "sms-1", OwnNumber: "+6581234567", Sender: "10086", Text: "hi", Timestamp: at}
	for range 3 {
		if err := h.comes(sms); err != nil {
			t.Fatal(err)
		}
	}
	h.waitFor("the notice", func() bool { return len(h.w.got()) > 0 })
	time.Sleep(20 * time.Millisecond)
	want := simbox.Notice{ID: "sms-1", Kind: simbox.KindSMS, ICCID: iccid, OwnNumber: "+6581234567", Sender: "10086", Text: "hi", Time: at}
	if got := h.w.got(); len(got) != 1 || got[0] != want || h.times("delete sms-1") != 0 {
		t.Fatalf("notices %+v, done %q", got, h.modems.noted())
	}

	// A deletion that fails is tried again when the SMS comes up again, without a second notice.
	h.modems.mu.Lock()
	h.modems.deleteErrs = []error{errors.New("busy")}
	h.modems.mu.Unlock()
	h.box.Release("sms-1")
	h.waitFor("a deletion", func() bool { return h.times("delete sms-1") == 1 })
	if err := h.comes(sms); err != nil {
		t.Fatal(err)
	}
	h.waitFor("another deletion", func() bool { return h.times("delete sms-1") == 2 })
	time.Sleep(10 * time.Millisecond)
	if n := len(h.w.got()); n != 1 || h.box.releases.Has("sms-1") || h.box.inbox.Has("sms-1") || len(h.box.originals) != 0 {
		t.Errorf("%d notices; something of the SMS is left", n)
	}

	// The modem client had read it just before it was deleted, and hands it over only now.
	if err := h.comes(sms); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	if n := len(h.w.got()); n != 1 || h.times("delete sms-1") != 2 {
		t.Errorf("%d notices, done %q", n, h.modems.noted())
	}

	// One that was released before the program was started again is deleted when it comes up.
	h.box.Release("sms-2")
	sms.SourceKey = "sms-2"
	if err := h.comes(sms); err != nil {
		t.Fatal(err)
	}
	if n := len(h.w.got()); n != 1 || h.times("delete sms-2") != 1 {
		t.Errorf("%d notices, done %q", n, h.modems.noted())
	}
}

func TestReportsOfSentSMS(t *testing.T) {
	h := start(t)
	sms := simbox.SMS{ID: "s1", ICCID: iccid, Number: "+6590000000", Text: "hello"}
	if err := h.box.Send(context.Background(), sms); err != nil || h.times("sms /Modem/0 +6590000000 hello") != 1 {
		t.Fatalf("error %v, done %q", err, h.modems.noted())
	}
	h.modems.report(modem.DeliveryReport{Outcome: modem.DeliveryRetrying, After: time.Minute})
	h.modems.report(modem.DeliveryReport{Outcome: modem.Delivered, After: time.Hour})
	h.waitFor("both reports", func() bool { return len(h.w.got()) == 2 })
	got := h.w.got()
	if got[0].Report != (simbox.Report{SMS: "s1", Outcome: simbox.Retrying, After: time.Minute}) ||
		got[1].Report != (simbox.Report{SMS: "s1", Outcome: simbox.Delivered, After: time.Hour}) || got[1].Kind != simbox.KindReport {
		t.Errorf("reports %+v", got)
	}

	// Nothing on the modem belongs to them.
	h.box.Release(got[0].ID)
	h.box.Release(got[1].ID)
	time.Sleep(10 * time.Millisecond)
	if h.box.inbox.Has(got[0].ID) || h.box.releases.Has(got[0].ID) || slices.ContainsFunc(h.modems.noted(), func(s string) bool { return strings.HasPrefix(s, "delete") }) {
		t.Errorf("done %q", h.modems.noted())
	}

	// Why an SMS was not sent makes a difference. The modem of a SIM is looked for anew only when it is not known.
	h.modems.sendErr = modem.ErrOutcomeUnknown
	if err := h.box.Send(context.Background(), sms); !errors.Is(err, simbox.ErrOutcomeUnknown) {
		t.Errorf("error %v", err)
	}
	sms.ICCID = "89000000000000000009"
	if err := h.box.Send(context.Background(), sms); !errors.Is(err, simbox.ErrNoSIM) {
		t.Errorf("error %v", err)
	}
	h.modems.mu.Lock()
	h.modems.err = errors.New("no answer")
	h.modems.mu.Unlock()
	if err := h.box.Send(context.Background(), sms); !errors.Is(err, simbox.ErrModems) {
		t.Errorf("error %v", err)
	}
}

func TestARefusedNoticeIsLogged(t *testing.T) {
	h := start(t)
	h.w.mu.Lock()
	h.w.refuse = true
	h.w.mu.Unlock()
	if err := h.comes(modem.Message{Kind: modem.SMS, SourceKey: "sms-1", Text: "private"}); err != nil {
		t.Fatal(err)
	}
	h.waitFor("the log", func() bool { return strings.Contains(h.logs.String(), "no room") })
	if strings.Contains(h.logs.String(), "private") {
		t.Errorf("logs:\n%s", h.logs)
	}
}

func TestTheBoxEndsWithItsModems(t *testing.T) {
	h := start(t)
	h.rings()
	h.modems.ended <- modem.ErrSourcesChanged
	select {
	case err := <-h.ended:
		if !errors.Is(err, modem.ErrSourcesChanged) {
			t.Errorf("error %v", err)
		}
		h.ended <- nil
	case <-time.After(3 * time.Second):
		t.Fatal("still running")
	}

	// A call can still be hung up, which whoever stops the box does.
	if err := h.box.HangUp(context.Background(), "call-1"); err != nil || h.times("hangup") != 1 {
		t.Errorf("error %v, done %q", err, h.modems.noted())
	}
}
