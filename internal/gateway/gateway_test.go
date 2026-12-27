package gateway

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/tphakala/go-opus/opus"

	"github.com/samuelncui/djisimbox/internal/config"
	"github.com/samuelncui/djisimbox/internal/modem"
	"github.com/samuelncui/djisimbox/internal/telegram"
	"github.com/samuelncui/djisimbox/internal/tgcalls"
	"github.com/samuelncui/djisimbox/internal/voice"
)

const (
	modemPath = dbus.ObjectPath("/org/freedesktop/ModemManager1/Modem/0")
	callPath  = dbus.ObjectPath("/org/freedesktop/ModemManager1/Call/1")
	user      = int64(700000001)
	iccidA    = "8900000000000005678"
	iccidB    = "8900000000000009999"
	modemB    = dbus.ObjectPath("/org/freedesktop/ModemManager1/Modem/1")
)

type fakeModem struct {
	mu       sync.Mutex
	state    int32
	accepts  int
	hangups  int
	deletes  int
	acceptTo int32 // state after Accept
	dialTo   int32 // state after Dial
	dialed   []string
	tones    []string
	sms      []string
	// sendSMS, when set, decides how a send ends.
	sendSMS func(context.Context) error
	// report tells the sender of the last SMS about its delivery.
	report func(modem.DeliveryReport)
}

func (m *fakeModem) Devices(ctx context.Context) ([]modem.Device, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return []modem.Device{
		{Path: modemPath, Sysfs: "/sys/devices/usb1/1-1", SIMID: iccidA, OwnNumber: "+6581234567"},
		{Path: modemB, Sysfs: "/sys/devices/usb4/4-1", SIMID: iccidB},
	}, nil
}

func (m *fakeModem) Dial(_ context.Context, device dbus.ObjectPath, number string) (dbus.ObjectPath, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dialed = append(m.dialed, string(device)+" "+number)
	m.state = m.dialTo
	return callPath, nil
}

func (m *fakeModem) SendDTMF(_ context.Context, call dbus.ObjectPath, digits string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tones = append(m.tones, string(call)+" "+digits)
	return nil
}

func (m *fakeModem) SendSMS(ctx context.Context, device dbus.ObjectPath, number, text string,
	report func(modem.DeliveryReport)) error {
	m.mu.Lock()
	m.sms = append(m.sms, string(device)+" "+number+" "+text)
	send := m.sendSMS
	m.report = report
	m.mu.Unlock()
	if send != nil {
		return send(ctx)
	}
	return nil
}

func (m *fakeModem) Accept(context.Context, dbus.ObjectPath) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.accepts++
	m.state = m.acceptTo
	return nil
}

func (m *fakeModem) Hangup(context.Context, dbus.ObjectPath) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hangups++
	m.state = modem.CallTerminated
	return nil
}

func (m *fakeModem) CallState(context.Context, dbus.ObjectPath) (int32, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state, nil
}

func (m *fakeModem) DeleteCall(context.Context, dbus.ObjectPath, dbus.ObjectPath) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deletes++
	return nil
}

func (m *fakeModem) set(state int32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state = state
}

func (m *fakeModem) counts() (accepts, hangups int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.accepts, m.hangups
}

// fakeTelegram is both the phone-call account, which answers with a peer, declines
// or rings until canceled, and the bot, which keeps what it is asked to show.
type fakeTelegram struct {
	mu      sync.Mutex
	answer  *fakePeer
	decline bool
	rang    chan time.Time
	ends    int
	// ringErr fails every Telegram call; unreachable is a chat the bot cannot send to.
	ringErr     error
	unreachable string
	// uneditable refuses changes to messages.
	uneditable bool
	// to is the chat of each message in sent.
	to []string
	// sent and keyboards are the messages other than the in-call keypad, which goes to keypads.
	sent      []string
	keyboards []telegram.Keyboard
	keypads   []string
	cleared   []int64
	prompts   []string
	answers   []string
}

func (t *fakeTelegram) Ring(ctx context.Context, _ int64, wait time.Duration) (Peer, error) {
	t.rang <- time.Now()
	switch {
	case t.ringErr != nil:
		return nil, t.ringErr
	case t.answer != nil:
		return t.answer, nil
	case t.decline:
		return nil, &tgcalls.DiscardedError{Reason: tgcalls.DiscardBusy, Known: true}
	}
	ctx, stop := context.WithTimeout(ctx, wait)
	defer stop()
	<-ctx.Done()
	return nil, ctx.Err()
}

func (t *fakeTelegram) EndCall(context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ends++
	return nil
}

func (t *fakeTelegram) Send(_ context.Context, chat string, text string, keyboard telegram.Keyboard) (int64, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if n := len(keyboard); n > 0 && keyboard[n-1][0].Data == telegram.ActionHangup {
		t.keypads = append(t.keypads, text)
		return int64(100 + len(t.keypads)), nil
	}
	if chat == t.unreachable {
		return 0, errors.New("chat not reachable")
	}
	t.sent, t.keyboards, t.to = append(t.sent, text), append(t.keyboards, keyboard), append(t.to, chat)
	return int64(len(t.sent)), nil
}

func (t *fakeTelegram) Prompt(_ context.Context, _ string, text string) (int64, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.prompts = append(t.prompts, text)
	return 50, nil
}

func (t *fakeTelegram) Edit(_ context.Context, _ string, id int64, text string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.uneditable || id < 1 || id > int64(len(t.sent)) {
		return errors.New("message can't be edited")
	}
	t.sent[id-1] = text
	return nil
}

func (t *fakeTelegram) ClearKeyboard(_ context.Context, _ string, id int64) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.cleared = append(t.cleared, id)
	return nil
}

func (t *fakeTelegram) Answer(_ context.Context, _ string, text string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.answers = append(t.answers, text)
	return nil
}

// shown returns copies of what the bot showed besides plain messages.
func (t *fakeTelegram) shown() (keypads, prompts, answers []string, cleared []int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.keypads...), append([]string(nil), t.prompts...),
		append([]string(nil), t.answers...), append([]int64(nil), t.cleared...)
}

func (t *fakeTelegram) records() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.sent...)
}

// fakePeer is a connected Telegram call: it sends a tone and keeps what it receives.
type fakePeer struct {
	mu       sync.Mutex
	got      [][]byte
	incoming chan []byte
	done     chan struct{}
}

func newFakePeer(t *testing.T) *fakePeer {
	p := &fakePeer{incoming: make(chan []byte, 100), done: make(chan struct{})}
	enc, err := opus.NewEncoder(opus.EncoderConfig{SampleRate: 48000, Channels: 1, Bitrate: 32000})
	if err != nil {
		t.Fatal(err)
	}
	frame := make([]int16, 960)
	packet := make([]byte, 1276)
	for i := range 50 {
		for j := range frame {
			frame[j] = int16(8000 * math.Sin(2*math.Pi*440*float64(i*960+j)/48000))
		}
		n, err := enc.Encode(frame, packet)
		if err != nil {
			t.Fatal(err)
		}
		p.incoming <- append([]byte(nil), packet[:n]...)
	}
	return p
}

func (p *fakePeer) Send(opus []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.got = append(p.got, append([]byte(nil), opus...))
	return nil
}

func (p *fakePeer) Receive() <-chan []byte { return p.incoming }
func (p *fakePeer) Done() <-chan struct{}  { return p.done }

func (p *fakePeer) Route() (string, time.Duration, bool) {
	return "host/host", 3 * time.Millisecond, true
}

func (p *fakePeer) sent() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.got)
}

type fakeAudio struct {
	pairErr    error
	line       *fakeLine
	prepareErr error
}

func (a *fakeAudio) Prepare(context.Context, string) (bool, error) { return false, a.prepareErr }

func (a *fakeAudio) Pair(context.Context, string) (voice.Path, error) {
	return voice.Path{Transport: 2, Card: 3}, a.pairErr
}

func (a *fakeAudio) Open(context.Context, voice.Path, func()) (Line, error) { return a.line, nil }

// fakeLine plays a tone at real-time pace and measures what it is given.
type fakeLine struct {
	mu      sync.Mutex
	closed  chan struct{}
	once    sync.Once
	samples int
	peak    int
}

func newFakeLine() *fakeLine { return &fakeLine{closed: make(chan struct{})} }

func (l *fakeLine) Read(frame []int16) error {
	select {
	case <-l.closed:
		return io.EOF
	case <-time.After(20 * time.Millisecond):
	}
	for i := range frame {
		frame[i] = int16(6000 * math.Sin(2*math.Pi*400*float64(i)/8000))
	}
	return nil
}

func (l *fakeLine) Write(pcm []int16) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.samples += len(pcm)
	for _, s := range pcm {
		l.peak = max(l.peak, int(s), -int(s))
	}
	return nil
}

func (l *fakeLine) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

type harness struct {
	logs  bytes.Buffer // written under slog's handler lock, read after the call
	t     *testing.T
	modem *fakeModem
	tg    *fakeTelegram
	audio *fakeAudio
	gw    *Gateway
	sent  func(int64) bool
}

func newHarness(t *testing.T) *harness {
	h := &harness{t: t, modem: &fakeModem{state: modem.CallRingingIn, acceptTo: modem.CallActive},
		tg: &fakeTelegram{rang: make(chan time.Time, 4)}, audio: &fakeAudio{line: newFakeLine()}}
	h.sent = func(int64) bool { return true }
	cfg := &config.Config{Language: config.LanguageEnglish, Routes: []config.Route{
		{ICCID: iccidA, Recipients: []string{"700000001"}},
		{ICCID: iccidB, Name: "work", Recipients: []string{"700000001", "42"}},
	}}
	h.gw = New(cfg, h.modem, h.tg, h.tg, h.audio, func(id int64) bool { return h.sent(id) },
		slog.New(slog.NewTextHandler(&h.logs, nil)))
	h.gw.poll, h.gw.ringTimeout, h.gw.noticeWait, h.gw.answerWait, h.gw.dialTimeout =
		5*time.Millisecond, 300*time.Millisecond, 200*time.Millisecond, 100*time.Millisecond, 300*time.Millisecond
	return h
}

// ring hands over an incoming SIM call and handles it on the test's goroutine.
func (h *harness) ring() {
	ring := Ring{User: user, Label: "SIM 5678", Notice: 1,
		Call: modem.Message{Kind: modem.IncomingCall, Modem: modemPath, Path: callPath, Sender: "+6591234567", SIMID: iccidA}}
	h.gw.Incoming(ring) // No call loop takes it here; the hand-over records the caller.
	h.gw.incoming(context.Background(), ring)
}

func (h *harness) record() string {
	h.t.Helper()
	records := h.tg.records()
	if len(records) != 1 {
		h.t.Fatalf("records = %q, want one", records)
	}
	return records[0]
}

func TestAnsweredCallBridgesAudioBothWays(t *testing.T) {
	h := newHarness(t)
	peer := newFakePeer(t)
	h.tg.answer = peer
	// The recipient hangs up after a while.
	go func() {
		time.Sleep(400 * time.Millisecond)
		close(peer.done)
	}()
	h.ring()

	if accepts, hangups := h.modem.counts(); accepts != 1 || hangups != 1 {
		t.Fatalf("accepts=%d hangups=%d", accepts, hangups)
	}
	if peer.sent() < 10 {
		t.Fatalf("only %d Opus packets reached Telegram", peer.sent())
	}
	h.audio.line.mu.Lock()
	samples, peak := h.audio.line.samples, h.audio.line.peak
	h.audio.line.mu.Unlock()
	// The 50 queued packets are a 1 s burst: playback keeps only its newest part and
	// plays it in real time, so the call's 400 ms carries the tone but not 1 s of audio.
	if samples < 1600 || samples > 6000 || peak < 2000 {
		t.Fatalf("SIM side got %d samples, peak %d", samples, peak)
	}
	if record := h.record(); !strings.Contains(record, "Answered, duration 0:00") || !strings.Contains(record, "+6591234567") {
		t.Fatalf("record: %q", record)
	}
	if h.tg.ends != 1 || h.modem.deletes != 1 {
		t.Fatalf("ends=%d deletes=%d", h.tg.ends, h.modem.deletes)
	}
	// The end-of-call line shows audio went both ways.
	logs := h.logs.String()
	for _, want := range []string{"msg=\"call ended\"", "telegram_packets=50", "telegram_bad_packets=0", "telegram_send_errors=0",
		"telegram_route=host/host", "telegram_rtt_ms=3"} {
		if !strings.Contains(logs, want) {
			t.Fatalf("logs lack %s:\n%s", want, logs)
		}
	}
	if strings.Contains(logs, "sim_rms=0 ") || strings.Contains(logs, "telegram_rms=0 ") || strings.Contains(logs, "level=WARN") {
		t.Fatalf("a working call looked silent:\n%s", logs)
	}
	if strings.Contains(logs, "telegram_dropped_ms=0") {
		t.Fatalf("the queued burst was played in full:\n%s", logs)
	}
}

func TestPlayoutBoundsLatency(t *testing.T) {
	var q playout
	packet := make([]int16, 480) // 60 ms
	for i := range packet {
		packet[i] = int16(i + 1)
	}
	// Up to playoutMax queues without loss.
	for range 4 {
		if dropped := q.push(packet); dropped != 0 {
			t.Fatalf("dropped %d samples within the bound", dropped)
		}
	}
	// One more packet goes past it: the oldest audio goes, down to playoutTrim.
	if dropped := q.push(packet); dropped != 5*480-playoutTrim || len(q.queue) != playoutTrim {
		t.Fatalf("dropped %d, queued %d", dropped, len(q.queue))
	}
	// The newest audio is kept, in order.
	frame := make([]int16, voice.FrameSamples)
	q.pop(frame)
	if frame[0] != packet[0] || frame[len(frame)-1] != packet[len(frame)-1] {
		t.Fatalf("frame starts %d, ends %d", frame[0], frame[len(frame)-1])
	}
	// Running dry pads with silence.
	q.queue = q.queue[:10]
	q.pop(frame)
	if frame[9] == 0 || frame[10] != 0 || frame[len(frame)-1] != 0 || len(q.queue) != 0 {
		t.Fatalf("frame %v, queued %d", frame[8:12], len(q.queue))
	}
}

func TestReportWarnsAboutSilence(t *testing.T) {
	h := newHarness(t)
	speech := audioStats{simFrames: 250, simSamples: 40000, simSquares: 40000 * 1000 * 1000,
		tgPackets: 250, tgSamples: 40000, tgSquares: 40000 * 1000 * 1000}
	h.gw.report(modemPath, "SIM call ended", 5*time.Second, speech)
	if strings.Contains(h.logs.String(), "level=WARN") {
		t.Fatalf("speech reported as silence:\n%s", h.logs.String())
	}

	h.logs.Reset()
	silent := speech
	silent.simSquares, silent.tgPackets = 0, 0
	h.gw.report(modemPath, "SIM call ended", 5*time.Second, silent)
	for _, want := range []string{"no audio from the SIM call", "no audio from the Telegram call"} {
		if !strings.Contains(h.logs.String(), want) {
			t.Fatalf("logs lack %q:\n%s", want, h.logs.String())
		}
	}

	// A call too short to judge is not called silent.
	h.logs.Reset()
	h.gw.report(modemPath, "SIM call ended", time.Second, silent)
	if strings.Contains(h.logs.String(), "level=WARN") {
		t.Fatalf("a one-second call was judged:\n%s", h.logs.String())
	}
}

func TestSIMSideHangsUpDuringCall(t *testing.T) {
	h := newHarness(t)
	h.tg.answer = newFakePeer(t)
	go func() {
		time.Sleep(150 * time.Millisecond)
		h.modem.set(modem.CallTerminated)
	}()
	h.ring()
	if h.tg.ends != 1 {
		t.Fatalf("Telegram call not ended: %d", h.tg.ends)
	}
	if record := h.record(); !strings.Contains(record, "Answered") {
		t.Fatalf("record: %q", record)
	}
}

func TestCallerHangsUpWhileRinging(t *testing.T) {
	h := newHarness(t)
	go func() {
		<-h.tg.rang
		time.Sleep(30 * time.Millisecond)
		h.modem.set(modem.CallTerminated)
	}()
	start := time.Now()
	h.ring()
	if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
		t.Fatalf("Telegram ringing was not withdrawn promptly: %v", elapsed)
	}
	if accepts, _ := h.modem.counts(); accepts != 0 {
		t.Fatal("answered a call the caller had left")
	}
	if record := h.record(); !strings.Contains(record, "Missed") {
		t.Fatalf("record: %q", record)
	}
}

func TestDeclineEndsTheSIMCall(t *testing.T) {
	h := newHarness(t)
	h.tg.decline = true
	h.ring()
	if accepts, hangups := h.modem.counts(); accepts != 0 || hangups != 1 {
		t.Fatalf("accepts=%d hangups=%d", accepts, hangups)
	}
	if record := h.record(); !strings.Contains(record, "Declined") {
		t.Fatalf("record: %q", record)
	}
}

func TestUnansweredCallKeepsRinging(t *testing.T) {
	h := newHarness(t)
	h.ring()
	// The SIM call is left to the caller; only the Telegram call times out.
	if accepts, hangups := h.modem.counts(); accepts != 0 || hangups != 0 {
		t.Fatalf("accepts=%d hangups=%d", accepts, hangups)
	}
	if record := h.record(); !strings.Contains(record, "Missed") {
		t.Fatalf("record: %q", record)
	}
}

func TestNoticeComesFirst(t *testing.T) {
	h := newHarness(t)
	h.tg.decline = true
	ready := time.Now().Add(80 * time.Millisecond)
	h.sent = func(int64) bool { return time.Now().After(ready) }
	h.ring()
	if rang := <-h.tg.rang; rang.Before(ready) {
		t.Fatal("rang before the notice was delivered")
	}

	// A notice that never arrives delays the call by at most noticeWait.
	h = newHarness(t)
	h.tg.decline = true
	h.sent = func(int64) bool { return false }
	start := time.Now()
	h.ring()
	if rang := <-h.tg.rang; rang.Sub(start) > h.gw.noticeWait+100*time.Millisecond {
		t.Fatalf("waited %v for the notice", rang.Sub(start))
	}
}

func TestUnpairedModemLeavesTheTextNotice(t *testing.T) {
	h := newHarness(t)
	h.audio.pairErr = errors.New("no sound card")
	h.ring()
	select {
	case <-h.tg.rang:
		t.Fatal("rang without call audio")
	default:
	}
	if records := h.tg.records(); len(records) != 0 {
		t.Fatalf("records = %q", records)
	}
}

func TestOneCallAtATime(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.gw.Run(ctx) }()
	ring := Ring{User: user, Call: modem.Message{Modem: modemPath, Path: callPath}}

	// The first call rings (unanswered); a second one meanwhile is not taken.
	deadline := time.Now().Add(time.Second)
	for {
		h.gw.Incoming(ring)
		select {
		case <-h.tg.rang:
		case <-time.After(10 * time.Millisecond):
			if time.Now().After(deadline) {
				t.Fatal("first call never rang")
			}
			continue
		}
		break
	}
	h.gw.Incoming(ring)
	select {
	case <-h.tg.rang:
		t.Fatal("a second call rang during the first")
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRuntimeProblemsAreReportedOnce(t *testing.T) {
	var logs strings.Builder
	h := newHarness(t)
	h.gw.log = slog.New(slog.NewTextHandler(&logs, nil))
	h.audio.prepareErr = errors.New("modem kernel \"4.14.0\" is not 3.18.44")
	for range 3 {
		h.gw.prepare(context.Background())
	}
	// Two modems, each reported once.
	if n := strings.Count(logs.String(), "voice runtime not loaded"); n != 2 {
		t.Fatalf("reported %d times:\n%s", n, logs.String())
	}
	logs.Reset()
	h.audio.prepareErr = voice.ErrNoADB
	h.gw.prepare(context.Background())
	if logs.Len() != 0 {
		t.Fatalf("a modem without ADB was reported: %s", logs.String())
	}
}
