package link

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// quick are the waits of a link in tests.
var quick = times{connect: 2 * time.Second, idlePing: 20 * time.Millisecond, busyPing: 10 * time.Millisecond,
	idlePatience: 400 * time.Millisecond, busyPatience: 400 * time.Millisecond, retry: 10 * time.Millisecond, retryMax: 50 * time.Millisecond,
	rotate: time.Hour, trial: 50 * time.Millisecond, resend: 40 * time.Millisecond, resendMax: 200 * time.Millisecond,
	remember: time.Minute}

// path forwards connections to a server, and can hold up what they carry, each on its own.
type path struct {
	url   string
	mu    sync.Mutex
	pipes []*pipe
	// refuse closes new connections at once.
	refuse atomic.Bool
	// delay is what the nth connection adds to everything.
	delay func(n int) time.Duration
}

type pipe struct {
	number  int
	stalled atomic.Bool
	close   func()
}

func newPath(t *testing.T, target string) *path {
	t.Helper()
	return newSlowPath(t, target, func(int) time.Duration { return 0 })
}

func newSlowPath(t *testing.T, target string, delay func(n int) time.Duration) *path {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	p := &path{url: "ws://" + listener.Addr().String(), delay: delay}
	go func() {
		for {
			in, err := listener.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", target)
			if err != nil || p.refuse.Load() {
				in.Close()
				if err == nil {
					out.Close()
				}
				continue
			}
			p.mu.Lock()
			one := &pipe{number: len(p.pipes), close: func() { in.Close(); out.Close() }}
			p.pipes = append(p.pipes, one)
			wait := p.delay(one.number)
			p.mu.Unlock()
			go one.carry(out, in, wait)
			go one.carry(in, out, wait)
		}
	}()
	return p
}

// carry copies what comes, later by wait, in order, and not while the pipe is stalled.
func (p *pipe) carry(to, from net.Conn, wait time.Duration) {
	defer p.close()
	type piece struct {
		data []byte
		at   time.Time
	}
	pieces := make(chan piece, 4096)
	go func() {
		defer close(pieces)
		for {
			buffer := make([]byte, 4096)
			n, err := from.Read(buffer)
			if err != nil {
				return
			}
			pieces <- piece{buffer[:n], time.Now().Add(wait)}
		}
	}()
	for one := range pieces {
		time.Sleep(time.Until(one.at))
		for p.stalled.Load() {
			time.Sleep(time.Millisecond)
		}
		if _, err := to.Write(one.data); err != nil {
			return
		}
	}
}

func (p *path) all() []*pipe {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]*pipe(nil), p.pipes...)
}

// ends are two joined peers.
type ends struct {
	t              *testing.T
	client, server *Peer
	http           *httptest.Server
	key            Key
	// answers is the server that new connections reach.
	answers atomic.Pointer[Peer]
}

func silent() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func newEnds(t *testing.T) *ends {
	e := &ends{t: t, key: NewKey()}
	e.server = New(Options{Key: e.key, Server: true, Log: silent()})
	e.client = New(Options{Key: e.key, Log: silent()})
	e.server.times, e.client.times = quick, quick
	e.answers.Store(e.server)
	e.http = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { e.answers.Load().ServeHTTP(w, r) }))
	t.Cleanup(e.http.Close)
	return e
}

func (e *ends) address() string { return strings.TrimPrefix(e.http.URL, "http://") }

// dial keeps connections up until the test ends.
func (e *ends) dial(size int, urls ...string) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); e.client.Dial(ctx, urls, size) }()
	e.t.Cleanup(func() { cancel(); <-done })
}

func waitFor(t *testing.T, what string, true func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !true(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("never: " + what)
		}
	}
}

func usable(p *Peer) int {
	s, _ := p.current()
	if s == nil {
		return 0
	}
	return len(p.best(s))
}

func TestBothEndsCall(t *testing.T) {
	e := newEnds(t)
	double := func(_ context.Context, params json.RawMessage) (any, error) {
		var n int
		if err := json.Unmarshal(params, &n); err != nil {
			return nil, err
		}
		return 2 * n, nil
	}
	e.server.Handle("double", double)
	e.client.Handle("double", double)
	e.server.Handle("fail", func(context.Context, json.RawMessage) (any, error) { return nil, &Error{Code: "busy", Text: "no time"} })
	e.server.Handle("broken", func(context.Context, json.RawMessage) (any, error) { return nil, io.ErrUnexpectedEOF })
	if err := e.client.Call(context.Background(), "double", 1, nil); !errors.Is(err, ErrDown) {
		t.Errorf("before any connection: %v", err)
	}
	e.dial(3, "ws://"+e.address())
	waitFor(t, "three connections at both ends", func() bool { return usable(e.client) == 3 && usable(e.server) == 3 })

	for _, p := range []*Peer{e.client, e.server} {
		var got int
		if err := p.Call(context.Background(), "double", 21, &got); err != nil || got != 42 {
			t.Errorf("got %d, %v", got, err)
		}
	}
	var failure *Error
	if err := e.client.Call(context.Background(), "fail", nil, nil); !errors.As(err, &failure) || failure.Code != "busy" || failure.Text != "no time" {
		t.Errorf("error %v", err)
	}
	if err := e.client.Call(context.Background(), "broken", nil, nil); !errors.As(err, &failure) || failure.Text != "unexpected EOF" {
		t.Errorf("error %v", err)
	}
	if err := e.client.Call(context.Background(), "nothing", nil, nil); !errors.As(err, &failure) || failure.Code != "no-method" {
		t.Errorf("error %v", err)
	}
}

func TestACallRunsOnceWhateverTheConnectionsDo(t *testing.T) {
	// Every connection stalls for a while now and then, longer than it takes to send a call again.
	e := newEnds(t)
	var mu sync.Mutex
	ran := map[int]int{}
	e.server.Handle("count", func(_ context.Context, params json.RawMessage) (any, error) {
		var n int
		_ = json.Unmarshal(params, &n)
		mu.Lock()
		defer mu.Unlock()
		ran[n]++
		return n, nil
	})
	way := newPath(t, e.address())
	e.dial(4, way.url)
	waitFor(t, "connections", func() bool { return usable(e.client) == 4 })
	stop := make(chan struct{})
	var stalls sync.WaitGroup
	stalls.Go(func() {
		for i := 0; ; i++ {
			pipes := way.all()
			one := pipes[i%len(pipes)]
			one.stalled.Store(true)
			select {
			case <-stop:
				one.stalled.Store(false)
				return
			case <-time.After(120 * time.Millisecond):
			}
			one.stalled.Store(false)
		}
	})
	var calls sync.WaitGroup
	for n := range 60 {
		calls.Go(func() {
			time.Sleep(time.Duration(n) * 15 * time.Millisecond)
			var got int
			if err := e.client.Call(context.Background(), "count", n, &got); err != nil || got != n {
				t.Errorf("call %d: %d, %v", n, got, err)
			}
		})
	}
	calls.Wait()
	close(stop)
	stalls.Wait()
	for n := range 60 {
		if ran[n] != 1 {
			t.Errorf("call %d ran %d times", n, ran[n])
		}
	}
}

func TestACallOutlivesAllConnections(t *testing.T) {
	e := newEnds(t)
	var ran atomic.Int32
	begun, release := make(chan struct{}), make(chan struct{})
	e.server.Handle("slow", func(context.Context, json.RawMessage) (any, error) {
		ran.Add(1)
		close(begun)
		<-release
		return "done", nil
	})
	way := newPath(t, e.address())
	e.dial(2, way.url)
	waitFor(t, "connections", func() bool { return usable(e.client) == 2 })
	result := make(chan error, 1)
	var got string
	go func() { result <- e.client.Call(context.Background(), "slow", nil, &got) }()
	<-begun

	// The method ends while nothing connects the ends; its result comes once something does.
	way.refuse.Store(true)
	for _, one := range way.all() {
		one.close()
	}
	waitFor(t, "no connection", func() bool { return !e.client.Up() && !e.server.Up() })
	close(release)
	time.Sleep(50 * time.Millisecond)
	way.refuse.Store(false)
	if err := <-result; err != nil || got != "done" || ran.Load() != 1 {
		t.Errorf("got %q, %v, ran %d times", got, err, ran.Load())
	}
}

func TestGivingUpEndsTheMethod(t *testing.T) {
	e := newEnds(t)
	ended := make(chan struct{})
	e.server.Handle("wait", func(ctx context.Context, _ json.RawMessage) (any, error) {
		<-ctx.Done()
		close(ended)
		return nil, ctx.Err()
	})
	e.dial(2, "ws://"+e.address())
	waitFor(t, "connections", func() bool { return usable(e.client) == 2 && usable(e.server) == 2 })
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := e.client.Call(ctx, "wait", nil, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error %v", err)
	}
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Error("the method went on")
	}
}

func TestTheOtherEndStartsAgain(t *testing.T) {
	e := newEnds(t)
	var replaced, connected atomic.Int32
	e.client.replaced, e.client.connected = func() { replaced.Add(1) }, func() { connected.Add(1) }
	block := func(ctx context.Context, _ json.RawMessage) (any, error) { <-ctx.Done(); return nil, ctx.Err() }
	e.server.Handle("block", block)
	e.dial(3, "ws://"+e.address())
	waitFor(t, "connections", func() bool { return usable(e.client) == 3 })
	stream := e.client.Stream("1")
	result := make(chan error, 1)
	go func() { result <- e.client.Call(context.Background(), "block", nil, nil) }()
	time.Sleep(20 * time.Millisecond)

	// Another program answers at the same address. Nobody knows what became of the call.
	old := e.server
	fresh := New(Options{Key: e.key, Server: true, Log: silent()})
	fresh.times = quick
	fresh.Handle("hello", func(context.Context, json.RawMessage) (any, error) { return "again", nil })
	e.answers.Store(fresh)
	old.mu.Lock()
	for c := range old.conns {
		c.stop()
	}
	old.mu.Unlock()
	if err := <-result; !errors.Is(err, ErrLost) {
		t.Errorf("error %v", err)
	}
	<-stream.Done()
	var got string
	waitFor(t, "the new end", func() bool { return e.client.Call(context.Background(), "hello", nil, &got) == nil && got == "again" })
	if replaced.Load() != 1 || connected.Load() < 2 {
		t.Errorf("replaced %d times, connected %d times", replaced.Load(), connected.Load())
	}
}

func TestAProbeLeavesTheLinkAlone(t *testing.T) {
	// A link stands, whose server would give it up for another client.
	e := newEnds(t)
	var replaced atomic.Int32
	e.server.replaced = func() { replaced.Add(1) }
	if s := e.server.Status(); s != (Status{}) {
		t.Errorf("status %+v before the first connection", s)
	}
	e.dial(2, "ws://"+e.address())
	waitFor(t, "connections", func() bool { return e.server.Status().Connections == 2 && e.client.Status().Connections == 2 })
	if s := e.client.Status(); s.Delay <= 0 || s.Delay > time.Second {
		t.Errorf("status %+v", s)
	}

	// The server is there and has the key.
	if err := Probe(context.Background(), e.key, "ws://"+e.address()); err != nil {
		t.Error(err)
	}
	waitFor(t, "the end of the probe", func() bool {
		e.server.mu.Lock()
		defer e.server.mu.Unlock()
		return len(e.server.conns) == 2 && len(e.server.greeted) == 0
	})
	if replaced.Load() != 0 || e.client.Status().Connections != 2 {
		t.Errorf("replaced %d times, status %+v", replaced.Load(), e.client.Status())
	}

	// Another key, something else that answers, and nobody at all. The errors do not have the address.
	other := httptest.NewServer(http.NotFoundHandler())
	defer other.Close()
	gone := httptest.NewServer(nil)
	gone.Close()
	for name, test := range map[string]struct {
		key     Key
		address string
	}{"key": {NewKey(), e.http.URL}, "answer": {e.key, other.URL}, "nobody": {e.key, gone.URL}} {
		err := Probe(context.Background(), test.key, strings.Replace(test.address, "http", "ws", 1)+"/secret-path")
		if err == nil || strings.Contains(err.Error(), "secret-path") {
			t.Errorf("%s: error %v", name, err)
		}
	}
	if Host("wss://server.example.com/secret-path") != "server.example.com" {
		t.Error("the host of an address is wrong")
	}
}

func TestOnlyWithTheKey(t *testing.T) {
	e := newEnds(t)
	e.client = New(Options{Key: NewKey(), Log: silent()})
	e.client.times = quick
	e.dial(1, "ws://"+e.address())
	time.Sleep(200 * time.Millisecond)
	if e.client.Up() || e.server.Up() {
		t.Error("joined with another key")
	}

	// A browser or a scanner learns nothing.
	response, err := http.Get(e.http.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNotFound {
		t.Errorf("status %d", response.StatusCode)
	}
}

func TestARecordingIsWorthNothing(t *testing.T) {
	// Someone on the way plays back to the server everything the client once sent.
	e := newEnds(t)
	var ran atomic.Int32
	e.server.Handle("send", func(context.Context, json.RawMessage) (any, error) { return ran.Add(1), nil })
	recorder, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer recorder.Close()
	var mu sync.Mutex
	var recording []byte
	go func() {
		for {
			in, err := recorder.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", e.address())
			if err != nil {
				return
			}
			go io.Copy(in, out)
			go func() {
				buffer := make([]byte, 4096)
				for {
					n, err := in.Read(buffer)
					if err != nil {
						out.Close()
						return
					}
					mu.Lock()
					recording = append(recording, buffer[:n]...)
					mu.Unlock()
					_, _ = out.Write(buffer[:n])
				}
			}()
		}
	}()
	e.dial(1, "ws://"+recorder.Addr().String())
	waitFor(t, "a connection", e.client.Up)
	if err := e.client.Call(context.Background(), "send", nil, nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	replay := append([]byte(nil), recording...)
	mu.Unlock()

	// To the same program it runs nothing twice, and to one that was started again nothing at all.
	play := func() {
		out, err := net.Dial("tcp", e.address())
		if err != nil {
			t.Fatal(err)
		}
		defer out.Close()
		_, _ = out.Write(replay)
		time.Sleep(100 * time.Millisecond)
	}
	play()
	if ran.Load() != 1 {
		t.Errorf("ran %d times", ran.Load())
	}
	fresh := New(Options{Key: e.key, Server: true, Log: silent()})
	fresh.times = quick
	fresh.Handle("send", func(context.Context, json.RawMessage) (any, error) { return ran.Add(1), nil })
	e.answers.Store(fresh)
	play()
	if ran.Load() != 1 || fresh.Up() {
		t.Errorf("after a restart ran %d times, up %t", ran.Load(), fresh.Up())
	}
}

func TestOldResultsAreForgotten(t *testing.T) {
	e := newEnds(t)
	e.server.times.remember = 50 * time.Millisecond
	release := make(chan struct{})
	e.server.Handle("hold", func(context.Context, json.RawMessage) (any, error) { <-release; return nil, nil })
	e.server.Handle("quick", func(context.Context, json.RawMessage) (any, error) { return nil, nil })
	e.dial(1, "ws://"+e.address())
	waitFor(t, "a connection", func() bool { return e.client.Up() && e.server.Up() })
	call := func(method string) {
		if err := e.client.Call(context.Background(), method, nil, nil); err != nil {
			t.Error(err)
		}
	}
	for range 5 {
		call("quick")
	}
	held := make(chan struct{})
	go func() { call("hold"); close(held) }()
	time.Sleep(100 * time.Millisecond)
	call("quick")

	// What still runs is kept, and what came before it is known to be over.
	s, _ := e.server.current()
	s.mu.Lock()
	kept, floor := len(s.served), s.floor
	s.mu.Unlock()
	if kept != 2 || floor != 5 {
		t.Errorf("%d kept above %d", kept, floor)
	}
	close(release)
	<-held

	// A call from before is not run again.
	c, _ := e.client.current()
	c.mu.Lock()
	c.next = 2
	c.mu.Unlock()
	if err := e.client.Call(context.Background(), "quick", nil, nil); !errors.Is(err, ErrLost) {
		t.Errorf("error %v", err)
	}
}

// say sends packets numbered in their content, one every pace, and returns when they are sent.
func say(stream *Stream, count int, pace time.Duration) {
	for i := range count {
		stream.Send([]byte{byte(i >> 8), byte(i)})
		time.Sleep(pace)
	}
}

func TestSoundSurvivesAStall(t *testing.T) {
	e := newEnds(t)
	way := newPath(t, e.address())
	e.dial(3, way.url)
	waitFor(t, "connections", func() bool { return usable(e.client) == 3 && usable(e.server) == 3 })
	from, to := e.client.Stream("7"), e.server.Stream("7")
	defer from.Close()

	// One connection after the other stalls for far longer than a pause in speech.
	go func() {
		for _, one := range way.all() {
			one.stalled.Store(true)
			time.Sleep(200 * time.Millisecond)
			one.stalled.Store(false)
		}
	}()
	const count = 400
	sent := make(chan struct{})
	go func() { say(from, count, 2*time.Millisecond); close(sent) }()
	longest, last, next := time.Duration(0), time.Now(), 0
	for next < count {
		select {
		case p := <-to.Receive():
			longest, last = max(longest, time.Since(last)), time.Now()
			if got := int(p.Opus[0])<<8 | int(p.Opus[1]); got != int(p.Sequence) {
				t.Fatalf("packet %d holds %d", p.Sequence, got)
			}
			next++
		case <-time.After(time.Second):
			t.Fatalf("%d of %d packets", next, count)
		}
	}
	if longest > 80*time.Millisecond {
		t.Errorf("silent for %v", longest)
	}
	<-sent
	waitFor(t, "the copies", func() bool { return to.Stats().Repeated > count/2 })
	if stats := to.Stats(); stats.Received != count || len(stats.First) < 2 {
		t.Errorf("stats %+v", stats)
	}

	// After the end nothing is left.
	to.Close()
	say(from, 1, 0)
	if len(to.Receive()) != 0 {
		t.Error("sound after the end")
	}
}

func TestSoundFromLongAgoIsLeftOut(t *testing.T) {
	// A connection that was stuck for many seconds brings its copies of everything sent meanwhile.
	e := newEnds(t)
	e.client.times.busyPatience, e.server.times.busyPatience = 10*time.Second, 10*time.Second
	way := newPath(t, e.address())
	e.dial(2, way.url)
	waitFor(t, "connections", func() bool { return usable(e.client) == 2 && usable(e.server) == 2 })
	from, to := e.client.Stream("7"), e.server.Stream("7")
	defer from.Close()
	defer to.Close()
	stuck := way.all()[1]
	stuck.stalled.Store(true)
	const count = 600
	go say(from, count, 500*time.Microsecond)
	last := -1
	for received := 0; received < count; received++ {
		select {
		case p := <-to.Receive():
			last = int(p.Sequence)
		case <-time.After(2 * time.Second):
			t.Fatalf("%d of %d packets", received, count)
		}
	}
	stuck.stalled.Store(false)

	// None of them is taken for new sound, which would throw the playback back to it.
	waitFor(t, "the old copies", func() bool { return to.Stats().Repeated+to.Stats().Received >= 2*count })
	if stats := to.Stats(); last != count-1 || len(to.Receive()) != 0 || stats.Received != count {
		t.Errorf("last %d, %d more packets, stats %+v", last, len(to.Receive()), stats)
	}
}

func TestThePoolLooksForBetterConnections(t *testing.T) {
	// The first connections were given slow routes; later ones are fast.
	e := newEnds(t)
	e.client.times.rotate = 300 * time.Millisecond
	way := newSlowPath(t, e.address(), func(n int) time.Duration {
		if n < 2 {
			return 60 * time.Millisecond
		}
		return time.Millisecond
	})
	other := newPath(t, e.address())
	e.dial(4, way.url, other.url)
	slow := func() int {
		count := 0
		for _, c := range e.client.along(way.url) {
			if c.recent() > 40*time.Millisecond {
				count++
			}
		}
		return count
	}
	waitFor(t, "four connections, two each way", func() bool {
		return usable(e.client) == 4 && len(e.client.along(way.url)) == 2 && len(e.client.along(other.url)) == 2
	})
	if slow() != 2 {
		t.Fatalf("%d slow connections at the start", slow())
	}
	waitFor(t, "only fast connections", func() bool { return slow() == 0 && usable(e.client) >= 4 })

	// During a call none is given up for a better one.
	stream := e.client.Stream("1")
	time.Sleep(100 * time.Millisecond)
	before := len(way.all()) + len(other.all())
	time.Sleep(700 * time.Millisecond)
	if after := len(way.all()) + len(other.all()); after != before {
		t.Errorf("%d new connections during a call", after-before)
	}

	// But one that died is replaced.
	e.client.along(way.url)[0].stop()
	waitFor(t, "a replacement", func() bool { return len(way.all())+len(other.all()) > before && usable(e.client) >= 4 })
	stream.Close()
}

func TestAStalledConnectionIsReplaced(t *testing.T) {
	e := newEnds(t)
	way := newPath(t, e.address())
	e.dial(2, way.url)
	waitFor(t, "connections", func() bool { return usable(e.client) == 2 })
	way.all()[0].stalled.Store(true)
	waitFor(t, "a replacement", func() bool { return len(way.all()) == 3 && usable(e.client) == 2 })
}

func TestEveryConnectionIsTold(t *testing.T) {
	// The others may be dead without anybody having noticed yet, so what waits for the link must not count on them.
	e := newEnds(t)
	var connected atomic.Int32
	e.client.connected = func() { connected.Add(1) }
	e.dial(3, "ws://"+e.address())
	waitFor(t, "connections", func() bool { return usable(e.client) == 3 })
	waitFor(t, "the calls", func() bool { return connected.Load() >= 3 })
}

func TestAConnectionBesideADeadOneIsTold(t *testing.T) {
	// The first connection is stuck, which takes a while to notice, when the second comes into use.
	e := newEnds(t)
	e.client.times.idlePatience, e.server.times.idlePatience = 10*time.Second, 10*time.Second
	var connected atomic.Int32
	e.client.connected = func() { connected.Add(1) }
	stuck, good := newPath(t, e.address()), newPath(t, e.address())
	e.dial(1, stuck.url)
	waitFor(t, "the first", func() bool { return connected.Load() == 1 })
	stuck.all()[0].stalled.Store(true)
	e.dial(1, good.url)
	waitFor(t, "the second", func() bool { return connected.Load() == 2 })
}

func TestConnectionsThatDieTogetherAreOneFailure(t *testing.T) {
	// Young connections are not made again at once. How many of them there were must not make the wait longer.
	e := newEnds(t)
	e.client.times.retry, e.client.times.retryMax = 100*time.Millisecond, 10*time.Second
	way := newPath(t, e.address())
	e.dial(6, way.url)
	waitFor(t, "connections", func() bool { return usable(e.client) == 6 })
	begun := time.Now()
	for _, one := range way.all() {
		one.close()
	}
	waitFor(t, "the loss", func() bool { return usable(e.client) == 0 })
	waitFor(t, "new connections", func() bool { return usable(e.client) == 6 })
	if took := time.Since(begun); took > time.Second {
		t.Errorf("back after %v", took)
	}
}

func TestAWayThatDoesNotWorkIsTriedLessAndLess(t *testing.T) {
	e := newEnds(t)
	good, bad := newPath(t, e.address()), newPath(t, e.address())
	var tried atomic.Int32
	bad.refuse.Store(true)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			tried.Add(1)
			c.Close()
		}
	}()
	e.client.times.retryMax = 200 * time.Millisecond
	e.dial(2, good.url, "ws://"+listener.Addr().String())
	waitFor(t, "the good way", e.client.Up)
	time.Sleep(500 * time.Millisecond)
	if n := tried.Load(); n < 3 || n > 8 {
		t.Errorf("tried %d times in half a second", n)
	}
}

func TestKeys(t *testing.T) {
	key := NewKey()
	if got, err := ParseKey(" " + key.String() + "\n"); err != nil || got != key {
		t.Errorf("error %v", err)
	}
	for _, text := range []string{"", "secret-text", key.String()[:20]} {
		if _, err := ParseKey(text); err == nil || (text != "" && strings.Contains(err.Error(), text)) {
			t.Errorf("%q: error %v", text, err)
		}
	}
}
