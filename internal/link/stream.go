package link

import (
	"encoding/binary"
	"sync"

	"github.com/samuelncui/djisimbox/internal/jitter"
)

// copies is on how many connections sound and results are sent. The first copy to come counts, so a connection
// that stalls does no harm as long as another does not stall at the same moment.
const copies = 2

// Stream is the sound of one call, both ways.
type Stream struct {
	session *session
	id      uint32
	in      chan jitter.Packet

	mu     sync.Mutex
	number uint16
	// seen holds the last numbers that came, each at its place modulo the size, plus one.
	seen  [256]uint32
	stats StreamStats
}

// StreamStats tells how the connections carried a stream.
type StreamStats struct {
	// Received packets came for the first time, and Repeated came again on another connection.
	Received, Repeated int64
	// First counts for each connection how many packets it brought before any other.
	First map[int]int64
}

// Stream begins to receive the sound that has the given ID, which both ends agreed on by a call. It returns nil
// when there is no session.
func (p *Peer) Stream(id uint32) *Stream {
	s, _ := p.current()
	if s == nil {
		return nil
	}
	stream := &Stream{session: s, id: id, in: make(chan jitter.Packet, 64), stats: StreamStats{First: map[int]int64{}}}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.streams[id] = stream
	return stream
}

// Receive carries the packets, each once, in the order they came.
func (s *Stream) Receive() <-chan jitter.Packet { return s.in }

// Done closes when the other end was started again, after which nothing comes any more.
func (s *Stream) Done() <-chan struct{} { return s.session.ctx.Done() }

// Send sends the next 20 ms Opus packet.
func (s *Stream) Send(opus []byte) {
	s.mu.Lock()
	message := binary.BigEndian.AppendUint32([]byte{kindSound}, s.id)
	message = binary.BigEndian.AppendUint16(message, s.number)
	s.number++
	s.mu.Unlock()
	message = append(message, opus...)
	for _, c := range spread(s.session.peer.best(s.session)) {
		c.send(message)
	}
}

// spread picks the connections for the copies out of those given, the best first. The second goes another way than
// the first when there is one that is not much worse, because ways tend to fail as a whole.
func spread(conns []*conn) []*conn {
	if len(conns) <= copies {
		return conns
	}
	for _, c := range conns[1:] {
		if c.url != conns[0].url && c.recent() < 2*conns[1].recent() {
			return []*conn{conns[0], c}
		}
	}
	return conns[:copies]
}

// Close ends the stream at this end.
func (s *Stream) Close() {
	s.session.mu.Lock()
	defer s.session.mu.Unlock()
	if s.session.streams[s.id] == s {
		delete(s.session.streams, s.id)
	}
}

// Stats tells how the connections did.
func (s *Stream) Stats() StreamStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	stats := s.stats
	stats.First = map[int]int64{}
	for number, count := range s.stats.First {
		stats.First[number] = count
	}
	return stats
}

// sound takes a packet from one of the connections.
func (s *session) sound(c *conn, id uint32, number uint16, opus []byte) {
	s.mu.Lock()
	stream := s.streams[id]
	s.mu.Unlock()
	if stream == nil {
		return
	}

	stream.mu.Lock()
	place := &stream.seen[number%uint16(len(stream.seen))]
	repeated := *place == uint32(number)+1
	*place = uint32(number) + 1
	if repeated {
		stream.stats.Repeated++
	} else {
		stream.stats.Received++
		stream.stats.First[c.number]++
	}
	stream.mu.Unlock()
	if repeated {
		return
	}
	select {
	case stream.in <- jitter.Packet{Sequence: number, Opus: opus}:
	default: // Nobody listens; sound does not wait.
	}
}
