package gateway

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tphakala/go-opus/opus"

	"github.com/samuelncui/djisimbox/internal/config"
	"github.com/samuelncui/djisimbox/internal/jitter"
	"github.com/samuelncui/djisimbox/internal/simbox"
	"github.com/samuelncui/djisimbox/internal/telegram"
	"github.com/samuelncui/djisimbox/internal/tgcalls"
)

const (
	user   = int64(700000001)
	iccidA = "8900000000000005678"
	iccidB = "8900000000000009999"
)

// fakeBox is a box with two SIMs and at most one call, whose phases the test decides.
type fakeBox struct {
	gw *Gateway

	mu   sync.Mutex
	sims []simbox.SIM
	call simbox.Call
	line *fakeLine
	// answerTo and dialTo are the phases that a call has after Answer and Dial.
	answerTo, dialTo simbox.Phase
	answers, hangups int
	dialed           []string
	tones            []string
	sms              []string
	// send, when set, decides how a send ends, and lastSMS is the ID of the last one.
	send    func(context.Context) error
	lastSMS string
	// dialErr fails every Dial, and hangingUp, when set, holds up HangUp.
	dialErr   error
	hangingUp chan struct{}
}

func (b *fakeBox) Run(ctx context.Context, _ simbox.Watcher) error { <-ctx.Done(); return nil }
func (b *fakeBox) Release(string)                                  {}

func (b *fakeBox) Dial(_ context.Context, call simbox.Call) error {
	if b.dialErr != nil {
		return b.dialErr
	}
	b.mu.Lock()
	b.dialed = append(b.dialed, call.ICCID+" "+call.Number)
	b.call = call
	b.renew()
	phase := b.dialTo
	b.mu.Unlock()
	b.set(phase)
	return nil
}

func (b *fakeBox) Tones(_ context.Context, call, digits string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if call != b.call.ID {
		return simbox.ErrNoCall
	}
	b.tones = append(b.tones, digits)
	return nil
}

func (b *fakeBox) Send(ctx context.Context, sms simbox.SMS) error {
	b.mu.Lock()
	known := slices.ContainsFunc(b.sims, func(s simbox.SIM) bool { return s.ICCID == sms.ICCID })
	if known {
		b.sms = append(b.sms, sms.ICCID+" "+sms.Number+" "+sms.Text)
	}
	send := b.send
	b.lastSMS = sms.ID
	b.mu.Unlock()
	switch {
	case !known:
		return simbox.ErrNoSIM
	case send != nil:
		return send(ctx)
	}
	return nil
}

// report tells what became of the last SMS.
func (b *fakeBox) report(r simbox.Report) {
	b.mu.Lock()
	r.SMS = b.lastSMS
	b.mu.Unlock()
	b.gw.Report(r)
}

func (b *fakeBox) Answer(context.Context, string) error {
	b.mu.Lock()
	b.answers++
	phase := b.answerTo
	b.mu.Unlock()
	b.set(phase)
	return nil
}

func (b *fakeBox) HangUp(_ context.Context, call string) error {
	b.mu.Lock()
	b.hangups++
	known := call == b.call.ID
	b.mu.Unlock()
	if known {
		b.set(simbox.Ended)
	}
	if b.hangingUp != nil {
		<-b.hangingUp
	}
	return nil
}

func (b *fakeBox) Sound(string) (simbox.Sound, error) { return b.line, nil }

// set moves the call to a phase. Its sound ends with it.
func (b *fakeBox) set(phase simbox.Phase) { // The state is told first, as every box does.
	b.mu.Lock()
	b.call.State = phase
	b.mu.Unlock()
	b.push()
	if phase == simbox.Ended {
		b.line.Close()
	}
}

// renew gives the next call a sound of its own; b.mu is held.
func (b *fakeBox) renew() {
	select {
	case <-b.line.closed:
		b.line = newFakeLine()
	default:
	}
}

// push tells the gateway the state.
func (b *fakeBox) push() {
	b.mu.Lock()
	state := simbox.State{SIMs: slices.Clone(b.sims)}
	if b.call.ID != "" {
		state.Calls = []simbox.Call{b.call}
	}
	b.mu.Unlock()
	b.gw.State(state)
}

// silence makes calls with sound impossible.
func (b *fakeBox) silence() {
	b.mu.Lock()
	for i := range b.sims {
		b.sims[i].Calls = false
	}
	b.mu.Unlock()
	b.push()
}

func (b *fakeBox) counts() (answers, hangups int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.answers, b.hangups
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
	// failures is how many messages fail before the bot can send again.
	failures int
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
	t.mu.Lock()
	answer := t.answer
	t.mu.Unlock()
	t.rang <- time.Now()
	switch {
	case t.ringErr != nil:
		return nil, t.ringErr
	case answer != nil:
		return answer, nil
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
	if t.failures > 0 {
		t.failures--
		return 0, errors.New("no network")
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

func (t *fakeTelegram) Edit(_ context.Context, _ string, id int64, text string, keyboard telegram.Keyboard) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.uneditable || id < 1 || id > int64(len(t.sent)) {
		return errors.New("message can't be edited")
	}
	t.sent[id-1], t.keyboards[id-1] = text, keyboard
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
	incoming chan jitter.Packet
	done     chan struct{}
}

func newFakePeer(t *testing.T) *fakePeer {
	p := &fakePeer{incoming: make(chan jitter.Packet, 100), done: make(chan struct{})}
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
		p.incoming <- jitter.Packet{Sequence: uint16(i), Opus: append([]byte(nil), packet[:n]...)}
	}
	return p
}

func (p *fakePeer) Send(opus []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.got = append(p.got, append([]byte(nil), opus...))
	return nil
}

func (p *fakePeer) Receive() <-chan jitter.Packet { return p.incoming }
func (p *fakePeer) Done() <-chan struct{}         { return p.done }

func (p *fakePeer) Route() (string, time.Duration, bool) {
	return "host/host", 3 * time.Millisecond, true
}

func (p *fakePeer) sent() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.got)
}

// fakeLine plays a tone at real-time pace and measures what it is given.
type fakeLine struct {
	mu      sync.Mutex
	closed  chan struct{}
	once    sync.Once
	samples int
	peak    int
	// stuck holds up every Write until the line is closed.
	stuck bool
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
	if l.stuck {
		<-l.closed
		return io.ErrClosedPipe
	}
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
	logs bytes.Buffer // written under slog's handler lock, read after the call
	t    *testing.T
	box  *fakeBox
	tg   *fakeTelegram
	gw   *Gateway
}

func newHarness(t *testing.T) *harness {
	h := &harness{t: t, tg: &fakeTelegram{rang: make(chan time.Time, 4)}, box: &fakeBox{answerTo: simbox.Active, line: newFakeLine(),
		sims: []simbox.SIM{{ICCID: iccidA, Number: "+6581234567", Online: true, Calls: true}, {ICCID: iccidB, Online: true, Calls: true}}}}
	cfg, err := config.Parse([]byte("version: 2\nlanguage: en\nroutes:\n  - iccid: \""+iccidA+"\"\n    recipients: [\"700000001\"]\n"+
		"  - iccid: \""+iccidB+"\"\n    name: work\n    recipients: [\"700000001\", \"42\"]\n"),
		[]byte("telegram:\n  bot_token: \"123456789:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	h.gw = New(cfg, h.box, h.tg, h.tg, nil, slog.New(slog.NewTextHandler(&h.logs, nil)))
	h.gw.poll, h.gw.ringTimeout, h.gw.answerWait, h.gw.dialTimeout =
		5*time.Millisecond, 300*time.Millisecond, 100*time.Millisecond, 300*time.Millisecond
	h.box.gw = h.gw
	h.box.push()
	return h
}

// arrives lets a call to one of the SIMs ring.
func (h *harness) arrives(iccid, number string) ring {
	h.box.mu.Lock()
	h.box.call = simbox.Call{ID: simbox.NewID(), ICCID: iccid, Direction: simbox.In, Number: number, State: simbox.Ringing}
	call := h.box.call
	h.box.renew()
	h.box.mu.Unlock()
	h.box.push()
	return ring{call: call, user: user, label: "+6581234567"}
}

// ring hands over an incoming SIM call and handles it on the test's goroutine.
func (h *harness) ring() {
	h.gw.incoming(context.Background(), h.arrives(iccidA, "+6591234567")) // No call loop takes it here.
}

// busy reports whether a call is in progress.
func (h *harness) busy() bool {
	h.gw.mu.Lock()
	defer h.gw.mu.Unlock()
	return h.gw.active != nil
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

	if accepts, hangups := h.box.counts(); accepts != 1 || hangups != 1 {
		t.Fatalf("accepts=%d hangups=%d", accepts, hangups)
	}
	if peer.sent() < 10 {
		t.Fatalf("only %d Opus packets reached Telegram", peer.sent())
	}
	h.box.line.mu.Lock()
	samples, peak := h.box.line.samples, h.box.line.peak
	h.box.line.mu.Unlock()
	// The 50 queued packets are a 1 s burst: playback keeps only its newest part and
	// plays it in real time, so the call's 400 ms carries the tone but not 1 s of audio.
	if samples < 1600 || samples > 6000 || peak < 2000 {
		t.Fatalf("SIM side got %d samples, peak %d", samples, peak)
	}
	if record := h.record(); !strings.Contains(record, "Answered, duration 0:00") || !strings.Contains(record, "+6591234567") {
		t.Fatalf("record: %q", record)
	}
	if h.tg.ends != 1 {
		t.Fatalf("ends=%d", h.tg.ends)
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

func TestReportWarnsAboutSilence(t *testing.T) {
	h := newHarness(t)
	speech := audioStats{simFrames: 250, simSamples: 40000, simSquares: 40000 * 1000 * 1000,
		tg: jitter.Stats{Packets: 250, Samples: 40000, Squares: 40000 * 1000 * 1000}}
	h.gw.report("5678", "SIM call ended", 5*time.Second, speech)
	if strings.Contains(h.logs.String(), "level=WARN") {
		t.Fatalf("speech reported as silence:\n%s", h.logs.String())
	}

	h.logs.Reset()
	silent := speech
	silent.simSquares, silent.tg.Packets = 0, 0
	h.gw.report("5678", "SIM call ended", 5*time.Second, silent)
	for _, want := range []string{"no audio from the SIM call", "no audio from the Telegram call"} {
		if !strings.Contains(h.logs.String(), want) {
			t.Fatalf("logs lack %q:\n%s", want, h.logs.String())
		}
	}

	// A call too short to judge is not called silent.
	h.logs.Reset()
	h.gw.report("5678", "SIM call ended", time.Second, silent)
	if strings.Contains(h.logs.String(), "level=WARN") {
		t.Fatalf("a one-second call was judged:\n%s", h.logs.String())
	}
}

func TestSIMSideHangsUpDuringCall(t *testing.T) {
	h := newHarness(t)
	h.tg.answer = newFakePeer(t)
	go func() {
		time.Sleep(150 * time.Millisecond)
		h.box.set(simbox.Ended)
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
		h.box.set(simbox.Ended)
	}()
	start := time.Now()
	h.ring()
	if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
		t.Fatalf("Telegram ringing was not withdrawn promptly: %v", elapsed)
	}
	if accepts, _ := h.box.counts(); accepts != 0 {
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
	if accepts, hangups := h.box.counts(); accepts != 0 || hangups != 1 {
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
	if accepts, hangups := h.box.counts(); accepts != 0 || hangups != 0 {
		t.Fatalf("accepts=%d hangups=%d", accepts, hangups)
	}
	if record := h.record(); !strings.Contains(record, "Missed") {
		t.Fatalf("record: %q", record)
	}
}

func TestUnpairedModemLeavesTheTextNotice(t *testing.T) {
	h := newHarness(t)
	h.box.silence()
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

	// The first call rings (unanswered); a second one meanwhile is not taken.
	deadline := time.Now().Add(time.Second)
	for {
		h.arrives(iccidA, "+6591234567")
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
	first := h.box.call
	second := simbox.Call{ID: "second", ICCID: iccidB, Number: "+6590000001", State: simbox.Ringing}
	h.gw.State(simbox.State{SIMs: h.box.sims, Calls: []simbox.Call{first, second}})
	select {
	case <-h.tg.rang:
		t.Fatal("a second call rang during the first")
	case <-time.After(100 * time.Millisecond):
	}

	// Nor does it ring later on, when the state is told again.
	h.gw.State(simbox.State{SIMs: h.box.sims, Calls: []simbox.Call{second}})
	h.waitFor("the first call to be over", func() bool { return !h.busy() })
	h.gw.State(simbox.State{SIMs: h.box.sims, Calls: []simbox.Call{second}})
	select {
	case <-h.tg.rang:
		t.Fatal("a call rang long after it had come")
	case <-time.After(50 * time.Millisecond):
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
