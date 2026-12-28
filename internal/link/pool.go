package link

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/coder/websocket"
)

// ServeHTTP takes a connection of the other end. Anything else gets the answer of a server that knows nothing.
func (p *Peer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Upgrade") == "" {
		http.NotFound(w, r)
		return
	}
	socket, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	c := &conn{peer: p, socket: socket, out: make(chan []byte, queued)}
	if err := c.run(r.Context()); err != nil {
		p.log.Debug("link connection ended", "connection", c.number, "error", err)
	}
}

// Host is what may be shown of an address: the rest of it can be a secret, and a relay may count on that.
func Host(address string) string {
	u, err := url.Parse(address)
	if err != nil {
		return ""
	}
	return u.Host
}

// Probe reports whether the server with this key is at an address. The server hears a greeting and nothing else, so
// the end that it is linked to stays that.
func Probe(ctx context.Context, key Key, address string) error {
	p := New(Options{Key: key, Log: slog.New(slog.DiscardHandler)})
	ctx, cancel := context.WithTimeout(ctx, p.times.connect)
	defer cancel()
	socket, err := dial(ctx, address)
	if err != nil {
		return err
	}
	defer socket.CloseNow()
	return (&conn{peer: p, socket: socket}).greet(ctx)
}

// dial opens a connection. Its error does not have the address, which the client of the standard library quotes.
func dial(ctx context.Context, address string) (*websocket.Conn, error) {
	socket, response, err := websocket.Dial(ctx, address, nil)
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	var failure *url.Error
	if errors.As(err, &failure) {
		return nil, failure.Err
	}
	return socket, err
}

// queued is how many messages may wait for a connection, about a second of sound.
const queued = 64

// way is one of the addresses that lead to the other end, with what the pool knows about it.
type way struct {
	url string
	// share is how many connections go this way, and dialing how many are being made.
	share, dialing int
	// failures in a row delay the next dial until next.
	failures int
	next     time.Time
	// trying is set while one connection more than the share is up, to see which of them is the worst.
	trying bool
}

// Dial keeps size connections up, spread over urls, until ctx ends. From time to time it makes one more and gives
// up the worst of those that go the same way: how fast a connection is depends on the route it was given when it
// was made, and stays so. During a call it only replaces connections that died.
func (p *Peer) Dial(ctx context.Context, urls []string, size int) {
	ways := make([]*way, 0, len(urls))
	for i, url := range urls {
		share := size / len(urls)
		if i < size%len(urls) {
			share++
		}
		ways = append(ways, &way{url: url, share: max(share, 1)})
	}

	// One goroutine keeps the books; the connections report back to it.
	type outcome struct {
		w *way
		// up says that a connection stands; otherwise it has ended, after lived, which is 0 when it never stood.
		up    bool
		lived time.Duration
		err   error
	}
	outcomes := make(chan outcome)
	running := 0
	tick := time.NewTicker(p.times.busyPing)
	defer tick.Stop()
	rotate, turn := time.Now().Add(p.times.rotate), 0
	for {
		now := time.Now()
		for _, w := range ways {
			conns := p.along(w.url)
			want := w.share
			if w.trying {
				want++
			}
			for len(conns)+w.dialing < want && !now.Before(w.next) {
				w.dialing++
				running++
				go func() {
					lived, err := p.connect(ctx, w.url, func() { outcomes <- outcome{w: w, up: true} })
					outcomes <- outcome{w: w, lived: lived, err: err}
				}()
			}
			if w.trying && len(conns) > w.share && !p.busy() && now.Sub(conns[len(conns)-1].opened) >= p.times.trial {
				worst := slices.MaxFunc(conns, func(a, b *conn) int { return int(min(a.recent(), time.Hour) - min(b.recent(), time.Hour)) })
				p.log.Debug("link connection replaced", "connection", worst.number, "delay_ms", worst.recent().Milliseconds())
				worst.stop()
				w.trying = false
			}
		}
		if !now.Before(rotate) && !p.busy() {
			ways[turn%len(ways)].trying = true
			turn++
			rotate = now.Add(p.times.rotate)
		}

		select {
		case <-ctx.Done():
			for running > 0 {
				if o := <-outcomes; !o.up {
					running--
				}
			}
			return
		case o := <-outcomes:
			if o.up {
				o.w.dialing--
				continue
			}
			running--
			if o.lived == 0 {
				o.w.dialing--
			}
			if o.lived >= p.times.retryMax {
				o.w.failures = 0
				continue // It did its work; make the next at once.
			}
			if time.Now().Before(o.w.next) {
				continue // It went down together with another, which is being waited for already.
			}
			o.w.next = time.Now().Add(min(p.times.retry<<min(o.w.failures, 10), p.times.retryMax))
			if o.w.failures == 0 {
				p.log.Warn("link not connected; trying again", "address", Host(o.w.url), "error", o.err)
			}
			o.w.failures++
		case <-tick.C:
		}
	}
}

// along returns the connections made to url, the oldest first.
func (p *Peer) along(url string) []*conn {
	p.mu.Lock()
	defer p.mu.Unlock()
	conns := slices.DeleteFunc(p.list(), func(c *conn) bool { return c.url != url })
	slices.SortFunc(conns, func(a, b *conn) int { return a.number - b.number })
	return conns
}

// connect makes one connection to an address and serves it. up is called once it stands. It returns for how long it stood, and
// why it ended or never did.
func (p *Peer) connect(ctx context.Context, address string, up func()) (time.Duration, error) {
	dialCtx, cancel := context.WithTimeout(ctx, p.times.connect)
	socket, err := dial(dialCtx, address)
	cancel()
	if err != nil {
		return 0, err
	}
	var since time.Time
	c := &conn{peer: p, socket: socket, url: address, out: make(chan []byte, queued), up: func() { since = time.Now(); up() }}
	err = c.run(ctx)
	if since.IsZero() {
		return 0, err
	}
	p.log.Debug("link connection ended", "connection", c.number, "address", Host(address), "error", err)
	return time.Since(since), err
}
