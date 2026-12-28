package link

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// Kinds of messages, the first byte of each.
const (
	kindPing     = 0 // and an 8-byte token
	kindPong     = 1 // and the token
	kindRequest  = 2 // and a request in JSON
	kindTaken    = 3 // and the 8-byte ID of a request that is being worked on
	kindResponse = 4 // and a response in JSON
	kindCancel   = 5 // and the ID of a request nobody waits for any more
	kindSound    = 6 // and a 4-byte stream, a 2-byte sequence number and an Opus packet
)

// maxMessage bounds one message; the largest is a request with a long SMS.
const maxMessage = 1 << 20

// protocol is raised when an end could misunderstand the other's messages.
const protocol = 1

// hello is the first message on a connection, from each end, sealed with a key of its own.
type hello struct {
	Protocol int      `json:"protocol"`
	Server   bool     `json:"server"`
	ID       identity `json:"id"`
}

// conn is one of the connections between the two ends.
type conn struct {
	peer   *Peer
	socket *websocket.Conn
	// url is where the connection was made to; empty at the end that took it. number tells connections apart in logs.
	url    string
	number int
	opened time.Time
	// out holds sealed messages for the writer.
	out  chan []byte
	stop context.CancelFunc
	// up, if set, is called when the greeting is done.
	up func()

	// session is set once the other end has said hello.
	session *session

	mu sync.Mutex
	// ready is set once a ping was answered, which proves that the other end is there now and has the key.
	ready bool
	// pings are those without an answer, and heard is when anything last came.
	pings map[uint64]time.Time
	token uint64
	heard time.Time
	// delay and wobble are the smoothed round-trip time and its deviation.
	delay, wobble time.Duration
}

// never is the score of a connection that cannot be used.
const never = time.Duration(math.MaxInt64)

// score tells how good the connection is now, lower being better: about the longest a round trip takes. While a
// ping has no answer it grows with the waiting, so a connection that stalls falls behind at once.
func (c *conn) score(now time.Time) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.ready {
		return never
	}
	score := c.delay + 2*c.wobble
	for _, sent := range c.pings {
		score = max(score, now.Sub(sent))
	}
	return score
}

// recent is the usual round trip, or never. Unlike score it does not notice a stall.
func (c *conn) recent() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.ready {
		return never
	}
	return c.delay + 2*c.wobble
}

// silent is how long nothing has come.
func (c *conn) silent(now time.Time) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return now.Sub(c.heard)
}

// send seals a message and hands it to the writer; false means that too much is waiting already.
func (c *conn) send(message []byte) bool {
	select {
	case c.out <- c.session.seal.Seal(nil, nil, message, nil):
		return true
	default:
		return false
	}
}

// run serves the connection until it fails or ctx ends.
func (c *conn) run(ctx context.Context) error {
	ctx, c.stop = context.WithCancel(ctx)
	defer c.stop()
	defer c.socket.CloseNow()
	c.socket.SetReadLimit(maxMessage)
	c.mu.Lock()
	c.opened, c.heard, c.pings = time.Now(), time.Now(), map[uint64]time.Time{}
	c.mu.Unlock()

	// Say hello and hear it; without the key neither is possible.
	if err := c.greet(ctx); err != nil {
		return err
	}
	if !c.peer.join(c) {
		return errors.New("too many connections")
	}
	defer c.peer.leave(c)
	if c.up != nil {
		c.up()
	}

	// Read here, and write and measure alongside, until one of them fails.
	failed := make(chan error, 3)
	go func() { failed <- c.write(ctx) }()
	go func() { failed <- c.measure(ctx) }()
	go func() { failed <- c.read(ctx) }()
	return <-failed
}

func (c *conn) greet(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.peer.times.connect)
	defer cancel()
	p := c.peer
	mine, err := json.Marshal(hello{Protocol: protocol, Server: p.server, ID: p.id})
	if err != nil {
		return err
	}
	if err := c.socket.Write(ctx, websocket.MessageBinary, p.greeting.Seal(nil, nil, mine, nil)); err != nil {
		return err
	}
	_, data, err := c.socket.Read(ctx)
	if err != nil {
		return err
	}
	data, err = p.greeting.Open(nil, nil, data, nil)
	if err != nil {
		return errors.New("the other end has another key")
	}
	var theirs hello
	if err := json.Unmarshal(data, &theirs); err != nil {
		return errors.New("the other end's greeting could not be read")
	}
	if theirs.Protocol != protocol {
		return fmt.Errorf("the other end speaks version %d of the link, this one %d; use the same release at both ends", theirs.Protocol, protocol)
	}
	if theirs.Server == p.server {
		return errors.New("both ends are the same side of the link")
	}
	c.session = p.sessionOf(theirs.ID)
	return nil
}

func (c *conn) write(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case message := <-c.out:
			if err := c.socket.Write(ctx, websocket.MessageBinary, message); err != nil {
				return err
			}
		}
	}
}

// measure pings, often while there is sound to carry, and gives up a connection on which nothing comes any more.
func (c *conn) measure(ctx context.Context) error {
	for {
		c.mu.Lock()
		c.token++
		c.pings[c.token] = time.Now()
		ping := binary.BigEndian.AppendUint64([]byte{kindPing}, c.token)
		c.mu.Unlock()
		c.send(ping)

		// Wake up often enough to notice that a call has begun.
		every, patience := c.peer.pace()
		for waited := time.Duration(0); waited < every; waited += c.peer.times.busyPing {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(min(c.peer.times.busyPing, every)):
			}
			if every, patience = c.peer.pace(); c.silent(time.Now()) > patience {
				return errors.New("nothing came for too long")
			}
		}
	}
}

func (c *conn) read(ctx context.Context) error {
	for {
		_, data, err := c.socket.Read(ctx)
		if err != nil {
			return err
		}
		message, err := c.session.open.Open(nil, nil, data, nil)
		if err != nil || len(message) == 0 {
			return errors.New("a message could not be opened")
		}
		c.mu.Lock()
		c.heard = time.Now()
		c.mu.Unlock()
		c.take(message[0], message[1:])
	}
}

// take acts on one message. It must not block: everything else on the connection waits for it.
func (c *conn) take(kind byte, body []byte) {
	// A connection serves only once it is known that nobody plays back a recording of an earlier one.
	switch kind {
	case kindPing:
		c.send(append([]byte{kindPong}, body...))
		return
	case kindPong:
		if len(body) == 8 {
			c.pong(binary.BigEndian.Uint64(body))
		}
		return
	}
	c.mu.Lock()
	ready := c.ready
	c.mu.Unlock()
	if !ready {
		return
	}

	switch kind {
	case kindRequest:
		c.session.request(c, body)
	case kindTaken:
		if len(body) == 8 {
			c.session.taken(binary.BigEndian.Uint64(body))
		}
	case kindResponse:
		c.session.response(body)
	case kindCancel:
		if len(body) == 8 {
			c.session.cancel(binary.BigEndian.Uint64(body))
		}
	case kindSound:
		if len(body) > 6 {
			c.session.sound(c, binary.BigEndian.Uint32(body), binary.BigEndian.Uint16(body[4:]), body[6:])
		}
	}
}

// pong takes the answer to a ping. Those sent before it are answered with it: the connection keeps the order.
func (c *conn) pong(token uint64) {
	c.mu.Lock()
	sent, known := c.pings[token]
	if !known {
		c.mu.Unlock()
		return
	}
	for t := range c.pings {
		if t <= token {
			delete(c.pings, t)
		}
	}

	// Smooth as TCP does (RFC 6298).
	took := time.Since(sent)
	if c.ready {
		c.wobble += ((took - c.delay).Abs() - c.wobble) / 4
		c.delay += (took - c.delay) / 8
	} else {
		c.delay, c.wobble = took, took/4
	}
	first := !c.ready
	c.ready = true
	c.mu.Unlock()
	if first {
		c.peer.serve(c)
	}
}
