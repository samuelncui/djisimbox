package remote

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/samuelncui/djisimbox/internal/link"
	"github.com/samuelncui/djisimbox/internal/simbox"
	"github.com/samuelncui/djisimbox/internal/voice"
)

const iccid = "8900000000000000001"

// fakeBox is the box on the modem side. The test decides its state and what comes in.
type fakeBox struct {
	mu      sync.Mutex
	watcher simbox.Watcher
	state   simbox.State
	done    []string
	// fail holds the errors of the methods, by name, and sending holds up Send.
	fail    map[string]error
	sending chan struct{}
	card    *fakeCard
}

func newFakeBox() *fakeBox {
	return &fakeBox{fail: map[string]error{}, card: &fakeCard{closed: make(chan struct{})},
		state: simbox.State{SIMs: []simbox.SIM{{ICCID: iccid, Number: "+6581234567", Online: true, Calls: true}}, Calls: []simbox.Call{}}}
}

func (b *fakeBox) Run(ctx context.Context, w simbox.Watcher) error {
	b.mu.Lock()
	b.watcher = w
	w.State(b.state)
	b.mu.Unlock()
	<-ctx.Done()
	return nil
}

func (b *fakeBox) do(method, what string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.done = append(b.done, strings.TrimSpace(method+" "+what))
	return b.fail[method]
}

func (b *fakeBox) times(what string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, one := range b.done {
		if one == what {
			n++
		}
	}
	return n
}

func (b *fakeBox) Release(id string) { _ = b.do("release", id) }
func (b *fakeBox) Dial(_ context.Context, c simbox.Call) error {
	return b.do("dial", c.ID+" "+c.ICCID+" "+c.Number)
}
func (b *fakeBox) Answer(_ context.Context, id string) error { return b.do("answer", id) }
func (b *fakeBox) Tones(_ context.Context, id, digits string) error {
	return b.do("tones", id+" "+digits)
}
func (b *fakeBox) Send(ctx context.Context, s simbox.SMS) error {
	err := b.do("send", s.ID+" "+s.ICCID+" "+s.Number+" "+s.Text)
	if b.sending != nil {
		select {
		case <-b.sending:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return err
}

func (b *fakeBox) HangUp(_ context.Context, id string) error {
	err := b.do("hangup", id)
	b.call(simbox.Call{ID: id, ICCID: iccid, State: simbox.Ended})
	b.card.close()
	return err
}

func (b *fakeBox) Sound(string) (simbox.Sound, error) { return b.card, nil }

// call makes the one call what it is given, and tells of it.
func (b *fakeBox) call(c simbox.Call) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.state.Calls = []simbox.Call{c}
	if b.watcher != nil {
		b.watcher.State(b.state)
	}
}

func (b *fakeBox) notice(n simbox.Notice) {
	b.mu.Lock()
	w := b.watcher
	b.mu.Unlock()
	if err := w.Notice(context.Background(), n); err != nil {
		panic(err)
	}
}

// fakeCard plays a tone at the pace of a sound card and measures what it is given.
type fakeCard struct {
	once   sync.Once
	closed chan struct{}
	n      int
	peak   atomic.Int64
	broken atomic.Bool
}

func (c *fakeCard) Read(frame []int16) error {
	select {
	case <-c.closed:
		return io.EOF
	case <-time.After(20 * time.Millisecond):
	}
	if c.broken.Load() {
		return errors.New("unplugged")
	}
	for i := range frame {
		frame[i] = int16(9000 * math.Sin(2*math.Pi*400*float64(c.n)/voice.SampleRate))
		c.n++
	}
	return nil
}

func (c *fakeCard) Write(frame []int16) error {
	select {
	case <-c.closed:
		return io.EOF
	default:
	}
	for _, s := range frame {
		c.peak.Store(max(c.peak.Load(), int64(s)))
	}
	return nil
}

func (c *fakeCard) close() { c.once.Do(func() { close(c.closed) }) }

// watcher is the rest of the program on the server.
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

func (w *watcher) ids() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var ids []string
	for _, n := range w.notices {
		ids = append(ids, n.ID)
	}
	return ids
}

// setup is a server and a modem side, joined over real connections.
type setup struct {
	t      *testing.T
	key    link.Key
	box    *fakeBox
	server atomic.Pointer[Server]
	w      *watcher
	web    *httptest.Server
	// cut refuses connections.
	cut atomic.Bool
	// side is the running modem side, and stop ends it.
	side *ModemSide
	stop func()
}

// shortPatience is longer than it takes the link to come back after a moment.
const shortPatience = 2 * time.Second

func start(t *testing.T) *setup {
	s := &setup{t: t, key: link.NewKey(), box: newFakeBox()}
	s.web = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.cut.Load() {
			http.Error(w, "", http.StatusBadGateway)
			return
		}
		s.server.Load().ServeHTTP(w, r)
	}))
	t.Cleanup(s.web.Close)
	s.newServer()
	s.newSide()
	s.waitFor("the state", func() bool { _, found := s.w.live.SIM(iccid); return found })
	return s
}

func quiet() *slog.Logger { return slog.New(slog.DiscardHandler) }

// newServer starts a server in the place of the one before.
func (s *setup) newServer() {
	server := NewServer(s.key, quiet())
	server.patience = shortPatience
	s.w = &watcher{}
	old := s.server.Swap(server)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	w := s.w
	go func() { defer close(done); _ = server.Run(ctx, w) }()
	s.t.Cleanup(func() { cancel(); <-done })
	if old != nil {
		old.link.CloseConnections()
	}
}

// newSide starts a modem side with the box.
func (s *setup) newSide() {
	s.side = NewModemSide(s.key, s.box, quiet())
	s.side.patience = shortPatience
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	side := s.side
	go func() {
		defer close(done)
		_ = side.Run(ctx, []string{"ws://" + strings.TrimPrefix(s.web.URL, "http://")}, 2)
	}()
	s.stop = sync.OnceFunc(func() { cancel(); <-done })
	s.t.Cleanup(s.stop)
}

// away cuts the connections until the returned function is called, also those that are only just being made.
func (s *setup) away() func() {
	s.cut.Store(true)
	back, cutting := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(cutting)
		for {
			s.server.Load().link.CloseConnections()
			select {
			case <-back:
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()
	s.waitFor("the loss of the link", func() bool { return !s.server.Load().link.Up() && !s.side.link.Up() })
	return sync.OnceFunc(func() { close(back); <-cutting; s.cut.Store(false) })
}

func (s *setup) waitFor(what string, true func() bool) {
	s.t.Helper()
	for deadline := time.Now().Add(15 * time.Second); !true(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			s.t.Fatal("never: " + what)
		}
	}
}

func TestTheServerIsLikeTheBox(t *testing.T) {
	s := start(t)
	server, ctx := s.server.Load(), context.Background()
	if sim, _ := s.w.live.SIM(iccid); sim != s.box.state.SIMs[0] {
		t.Errorf("SIM %+v", sim)
	}

	// Every method reaches the box with all it was given.
	err := errors.Join(server.Dial(ctx, simbox.Call{ID: "c1", ICCID: iccid, Number: "+6591234567"}), server.Answer(ctx, "c2"),
		server.Tones(ctx, "c1", "12#"), server.Send(ctx, simbox.SMS{ID: "s1", ICCID: iccid, Number: "+6590000000", Text: "你好"}), server.HangUp(ctx, "c1"))
	if err != nil {
		t.Error(err)
	}
	for _, want := range []string{"dial c1 " + iccid + " +6591234567", "answer c2", "tones c1 12#", "send s1 " + iccid + " +6590000000 你好", "hangup c1"} {
		if s.box.times(want) != 1 {
			t.Errorf("%q was done %d times", want, s.box.times(want))
		}
	}

	// The errors that make a difference arrive as such, with their text, and others with that alone.
	for _, target := range []error{simbox.ErrNoSIM, simbox.ErrNoSound, simbox.ErrNoCall, simbox.ErrOutcomeUnknown} {
		s.box.fail["send"] = errors.Join(target, errors.New("detail"))
		if err := server.Send(ctx, simbox.SMS{}); !errors.Is(err, target) || !strings.Contains(err.Error(), "detail") {
			t.Errorf("error %v, want %v", err, target)
		}
	}
	s.box.fail["send"] = errors.New("refused")
	if err := server.Send(ctx, simbox.SMS{}); err == nil || errors.Is(err, simbox.ErrOutcomeUnknown) || !strings.Contains(err.Error(), "refused") {
		t.Errorf("error %v", err)
	}
}

func TestStatesFollowEachOther(t *testing.T) {
	// However quickly they change, the last one counts.
	s := start(t)
	for range 50 {
		s.box.call(simbox.Call{ID: "c1", ICCID: iccid, State: simbox.Dialing})
		s.box.call(simbox.Call{ID: "c1", ICCID: iccid, State: simbox.Ringing})
	}
	s.box.call(simbox.Call{ID: "c1", ICCID: iccid, State: simbox.Ended, Failure: "no sound"})
	s.waitFor("the end", func() bool { return s.w.live.Call("c1").State == simbox.Ended })
	time.Sleep(30 * time.Millisecond)
	if c := s.w.live.Call("c1"); c.State != simbox.Ended || c.Failure != "no sound" {
		t.Errorf("call %+v", c)
	}
}

func TestAStateThatWasOvertakenIsLeftOut(t *testing.T) {
	// Both are on their way at the same time, on different connections.
	s := start(t)
	server := s.server.Load()
	for _, state := range []string{`{"number": 101, "sims": [{"iccid": "new"}]}`, `{"number": 100, "sims": [{"iccid": "old"}]}`} {
		if _, err := server.state(context.Background(), []byte(state)); err != nil {
			t.Fatal(err)
		}
	}
	if _, found := s.w.live.SIM("new"); !found {
		t.Error("the old state took the place of the new one")
	}
}

func TestNoticesWaitForTheServer(t *testing.T) {
	t.Parallel()
	// It has no room at first.
	s := start(t)
	at := time.Date(2026, 12, 1, 8, 0, 0, 0, time.FixedZone("", 8*3600))
	sms := simbox.Notice{ID: "n1", Kind: simbox.KindSMS, ICCID: iccid, OwnNumber: "+6581234567", Sender: "10086", Text: "你好\n", Time: at}
	s.w.mu.Lock()
	s.w.refuse = true
	s.w.mu.Unlock()
	s.box.notice(sms)
	time.Sleep(50 * time.Millisecond)
	s.w.mu.Lock()
	s.w.refuse = false
	s.w.mu.Unlock()
	s.side.notices.Retry()
	s.waitFor("the notice", func() bool { return len(s.w.ids()) == 1 })
	got := s.w.notices[0]
	if !got.Time.Equal(at) {
		t.Errorf("time %v", got.Time)
	}
	if got.Time = at; got != sms {
		t.Errorf("notice %+v", got)
	}

	// While it is away, others wait in order.
	back := s.away()
	s.box.notice(simbox.Notice{ID: "n2", Kind: simbox.KindMMS, MMS: simbox.MMS{Subject: "photo", Size: 5}})
	s.box.notice(simbox.Notice{ID: "n3", Kind: simbox.KindReport, Report: simbox.Report{SMS: "s1", Outcome: simbox.Delivered, After: time.Second}})
	back()
	s.waitFor("the others", func() bool { return len(s.w.ids()) == 3 })
	if ids := s.w.ids(); !slices.Equal(ids, []string{"n1", "n2", "n3"}) || s.w.notices[1].MMS.Size != 5 || s.w.notices[2].Report.After != time.Second {
		t.Errorf("notices %+v", s.w.notices)
	}

	// A server that was started again gets those that nobody released, and only those.
	s.server.Load().Release("n2")
	s.waitFor("the release", func() bool { return s.box.times("release n2") == 1 })
	s.newServer()
	s.waitFor("them again", func() bool { return len(s.w.ids()) == 2 })
	if ids := s.w.ids(); !slices.Equal(ids, []string{"n1", "n3"}) {
		t.Errorf("notices %q", ids)
	}
}

func TestReleasesWaitForTheModemSide(t *testing.T) {
	t.Parallel()
	// The notice is dealt with while the modem side is away, and that is started again meanwhile.
	s := start(t)
	s.box.notice(simbox.Notice{ID: "n1", Kind: simbox.KindSMS})
	s.waitFor("the notice", func() bool { return len(s.w.ids()) == 1 })
	back := s.away()
	s.stop()
	s.server.Load().Release("n1")
	s.box.mu.Lock()
	s.box.watcher = nil
	s.box.mu.Unlock()
	s.newSide()
	s.waitFor("the box", func() bool { s.box.mu.Lock(); defer s.box.mu.Unlock(); return s.box.watcher != nil })
	s.box.notice(simbox.Notice{ID: "n1", Kind: simbox.KindSMS})
	back()

	// The modem side hears of the release, and nobody of the notice again, also when it comes up later.
	s.waitFor("the release", func() bool { return s.box.times("release n1") > 0 })
	released := s.box.times("release n1")
	s.box.notice(simbox.Notice{ID: "n1", Kind: simbox.KindSMS})
	s.waitFor("another release", func() bool { return s.box.times("release n1") > released })
	time.Sleep(50 * time.Millisecond)
	if ids := s.w.ids(); len(ids) != 1 || s.side.notices.Has("n1") {
		t.Errorf("notices %q", ids)
	}
}

func TestSoundBothWays(t *testing.T) {
	s := start(t)
	server := s.server.Load()
	s.box.call(simbox.Call{ID: "c1", ICCID: iccid, State: simbox.Active})
	s.waitFor("the call", func() bool { return s.w.live.Call("c1").State == simbox.Active })
	sound, err := server.Sound("c1")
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
		if err := errors.Join(sound.Write(frame), sound.Read(frame)); err != nil {
			t.Fatal(err)
		}
		peak = max(peak, int(slices.Max(frame)))
	}
	if took := time.Since(begun); took < 900*time.Millisecond || took > 1300*time.Millisecond {
		t.Errorf("50 frames took %v", took)
	}
	s.waitFor("sound at the card", func() bool { return s.box.card.peak.Load() > 5000 })
	if peak < 4000 {
		t.Errorf("peak %d at the server", peak)
	}

	// It ends with the call, for whoever still reads or writes.
	reading := make(chan error, 1)
	go func() {
		var err error
		for err == nil {
			err = sound.Read(make([]int16, voice.FrameSamples))
		}
		reading <- err
	}()
	if err := server.HangUp(context.Background(), "c1"); err != nil {
		t.Error(err)
	}
	if err := <-reading; !errors.Is(err, io.EOF) || sound.Write(frame) == nil {
		t.Errorf("error %v", err)
	}
}

func TestTheFarEndHangsUp(t *testing.T) {
	s := start(t)
	s.box.call(simbox.Call{ID: "c1", ICCID: iccid, State: simbox.Active})
	s.waitFor("the call", func() bool { return s.w.live.Call("c1").State == simbox.Active })
	sound, err := s.server.Load().Sound("c1")
	if err != nil {
		t.Fatal(err)
	}
	s.box.call(simbox.Call{ID: "c1", ICCID: iccid, State: simbox.Ended})
	s.box.card.close()
	for err == nil {
		err = sound.Read(make([]int16, voice.FrameSamples))
	}
	if s.w.live.Call("c1").State != simbox.Ended {
		t.Errorf("call %+v", s.w.live.Call("c1"))
	}
}

func TestASoundCardThatFails(t *testing.T) {
	// Nobody could hear anything any more, so the call is hung up.
	s := start(t)
	s.box.call(simbox.Call{ID: "c1", ICCID: iccid, State: simbox.Active})
	s.waitFor("the call", func() bool { return s.w.live.Call("c1").State == simbox.Active })
	s.box.card.broken.Store(true)
	s.waitFor("the end", func() bool { return s.w.live.Call("c1").State == simbox.Ended })
	if s.box.times("hangup c1") == 0 {
		t.Error("not hung up")
	}
}

func TestWithoutALinkBothSidesEndTheCall(t *testing.T) {
	t.Parallel()
	// A short break is nothing.
	s := start(t)
	s.box.call(simbox.Call{ID: "c1", ICCID: iccid, State: simbox.Active})
	s.waitFor("the call", func() bool { return s.w.live.Call("c1").State == simbox.Active })
	back := s.away()
	time.Sleep(20 * time.Millisecond)
	back()
	s.waitFor("a connection", s.server.Load().link.Up)
	if s.box.times("hangup c1") != 0 || s.w.live.Call("c1").State != simbox.Active {
		t.Error("the call ended at once")
	}

	// After a longer one the modem side hangs up, and the server takes the call for over and says why.
	sound, err := s.server.Load().Sound("c1")
	if err != nil {
		t.Fatal(err)
	}
	back = s.away()
	s.waitFor("the modem side to hang up", func() bool { return s.box.times("hangup c1") > 0 })
	s.waitFor("the server to know", func() bool { state, _ := s.w.live.State(); return state.Problem == simbox.ProblemLink })
	for err == nil {
		err = sound.Read(make([]int16, voice.FrameSamples))
	}
	if c := s.w.live.Call("c1"); c.State != simbox.Ended {
		t.Errorf("call %+v", c)
	}
	if err := s.server.Load().Answer(context.Background(), "c1"); !errors.Is(err, simbox.ErrUnreachable) {
		t.Errorf("error %v", err)
	}
	if err := s.server.Load().Send(context.Background(), simbox.SMS{}); !errors.Is(err, simbox.ErrUnreachable) {
		t.Errorf("error %v", err)
	}

	// Once it is back, so are the SIMs.
	back()
	s.waitFor("the SIMs", func() bool { _, found := s.w.live.SIM(iccid); return found })
}

func TestAHangUpDuringABreakArrivesLater(t *testing.T) {
	// The link is back before the modem side gives up waiting, so nobody else ends the call there.
	t.Parallel()
	s := start(t)
	s.box.call(simbox.Call{ID: "c1", ICCID: iccid, State: simbox.Active})
	s.waitFor("the call", func() bool { return s.w.live.Call("c1").State == simbox.Active })
	back := s.away()
	if err := s.server.Load().HangUp(context.Background(), "c1"); !errors.Is(err, simbox.ErrUnreachable) {
		t.Errorf("error %v", err)
	}
	back()
	s.waitFor("the hang-up", func() bool { return s.box.times("hangup c1") > 0 })
	s.waitFor("the end of trying", func() bool { return !s.server.Load().hangUps.Has("c1") })
}

func TestAnAnsweredCallIsNotLeftConnecting(t *testing.T) {
	// It is not active yet when the modem side stops.
	s := start(t)
	s.box.call(simbox.Call{ID: "c1", ICCID: iccid, State: simbox.Connecting})
	s.waitFor("the call", func() bool { return s.w.live.Call("c1").State == simbox.Connecting })
	s.stop()
	if s.box.times("hangup c1") == 0 {
		t.Error("the caller stays connected")
	}
}

func TestACallThatOnlyRingsOutlivesTheServer(t *testing.T) {
	t.Parallel()
	s := start(t)
	s.box.call(simbox.Call{ID: "c1", ICCID: iccid, State: simbox.Ringing})
	s.waitFor("the call", func() bool { return s.w.live.Call("c1").State == simbox.Ringing })
	s.newServer()
	s.waitFor("the call at the new server", func() bool { return s.w.live.Call("c1").State == simbox.Ringing })
	if s.box.times("hangup c1") != 0 {
		t.Error("hung up")
	}

	// One in progress does not: the new server knows nothing of it.
	s.box.call(simbox.Call{ID: "c2", ICCID: iccid, State: simbox.Dialing})
	s.waitFor("the call", func() bool { return s.w.live.Call("c2").State == simbox.Dialing })
	s.newServer()
	s.waitFor("the end", func() bool { return s.box.times("hangup c2") > 0 })
}

func TestTheModemSideStartsAgain(t *testing.T) {
	// Its states count from the beginning, and what it stops with a call in progress it hangs up.
	s := start(t)
	for range 20 {
		s.box.call(simbox.Call{ID: "c1", ICCID: iccid, State: simbox.Dialing})
		s.box.call(simbox.Call{ID: "c1", ICCID: iccid, State: simbox.Active})
	}
	s.waitFor("the call", func() bool { return s.w.live.Call("c1").State == simbox.Active })
	s.stop()
	if s.box.times("hangup c1") == 0 {
		t.Error("the call goes on")
	}
	s.box.mu.Lock()
	s.box.state.Calls, s.box.state.SIMs[0].Number = []simbox.Call{}, "+6580000000"
	s.box.mu.Unlock()
	s.newSide()
	s.waitFor("the new state", func() bool { sim, _ := s.w.live.SIM(iccid); return sim.Number == "+6580000000" })
}

func TestAnSMSWhoseResultGetsLost(t *testing.T) {
	// The modem side is started again while it sends: the SMS may have been sent.
	s := start(t)
	s.box.sending = make(chan struct{})
	result := make(chan error, 1)
	server := s.server.Load()
	go func() { result <- server.Send(context.Background(), simbox.SMS{ID: "s1"}) }()
	s.waitFor("the SMS", func() bool { return s.box.times("send s1") == 1 })
	s.stop()
	s.newSide()
	select {
	case err := <-result:
		if !errors.Is(err, simbox.ErrOutcomeUnknown) {
			t.Errorf("error %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no result")
	}
}
