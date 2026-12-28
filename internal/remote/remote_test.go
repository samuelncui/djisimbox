package remote

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/samuelncui/djisimbox/internal/gateway"
	"github.com/samuelncui/djisimbox/internal/link"
	"github.com/samuelncui/djisimbox/internal/modem"
	"github.com/samuelncui/djisimbox/internal/voice"
)

const (
	modemPath = dbus.ObjectPath("/org/freedesktop/ModemManager1/Modem/0")
	callPath  = dbus.ObjectPath("/org/freedesktop/ModemManager1/Call/1")
)

// fakeModems offers its messages whenever it is woken, until they are deleted, like modem.Client.
type fakeModems struct {
	mu       sync.Mutex
	messages []modem.Message
	deleted  []string
	log      []string
	state    int32
	smsErr   error
	report   func(modem.DeliveryReport)
	wake     chan struct{}
	changed  chan struct{}
}

func newModems(messages ...modem.Message) *fakeModems {
	return &fakeModems{messages: messages, state: modem.CallRingingIn, wake: make(chan struct{}, 1), changed: make(chan struct{})}
}

func (m *fakeModems) Run(ctx context.Context, handle func(context.Context, modem.Message) error) error {
	for {
		m.mu.Lock()
		messages := append([]modem.Message(nil), m.messages...)
		m.mu.Unlock()
		for _, message := range messages {
			if err := handle(ctx, message); err != nil {
				m.note("deferred " + message.SourceKey)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-m.changed:
			return modem.ErrSourcesChanged
		case <-m.wake:
		}
	}
}

func (m *fakeModems) Wake() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func (m *fakeModems) note(what string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.log = append(m.log, what)
}

func (m *fakeModems) noted(what string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return strings.Contains(strings.Join(m.log, "\n"), what)
}

func (m *fakeModems) Delete(_ context.Context, message modem.Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deleted = append(m.deleted, message.SourceKey)
	for i, kept := range m.messages {
		if kept.SourceKey == message.SourceKey {
			m.messages = append(m.messages[:i:i], m.messages[i+1:]...)
			break
		}
	}
	return nil
}

func (m *fakeModems) Devices(context.Context) ([]modem.Device, error) {
	return []modem.Device{{Path: modemPath, Model: "test", State: 8, Voice: true, Sysfs: "/sys/1", SIMID: "8900000000000000001", OwnNumber: "+6581234567"}}, nil
}
func (m *fakeModems) Dial(_ context.Context, device dbus.ObjectPath, number string) (dbus.ObjectPath, error) {
	m.note("dial " + string(device) + " " + number)
	return callPath, nil
}
func (m *fakeModems) Accept(_ context.Context, call dbus.ObjectPath) error {
	m.note("accept " + string(call))
	return nil
}
func (m *fakeModems) Hangup(_ context.Context, call dbus.ObjectPath) error {
	m.note("hangup " + string(call))
	return nil
}
func (m *fakeModems) SendDTMF(_ context.Context, _ dbus.ObjectPath, digits string) error {
	m.note("tones " + digits)
	return nil
}
func (m *fakeModems) CallState(context.Context, dbus.ObjectPath) (int32, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state, nil
}
func (m *fakeModems) DeleteCall(context.Context, dbus.ObjectPath, dbus.ObjectPath) error {
	m.note("delete-call")
	return nil
}
func (m *fakeModems) SendSMS(_ context.Context, _ dbus.ObjectPath, number, text string, report func(modem.DeliveryReport)) error {
	m.note("sms " + number + " " + text)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.report = report
	return m.smsErr
}

// fakeAudio opens a line that plays a tone and measures what it is given.
type fakeAudio struct {
	line    *fakeLine
	openErr error
	// cleanup holds up a failed Open after it called end.
	cleanup chan struct{}
}

func (a *fakeAudio) Prepare(context.Context, string) (bool, error) { return false, voice.ErrNoRuntime }
func (a *fakeAudio) Pair(_ context.Context, sysfs string) (voice.Path, error) {
	if sysfs != "/sys/1" {
		return voice.Path{}, voice.ErrNoADB
	}
	return voice.Path{Transport: 2, Card: 3}, nil
}
func (a *fakeAudio) Open(_ context.Context, path voice.Path, end func()) (gateway.Line, error) {
	if a.openErr != nil {
		end()
		<-a.cleanup
		return nil, a.openErr
	}
	if path.Card != 3 {
		return nil, errors.New("wrong card")
	}
	return a.line, nil
}

type fakeLine struct {
	closed chan struct{}
	once   sync.Once
	frames int
	peak   atomic.Int64
	broken atomic.Bool
}

func (l *fakeLine) Read(frame []int16) error {
	select {
	case <-l.closed:
		return io.EOF
	case <-time.After(20 * time.Millisecond):
	}
	if l.broken.Load() {
		return errors.New("unplugged")
	}
	for i := range frame {
		frame[i] = int16(8000 * math.Sin(2*math.Pi*400*float64(l.frames*len(frame)+i)/voice.SampleRate))
	}
	l.frames++
	return nil
}
func (l *fakeLine) Write(pcm []int16) error {
	for _, s := range pcm {
		l.peak.Store(max(l.peak.Load(), int64(s)))
	}
	return nil
}
func (l *fakeLine) Close() error { l.once.Do(func() { close(l.closed) }); return nil }

type setup struct {
	t      *testing.T
	key    link.Key
	modems *fakeModems
	audio  *fakeAudio
	server atomic.Pointer[Server]
	web    *httptest.Server
	stop   context.CancelFunc
	ended  chan error
	// cut refuses connections.
	cut atomic.Bool
}

func start(t *testing.T, messages ...modem.Message) *setup {
	s := &setup{t: t, key: link.NewKey(), modems: newModems(messages...),
		audio: &fakeAudio{line: &fakeLine{closed: make(chan struct{})}, cleanup: make(chan struct{})}, ended: make(chan error, 1)}
	s.server.Store(NewServer(s.key, quiet()))
	s.web = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.cut.Load() {
			http.Error(w, "", http.StatusBadGateway)
			return
		}
		s.server.Load().ServeHTTP(w, r)
	}))
	t.Cleanup(s.web.Close)
	s.modemSide()
	return s
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// modemSide runs the modem side until the test ends or stop is called.
func (s *setup) modemSide() {
	ctx, cancel := context.WithCancel(context.Background())
	s.stop = cancel
	side := NewModemSide(s.key, s.modems, s.audio, quiet())
	go func() { s.ended <- side.Run(ctx, []string{"ws://" + strings.TrimPrefix(s.web.URL, "http://")}, 2) }()
	s.t.Cleanup(cancel)
}

func (s *setup) waitFor(what string, true func() bool) {
	s.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !true(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			s.t.Fatal("never: " + what)
		}
	}
}

func (s *setup) up() {
	s.t.Helper()
	s.waitFor("a connection", func() bool { _, err := s.server.Load().Devices(context.Background()); return err == nil })
}

func TestTheServerSeesTheModems(t *testing.T) {
	s := start(t)
	server, ctx := s.server.Load(), context.Background()
	if _, err := server.Devices(ctx); err != nil && !errors.Is(err, link.ErrDown) {
		t.Errorf("before a connection: %v", err)
	}
	s.up()
	devices, err := server.Devices(ctx)
	if err != nil || len(devices) != 1 {
		t.Fatalf("devices %v, %v", devices, err)
	}
	if d := devices[0]; d.Path != modemPath || d.SIMID != "8900000000000000001" || d.OwnNumber != "+6581234567" || d.Sysfs != "/sys/1" || !d.Voice || !d.Registered() {
		t.Errorf("device %+v", d)
	}

	// Every control reaches the modem it is for.
	call, err := server.Dial(ctx, modemPath, "+6591234567")
	if err = errors.Join(err, server.Accept(ctx, callPath), server.SendDTMF(ctx, callPath, "12#"), server.Hangup(ctx, callPath),
		server.DeleteCall(ctx, modemPath, callPath)); err != nil || call != callPath {
		t.Errorf("call %q, %v", call, err)
	}
	for _, want := range []string{"dial " + string(modemPath) + " +6591234567", "accept " + string(callPath), "tones 12#", "hangup " + string(callPath), "delete-call"} {
		if !s.modems.noted(want) {
			t.Errorf("the modem did not get %q", want)
		}
	}
	if state, err := server.CallState(ctx, callPath); err != nil || state != modem.CallRingingIn {
		t.Errorf("state %d, %v", state, err)
	}

	// The errors that the gateway tells apart arrive as such.
	if _, err := server.Prepare(ctx, "/sys/1"); !errors.Is(err, voice.ErrNoRuntime) {
		t.Errorf("error %v", err)
	}
	if _, err := server.Pair(ctx, "/sys/2"); !errors.Is(err, voice.ErrNoADB) {
		t.Errorf("error %v", err)
	}
	if path, err := server.Pair(ctx, "/sys/1"); err != nil || path != (voice.Path{Transport: 2, Card: 3}) {
		t.Errorf("path %+v, %v", path, err)
	}
}

func TestSMSBothWays(t *testing.T) {
	at := time.Date(2026, 12, 1, 8, 0, 0, 0, time.FixedZone("", 8*3600))
	s := start(t, modem.Message{Kind: modem.SMS, SourceKey: "one", SIMID: "8900000000000000001", Sender: "+6591234567", Text: "你好\n", Timestamp: at, Modem: modemPath},
		modem.Message{Kind: modem.MMS, SourceKey: "two", MMS: modem.MMSNotice{Subject: "photo", Size: 5}})
	server, ctx := s.server.Load(), context.Background()

	// A message that is not confirmed at first comes again, and is deleted once it is.
	var mu sync.Mutex
	seen := map[string][]modem.Message{}
	running, stop := context.WithCancel(ctx)
	ended := make(chan error, 1)
	go func() {
		ended <- server.Run(running, func(ctx context.Context, m modem.Message) error {
			mu.Lock()
			seen[m.SourceKey] = append(seen[m.SourceKey], m)
			count := len(seen[m.SourceKey])
			mu.Unlock()
			if count == 1 {
				return errors.New("queue full")
			}
			return server.Delete(ctx, m)
		})
	}()
	s.waitFor("the first offer", func() bool { mu.Lock(); defer mu.Unlock(); return len(seen["one"]) > 0 && len(seen["two"]) > 0 })
	server.Wake()
	s.waitFor("both deleted", func() bool { s.modems.mu.Lock(); defer s.modems.mu.Unlock(); return len(s.modems.deleted) == 2 })
	mu.Lock()
	if m := seen["one"][0]; m.Text != "你好\n" || m.Sender != "+6591234567" || !m.Timestamp.Equal(at) || m.Modem != modemPath || m.Kind != modem.SMS {
		t.Errorf("message %+v", m)
	}
	if m := seen["two"][0]; m.Kind != modem.MMS || m.MMS.Subject != "photo" || m.MMS.Size != 5 {
		t.Errorf("message %+v", m)
	}
	mu.Unlock()

	// The report about an SMS finds the one who sent it.
	reports := make(chan modem.DeliveryReport, 3)
	if err := server.SendSMS(ctx, modemPath, "+6590000000", "hi", func(r modem.DeliveryReport) { reports <- r }); err != nil || !s.modems.noted("sms +6590000000 hi") {
		t.Errorf("error %v", err)
	}
	s.modems.report(modem.DeliveryReport{Outcome: modem.DeliveryRetrying})
	if r := <-reports; r.Outcome != modem.DeliveryRetrying {
		t.Errorf("report %+v", r)
	}
	s.modems.report(modem.DeliveryReport{Outcome: modem.Delivered, After: 3 * time.Second})
	if r := <-reports; r.Outcome != modem.Delivered || r.After != 3*time.Second {
		t.Errorf("report %+v", r)
	}

	// Whether it was refused or nobody knows makes a difference to the user.
	s.modems.mu.Lock()
	s.modems.smsErr = modem.ErrOutcomeUnknown
	s.modems.mu.Unlock()
	if err := server.SendSMS(ctx, modemPath, "1", "x", nil); !errors.Is(err, modem.ErrOutcomeUnknown) {
		t.Errorf("error %v", err)
	}
	s.modems.mu.Lock()
	s.modems.smsErr = errors.New("refused")
	s.modems.mu.Unlock()
	if err := server.SendSMS(ctx, modemPath, "1", "x", nil); err == nil || errors.Is(err, modem.ErrOutcomeUnknown) {
		t.Errorf("error %v", err)
	}
	stop()
	if err := <-ended; err != nil {
		t.Error(err)
	}
}

func TestSoundBothWays(t *testing.T) {
	s := start(t)
	s.up()
	server := s.server.Load()
	line, err := server.Open(context.Background(), voice.Path{Card: 3}, func() { t.Error("ended") })
	if err != nil {
		t.Fatal(err)
	}

	// Read keeps the pace of a sound card, and each side hears the other.
	begun, peak := time.Now(), 0
	frame := make([]int16, voice.FrameSamples)
	for i := range 50 {
		for j := range frame {
			frame[j] = int16(9000 * math.Sin(2*math.Pi*300*float64(i*len(frame)+j)/voice.SampleRate))
		}
		if err := line.Write(frame); err != nil {
			t.Fatal(err)
		}
		if err := line.Read(frame); err != nil {
			t.Fatal(err)
		}
		peak = max(peak, int(frame[80]), int(frame[100]))
	}
	if took := time.Since(begun); took < 900*time.Millisecond || took > 1300*time.Millisecond {
		t.Errorf("50 frames took %v", took)
	}
	s.waitFor("sound at the card", func() bool { return s.audio.line.peak.Load() > 5000 })
	if peak < 4000 {
		t.Errorf("peak %d at the server", peak)
	}

	// Closing frees whoever still reads, and the card.
	reading := make(chan error, 1)
	go func() {
		for {
			if err := line.Read(make([]int16, voice.FrameSamples)); err != nil {
				reading <- err
				return
			}
		}
	}()
	if err := line.Close(); err != nil {
		t.Error(err)
	}
	if err := <-reading; !errors.Is(err, io.EOF) {
		t.Errorf("error %v", err)
	}
	select {
	case <-s.audio.line.closed:
	default:
		t.Error("the card is still open")
	}
}

func TestASoundCardThatFails(t *testing.T) {
	// Right away: the caller learns it before the cleanup is over, and the next one waits for that.
	s := start(t)
	s.up()
	server := s.server.Load()
	s.audio.openErr = errors.New("no route")
	ended := make(chan struct{})
	if _, err := server.Open(context.Background(), voice.Path{Card: 3}, func() { close(ended) }); err == nil {
		t.Fatal("opened")
	}
	<-ended
	next := make(chan error, 1)
	go func() {
		line, err := server.Open(context.Background(), voice.Path{Card: 3}, func() {})
		if err == nil {
			err = line.Close()
		}
		next <- err
	}()
	select {
	case <-next:
		t.Fatal("opened during the cleanup")
	case <-time.After(100 * time.Millisecond):
	}
	s.audio.openErr = nil
	close(s.audio.cleanup)
	if err := <-next; err != nil {
		t.Error(err)
	}

	// Later on: the reader at the server learns it.
	s.audio.line = &fakeLine{closed: make(chan struct{})}
	line, err := server.Open(context.Background(), voice.Path{Card: 3}, func() {})
	if err != nil {
		t.Fatal(err)
	}
	s.audio.line.broken.Store(true)
	frame := make([]int16, voice.FrameSamples)
	begun := time.Now()
	for err == nil {
		err = line.Read(frame)
	}
	if !strings.Contains(err.Error(), "sound card") || time.Since(begun) > 2*time.Second {
		t.Errorf("error %v after %v", err, time.Since(begun))
	}
	if err := line.Close(); err != nil {
		t.Error(err)
	}
}

func TestWithoutAServerTheModemSideEndsTheCall(t *testing.T) {
	s := start(t)
	s.up()
	server := s.server.Load()
	if err := server.Accept(context.Background(), callPath); err != nil {
		t.Fatal(err)
	}
	line, err := server.Open(context.Background(), voice.Path{Card: 3}, func() {})
	if err != nil {
		t.Fatal(err)
	}
	s.cut.Store(true)
	s.web.CloseClientConnections()
	server.link.CloseConnections()
	begun := time.Now()
	s.waitFor("the call ended", func() bool { return s.modems.noted("hangup " + string(callPath)) })
	if took := time.Since(begun); took < 3*time.Second || took > 9*time.Second {
		t.Errorf("ended after %v", took)
	}
	select {
	case <-s.audio.line.closed:
	case <-time.After(time.Second):
		t.Error("the card is still open")
	}

	// The server ends its part as well.
	for err == nil {
		err = line.Read(make([]int16, voice.FrameSamples))
	}
}

func TestTheNoticeOfACallWaitsForTheServer(t *testing.T) {
	// The server is away when it rings. The modem side counts the notice as taken, or it would be gone with the call.
	s := &setup{t: t, key: link.NewKey(), modems: newModems(modem.Message{Kind: modem.IncomingCall, SourceKey: "ring", Sender: "+6591234567", Path: callPath},
		modem.Message{Kind: modem.SMS, SourceKey: "text"}), audio: &fakeAudio{}, ended: make(chan error, 1)}
	s.server.Store(NewServer(s.key, quiet()))
	s.cut.Store(true)
	s.web = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.cut.Load() {
			http.Error(w, "", http.StatusBadGateway)
			return
		}
		s.server.Load().ServeHTTP(w, r)
	}))
	t.Cleanup(s.web.Close)
	s.modemSide()
	s.waitFor("the SMS deferred", func() bool { return s.modems.noted("deferred text") })
	if s.modems.noted("deferred ring") {
		t.Error("the notice of the call would be lost")
	}

	// Both come as soon as it is back.
	got := make(chan string, 4)
	go s.server.Load().Run(context.Background(), func(ctx context.Context, m modem.Message) error {
		got <- m.SourceKey
		return s.server.Load().Delete(ctx, m)
	})
	s.cut.Store(false)
	if first, second := <-got, <-got; first+second != "ringtext" {
		t.Errorf("got %q and %q", first, second)
	}
}

func TestEitherEndStartsAgain(t *testing.T) {
	s := start(t)
	s.up()
	server := s.server.Load()
	ended := make(chan error, 1)
	go func() {
		ended <- server.Run(context.Background(), func(context.Context, modem.Message) error { return nil })
	}()

	// The server was started again: the modem side ends the call it had and goes on with the new one.
	if err := server.Accept(context.Background(), callPath); err != nil {
		t.Fatal(err)
	}
	fresh := NewServer(s.key, quiet())
	s.server.Store(fresh)
	server.link.CloseConnections()
	s.waitFor("the call ended", func() bool { return s.modems.noted("hangup " + string(callPath)) })
	s.up()
	select {
	case err := <-ended:
		t.Errorf("the old server ended: %v", err)
	default:
	}
	go func() {
		ended <- fresh.Run(context.Background(), func(context.Context, modem.Message) error { return nil })
	}()

	// The modem side was started again: the server starts from the beginning as well.
	close(s.modems.changed)
	if err := <-s.ended; !errors.Is(err, modem.ErrSourcesChanged) {
		t.Errorf("the modem side ended with %v", err)
	}
	s.modems = newModems()
	s.modemSide()
	if err := <-ended; !errors.Is(err, modem.ErrSourcesChanged) {
		t.Errorf("the server ended with %v", err)
	}
}
