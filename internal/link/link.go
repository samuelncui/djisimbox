// Package link joins two ends of the program over a set of WebSocket connections that may be slow, stall or come
// and go. Either end can call methods of the other, and both can carry the sound of calls.
//
// Each end sends everything on all connections. Calls and sound are numbered, so the first copy to come counts and
// the others do not. A connection that stalls does no harm as long as another does not stall at the same moment, and
// there is no choice of a connection that could be wrong, or would have to be agreed on.
package link

import (
	"cmp"
	"context"
	"crypto/cipher"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"
)

var (
	// ErrDown means that there is no connection, and that nothing was sent.
	ErrDown = errors.New("not connected to the other end")
	// ErrLost means that a call was sent and its result is not known.
	ErrLost = errors.New("the connection to the other end was lost during the call")
)

// Handler serves a method. ctx ends when the caller gives up or the session does.
type Handler func(ctx context.Context, params json.RawMessage) (any, error)

// times are the waits of a link, which tests shorten.
type times struct {
	// connect bounds a dial and a greeting.
	connect time.Duration
	// idlePing and busyPing are the pauses between pings, the second while sound is carried; idlePatience and
	// busyPatience are how long a connection may be silent.
	idlePing, busyPing, idlePatience, busyPatience time.Duration
	// retry is the first pause after a failed dial, and retryMax the longest.
	retry, retryMax time.Duration
	// rotate is how often another connection is tried, and trial how long before one of them has to go.
	rotate, trial time.Duration
	// resend is the least wait before a call is sent again, and resendMax the most.
	resend, resendMax time.Duration
	// remember is how long the result of a call is kept for a caller who did not get it.
	remember time.Duration
}

var defaultTimes = times{connect: 10 * time.Second, idlePing: 5 * time.Second, busyPing: 500 * time.Millisecond,
	idlePatience: 20 * time.Second, busyPatience: 5 * time.Second, retry: time.Second, retryMax: 15 * time.Second,
	rotate: 5 * time.Minute, trial: 30 * time.Second, resend: 300 * time.Millisecond, resendMax: 5 * time.Second,
	remember: 10 * time.Minute}

// Options are what an end is made with.
type Options struct {
	Key Key
	// Server is set at the end that takes the connections.
	Server bool
	Log    *slog.Logger
	// Connected is called whenever a connection comes into use, because the others may be dead without anybody having
	// noticed yet, and Replaced when the program at the other end was started again, before calls to the new one are
	// possible. Neither may block.
	Connected, Replaced func()
}

// Peer is one end of a link.
type Peer struct {
	server              bool
	id                  identity
	key                 Key
	greeting            cipher.AEAD
	log                 *slog.Logger
	connected, replaced func()
	times               times

	mu       sync.Mutex
	handlers map[string]Handler
	// session is with the program that runs at the other end now, and greeted are those that said hello but have
	// not proved yet that they are there.
	session *session
	greeted map[identity]*session
	conns   map[*conn]struct{}
	numbers int
	// joined wakes calls that wait for a connection.
	joined chan struct{}
}

// session is everything that belongs to one run of the program at the other end.
type session struct {
	peer       *Peer
	id         identity
	seal, open cipher.AEAD
	// ctx ends when another run of the program takes its place.
	ctx context.Context
	end context.CancelFunc
	// begun closes when it is in use and this end knows of it; calls of the other end wait for that.
	begun chan struct{}

	mu sync.Mutex
	// calls are those of this end that wait for a result, by ID, and next is the last ID given.
	calls map[uint64]*call
	next  uint64
	// served are those of the other end, and floor the ID up to which all are forgotten.
	served  map[uint64]*service
	floor   uint64
	streams map[uint32]*Stream
}

// New makes one end of a link. It does nothing until Dial or ServeHTTP brings connections.
func New(o Options) *Peer {
	p := &Peer{server: o.Server, id: newIdentity(), key: o.Key, greeting: o.Key.cipherFor("greeting"), log: o.Log,
		connected: o.Connected, replaced: o.Replaced, times: defaultTimes, handlers: map[string]Handler{},
		greeted: map[identity]*session{}, conns: map[*conn]struct{}{}, joined: make(chan struct{})}
	return p
}

// Handle serves a method to the other end. Register all before the first connection.
func (p *Peer) Handle(method string, h Handler) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.handlers[method] = h
}

// sessionOf finds or makes the session with the program that calls itself id.
func (p *Peer) sessionOf(id identity) *session {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.session != nil && p.session.id == id {
		return p.session
	}
	if s := p.greeted[id]; s != nil {
		return s
	}

	// Each direction has its own key, so that nothing can be sent back to where it came from.
	client, server := p.id, id
	if p.server {
		client, server = id, p.id
	}
	up, down := p.key.cipherFor("client to server", client, server), p.key.cipherFor("server to client", client, server)
	s := &session{peer: p, id: id, seal: up, open: down, calls: map[uint64]*call{}, served: map[uint64]*service{},
		streams: map[uint32]*Stream{}, begun: make(chan struct{})}
	if p.server {
		s.seal, s.open = down, up
	}
	s.ctx, s.end = context.WithCancel(context.Background())
	p.greeted[id] = s
	return s
}

// maxConns bounds the connections, also those that have only said hello.
const maxConns = 64

func (p *Peer) join(c *conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.conns) >= maxConns {
		return false
	}
	p.numbers++
	c.number = p.numbers
	p.conns[c] = struct{}{}
	return true
}

func (p *Peer) leave(c *conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.conns, c)
	usable := func(other *conn) bool { return other.session == p.session && other.score(time.Now()) != never }
	if c.session == p.session && usable(c) && !slices.ContainsFunc(p.list(), usable) {
		p.log.Warn("link down")
	}
	for id, s := range p.greeted {
		if s == c.session && !slices.ContainsFunc(p.list(), func(other *conn) bool { return other.session == s }) {
			delete(p.greeted, id)
		}
	}
}

// list returns the connections; p.mu is held.
func (p *Peer) list() []*conn {
	conns := make([]*conn, 0, len(p.conns))
	for c := range p.conns {
		conns = append(conns, c)
	}
	return conns
}

// serve takes a connection into use once the program at its other end has proved to be there.
func (p *Peer) serve(c *conn) {
	// A program that was started again takes the place of the one before, whose connections are dead or dying.
	p.mu.Lock()
	previous := p.session
	fresh := previous != c.session
	first := fresh || !slices.ContainsFunc(p.list(), func(other *conn) bool {
		return other != c && other.session == c.session && other.score(time.Now()) != never
	})
	if fresh {
		p.session = c.session
		delete(p.greeted, c.session.id)
		for other := range p.conns {
			if previous != nil && other.session == previous {
				other.stop()
			}
		}
	}
	close(p.joined)
	p.joined = make(chan struct{})
	p.mu.Unlock()

	if fresh && previous != nil {
		previous.end()
		p.log.Info("the other end was started again")
		if p.replaced != nil {
			p.replaced()
		}
	}
	if fresh {
		close(c.session.begun)
	}
	if first {
		p.log.Info("link up", "address", Host(c.url))
	}
	if p.connected != nil {
		p.connected()
	}
}

// best returns the usable connections of a session, the best first.
func (p *Peer) best(s *session) []*conn {
	type scored struct {
		c     *conn
		score time.Duration
	}
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	var usable []scored
	for c := range p.conns {
		if score := c.score(now); c.session == s && score != never {
			usable = append(usable, scored{c, score})
		}
	}
	slices.SortFunc(usable, func(a, b scored) int { return cmp.Or(cmp.Compare(a.score, b.score), a.c.number-b.c.number) })
	conns := make([]*conn, 0, len(usable))
	for _, u := range usable {
		conns = append(conns, u.c)
	}
	return conns
}

// send sends a message on every usable connection, and returns those, the best first.
func (s *session) send(message []byte) []*conn {
	conns := s.peer.best(s)
	for _, c := range conns {
		c.send(message)
	}
	return conns
}

// current returns the session in use, or nil, and a channel that closes when a connection comes into use.
func (p *Peer) current() (*session, <-chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.session, p.joined
}

// Up reports whether the other end can be reached.
func (p *Peer) Up() bool {
	s, _ := p.current()
	return s != nil && len(p.best(s)) > 0
}

// Status is how well the other end can be reached.
type Status struct {
	// Connections is how many can be used now.
	Connections int
	// Delay is the usual round trip on the best of them.
	Delay time.Duration
}

// Status tells how well the other end can be reached now.
func (p *Peer) Status() Status {
	s, _ := p.current()
	if s == nil {
		return Status{}
	}
	conns := p.best(s)
	if len(conns) == 0 {
		return Status{}
	}
	return Status{Connections: len(conns), Delay: conns[0].recent()}
}

// CloseConnections ends all connections; the end that dials makes new ones.
func (p *Peer) CloseConnections() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for c := range p.conns {
		c.stop()
	}
}

// pace is how often to ping, and how long a connection may be silent.
func (p *Peer) pace() (every, patience time.Duration) {
	if p.busy() {
		return p.times.busyPing, p.times.busyPatience
	}
	return p.times.idlePing, p.times.idlePatience
}

// busy reports whether sound is being carried.
func (p *Peer) busy() bool {
	s, _ := p.current()
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.streams) > 0
}
