package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"sync"
	"time"

	"github.com/tphakala/go-opus/opus"

	"github.com/samuelncui/djisimbox/internal/jitter"
	"github.com/samuelncui/djisimbox/internal/link"
	"github.com/samuelncui/djisimbox/internal/simbox"
	"github.com/samuelncui/djisimbox/internal/voice"
)

// Server is the simbox.Box of another machine.
type Server struct {
	link *link.Peer
	log  *slog.Logger
	// patience is how long the link may be down before the calls count as over; tests shorten it.
	patience time.Duration
	// ready closes once watcher is set.
	ready   chan struct{}
	watcher simbox.Watcher
	// releases and hangUps are those that the modem side has not heard of yet.
	releases, hangUps simbox.Outbox[string]

	// telling keeps the states in order. latest is the number of the last one of this run of the modem side, and lost
	// is set while the watcher believes that the link is down.
	telling sync.Mutex
	latest  uint64
	lost    bool

	mu sync.Mutex
	// active are the calls that have sound, and sounds those whose sound is in use.
	active map[string]bool
	sounds map[string]*sound
	// released has when the modem side heard of a release, zero before that. It is kept for a while, because the same
	// notice can still be on its way here once more.
	released map[string]time.Time
}

// keepReleased is longer than a notice can be on its way, which offerTimeout bounds.
const keepReleased = time.Minute

// NewServer makes the server for the modem side that has the same key. ServeHTTP takes its connections.
func NewServer(key link.Key, logger *slog.Logger) *Server {
	s := &Server{log: logger, patience: defaultPatience, ready: make(chan struct{}), sounds: map[string]*sound{}, released: map[string]time.Time{}}
	s.releases.Offer, s.hangUps.Offer = s.release, s.hangUp
	s.link = link.New(link.Options{Key: key, Server: true, Log: logger, Replaced: s.replaced,
		Connected: func() { s.releases.Retry(); s.hangUps.Retry() }})
	s.link.Handle(methodState, s.state)
	s.link.Handle(methodNotice, s.notice)
	return s
}

// LinkStatus tells how well the machine with the modems can be reached.
func (s *Server) LinkStatus() link.Status { return s.link.Status() }

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.link.ServeHTTP(w, r) }

// Run tells the watcher what the modem side tells, until ctx ends.
func (s *Server) Run(ctx context.Context, w simbox.Watcher) error {
	s.watcher = w
	close(s.ready)
	var tasks sync.WaitGroup
	defer tasks.Wait()
	tasks.Go(func() { s.releases.Run(ctx) })
	tasks.Go(func() { s.hangUps.Run(ctx) })

	// Nobody else notices that no more states come.
	ticker := time.NewTicker(s.patience / 5)
	defer ticker.Stop()
	reached := time.Now()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		if s.link.Up() {
			reached = time.Now()
		} else if time.Since(reached) > s.patience {
			s.unreachable()
		}
	}
}

// replaced prepares for the states of a modem side that was started again, which counts them from the beginning.
func (s *Server) replaced() {
	s.telling.Lock()
	defer s.telling.Unlock()
	s.latest = 0
}

func (s *Server) unreachable() {
	s.telling.Lock()
	defer s.telling.Unlock()
	if !s.lost && !s.link.Up() {
		s.lost = true
		s.tell(simbox.State{Problem: simbox.ProblemLink, SIMs: []simbox.SIM{}, Calls: []simbox.Call{}})
	}
}

func (s *Server) state(ctx context.Context, params json.RawMessage) (any, error) {
	var state numbered
	if err := json.Unmarshal(params, &state); err != nil {
		return nil, err
	}
	select {
	case <-s.ready:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	s.telling.Lock()
	defer s.telling.Unlock()
	if ctx.Err() == nil && state.Number > s.latest {
		s.latest, s.lost = state.Number, false
		s.tell(state.State)
	}
	return nil, nil
}

// tell passes a state on, and ends the sound of the calls that are over; s.telling is held.
func (s *Server) tell(state simbox.State) {
	active := map[string]bool{}
	for _, call := range state.Calls {
		if call.State == simbox.Active {
			active[call.ID] = true
		}
	}
	var over []*sound
	s.mu.Lock()
	s.active = active
	for id, sound := range s.sounds {
		if !active[id] {
			delete(s.sounds, id)
			over = append(over, sound)
		}
	}
	s.mu.Unlock()
	s.watcher.State(state)
	for _, sound := range over {
		sound.close()
	}
}

func (s *Server) notice(ctx context.Context, params json.RawMessage) (any, error) {
	var notice simbox.Notice
	if err := json.Unmarshal(params, &notice); err != nil {
		return nil, err
	}
	select {
	case <-s.ready:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	s.mu.Lock()
	_, released := s.released[notice.ID]
	s.mu.Unlock()
	if released {
		s.Release(notice.ID) // The modem side does not know of it, or not any more.
		return nil, nil
	}
	return nil, s.watcher.Notice(ctx, notice)
}

// Release lets the modem side forget a notice, as soon as it can be reached.
func (s *Server) Release(id string) {
	s.mu.Lock()
	s.released[id] = time.Time{}
	s.mu.Unlock()
	s.releases.Put(id, id)
}

func (s *Server) release(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, offerTimeout)
	defer cancel()
	if err := s.link.Call(ctx, methodRelease, id, nil); err != nil {
		return err
	}
	s.releases.Remove(id)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.released[id] = time.Now()
	maps.DeleteFunc(s.released, func(_ string, at time.Time) bool { return !at.IsZero() && time.Since(at) > keepReleased })
	return nil
}

// ask calls a method of the modem side within the time that such a thing may take.
func (s *Server) ask(ctx context.Context, method string, params any) error {
	ctx, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()
	return arrived(s.link.Call(ctx, method, params, nil))
}

// Send sends an SMS. The modem bounds that itself.
func (s *Server) Send(ctx context.Context, sms simbox.SMS) error {
	// When the result gets lost, the SMS may have been sent.
	err := s.link.Call(ctx, methodSend, sms, nil)
	var failure *link.Error
	if err != nil && !errors.Is(err, link.ErrDown) && !errors.As(err, &failure) {
		return fmt.Errorf("%w: %w", simbox.ErrOutcomeUnknown, err)
	}
	return arrived(err)
}

// Dial places a call.
func (s *Server) Dial(ctx context.Context, call simbox.Call) error {
	return s.ask(ctx, methodDial, call)
}

// Answer takes a ringing call.
func (s *Server) Answer(ctx context.Context, call string) error {
	return s.ask(ctx, methodAnswer, call)
}

// HangUp ends a call. Here it is over at once. When the modem side cannot be reached, it hears of it later: after a
// short break the call would otherwise go on there.
func (s *Server) HangUp(ctx context.Context, call string) error {
	s.mu.Lock()
	sound := s.sounds[call]
	delete(s.sounds, call)
	delete(s.active, call)
	s.mu.Unlock()
	if sound != nil {
		sound.close()
	}
	err := s.ask(ctx, methodHangUp, call)
	if err != nil {
		s.hangUps.Put(call, call)
	}
	return err
}

func (s *Server) hangUp(ctx context.Context, call string) error {
	if err := s.ask(ctx, methodHangUp, call); err != nil {
		return err
	}
	s.hangUps.Remove(call)
	return nil
}

// Tones sends DTMF on an active call.
func (s *Server) Tones(ctx context.Context, call, digits string) error {
	return s.ask(ctx, methodTones, tonesParams{Call: call, Digits: digits})
}

// Sound is that of an active call.
func (s *Server) Sound(call string) (simbox.Sound, error) {
	// Both ends know the sound by the ID of its call.
	receiver, err := jitter.NewReceiver()
	if err != nil {
		return nil, err
	}
	enc, err := opus.NewEncoder(opus.EncoderConfig{SampleRate: voice.SampleRate, Channels: 1, Bitrate: bitrate})
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if known := s.sounds[call]; known != nil {
		return known, nil
	}
	if !s.active[call] {
		return nil, simbox.ErrNoCall
	}
	stream := s.link.Stream(call)
	if stream == nil {
		return nil, simbox.ErrUnreachable
	}
	new := &sound{log: s.log, stream: stream, enc: enc, packet: make([]byte, 1276), receiver: receiver,
		pace: jitter.StartPace(), ticker: time.NewTicker(20 * time.Millisecond), closed: make(chan struct{})}
	s.sounds[call] = new
	return new, nil
}

// sound is that of a call on the other machine. Read keeps the pace that a sound card would.
type sound struct {
	log    *slog.Logger
	stream *link.Stream
	enc    *opus.Encoder
	packet []byte

	// These belong to the goroutine that reads.
	receiver *jitter.Receiver
	pace     jitter.Pace
	ticker   *time.Ticker
	due      int

	closed chan struct{}
	once   sync.Once
}

// Read waits for the next frame of the far end.
func (s *sound) Read(frame []int16) error {
	for s.due == 0 {
		select {
		case <-s.closed:
			return io.EOF
		case <-s.stream.Done():
			return errors.New("the modem side was started again")
		case packet := <-s.stream.Receive():
			s.receiver.Take(packet)
		case <-s.ticker.C:
			s.due = s.pace.Due()
		}
	}
	s.due--
	s.receiver.Next(frame)
	return nil
}

// Write sends a frame to the far end.
func (s *sound) Write(frame []int16) error {
	select {
	case <-s.closed:
		return io.EOF
	default:
	}
	n, err := s.enc.Encode(frame, s.packet)
	if err != nil {
		return err
	}
	s.stream.Send(s.packet[:n])
	return nil
}

func (s *sound) close() {
	s.once.Do(func() {
		close(s.closed)
		s.ticker.Stop()
		s.stream.Close()
		logSound(s.log, s.stream)
	})
}

// logSound tells how well the connections carried a call.
func logSound(log *slog.Logger, stream *link.Stream) {
	stats := stream.Stats()
	log.Info("link sound ended", "packets", stats.Received, "repeated", stats.Repeated, "first_by_connection", stats.First)
}
