package link

import (
	"encoding/binary"
	"hash/fnv"
	"sync"

	"github.com/samuelncui/djisimbox/internal/jitter"
)

// Stream is the sound of one call, both ways.
type Stream struct {
	session *session
	id      uint32
	in      chan jitter.Packet

	mu     sync.Mutex
	number uint16
	// seen holds the last numbers that came, each at its place modulo the size, plus one, and newest is the
	// highest of them. Whatever is too old to have a place was played or given up long ago.
	seen   [256]uint32
	newest uint16
	stats  StreamStats
}

// StreamStats tells how the connections carried a stream.
type StreamStats struct {
	// Received packets came for the first time, and Repeated came again on another connection, or far too late.
	Received, Repeated int64
	// First counts for each connection how many packets it brought before any other.
	First map[int]int64
}

// Stream begins to receive the sound that has the given name, which both ends use for the same sound. It returns nil
// when there is no session.
func (p *Peer) Stream(name string) *Stream {
	s, _ := p.current()
	if s == nil {
		return nil
	}
	// The packets carry a short hash of the name: there are only ever a few sounds at a time.
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(name))
	id := hash.Sum32()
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
	s.session.send(append(message, opus...))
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
	ahead := int16(number - stream.newest)
	repeated := *place == uint32(number)+1 || stream.stats.Received > 0 && int(ahead) <= -len(stream.seen)
	if repeated {
		stream.stats.Repeated++
	} else {
		*place = uint32(number) + 1
		if stream.stats.Received == 0 || ahead > 0 {
			stream.newest = number
		}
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
