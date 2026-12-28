package remote

import (
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/tphakala/go-opus/opus"

	"github.com/samuelncui/djisimbox/internal/jitter"
	"github.com/samuelncui/djisimbox/internal/link"
	"github.com/samuelncui/djisimbox/internal/simbox"
	"github.com/samuelncui/djisimbox/internal/voice"
)

// ModemSide puts the box of this machine at the service of a server. It is the watcher of that box, in the place of
// the one that the server has.
type ModemSide struct {
	link *link.Peer
	box  simbox.Box
	log  *slog.Logger
	// patience is that of Server.
	patience time.Duration
	// notices are those that the server has not released yet.
	notices simbox.Outbox[simbox.Notice]
	// changed wakes tell.
	changed chan struct{}

	mu    sync.Mutex
	state *simbox.State
	// carried are the calls whose sound is on its way.
	carried map[string]bool
}

// NewModemSide makes the modem side of the server with the same key.
func NewModemSide(key link.Key, box simbox.Box, logger *slog.Logger) *ModemSide {
	m := &ModemSide{box: box, log: logger, patience: defaultPatience, changed: make(chan struct{}, 1), carried: map[string]bool{}}
	m.notices.Offer = func(ctx context.Context, n simbox.Notice) error {
		ctx, cancel := context.WithTimeout(ctx, offerTimeout)
		defer cancel()
		return m.link.Call(ctx, methodNotice, n, nil)
	}
	m.notices.Refused = func(n simbox.Notice, err error) {
		logger.Warn("notice not taken by the server yet", "kind", n.Kind, "error", err)
	}
	m.link = link.New(link.Options{Key: key, Log: logger,
		// Whatever waited for the server is offered at once.
		Connected: func() { m.wake(); m.notices.Retry() },
		// A server that was started again knows nothing of the calls, nor of what it had taken.
		Replaced: func() { m.notices.Again(); go m.endCalls("the server was started again") }})
	m.serve()
	return m
}

// LinkStatus tells how well the server can be reached.
func (m *ModemSide) LinkStatus() link.Status { return m.link.Status() }

// Run keeps size connections to the server, spread over urls, and serves the box until ctx ends or that does.
func (m *ModemSide) Run(ctx context.Context, urls []string, size int) error {
	ctx, cancel := context.WithCancel(ctx)
	var tasks sync.WaitGroup
	defer tasks.Wait()
	defer cancel()
	tasks.Go(func() { m.link.Dial(ctx, urls, size) })
	tasks.Go(func() { m.notices.Run(ctx) })
	tasks.Go(func() { m.tell(ctx) })
	tasks.Go(func() { m.guard(ctx) })
	defer m.endCalls("the modem side stops")
	return m.box.Run(ctx, m)
}

// State takes the latest state of the box.
func (m *ModemSide) State(s simbox.State) {
	m.mu.Lock()
	m.state = &s
	m.mu.Unlock()
	m.wake()
}

// Notice takes a notice of the box. From here on it is offered to the server until that takes it.
func (m *ModemSide) Notice(_ context.Context, n simbox.Notice) error {
	m.notices.Put(n.ID, n)
	return nil
}

func (m *ModemSide) wake() {
	select {
	case m.changed <- struct{}{}:
	default:
	}
}

// tell sends every state to the server at once, in place of the one before if that is still on its way, and carries
// the sound of the active calls.
func (m *ModemSide) tell(ctx context.Context) {
	var tasks sync.WaitGroup
	defer tasks.Wait()
	number, stop := uint64(0), func() {}
	defer func() { stop() }()
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.changed:
		}
		m.mu.Lock()
		state := m.state
		m.mu.Unlock()
		if state == nil {
			continue
		}
		m.mu.Lock()
		maps.DeleteFunc(m.carried, func(id string, _ bool) bool {
			return !slices.ContainsFunc(state.Calls, func(c simbox.Call) bool { return c.ID == id })
		})
		m.mu.Unlock()
		for _, call := range state.Calls {
			if call.State == simbox.Active {
				m.carry(ctx, &tasks, call.ID)
			}
		}
		stop()
		number++
		next := numbered{Number: number, State: *state}
		sending, cancel := context.WithTimeout(ctx, offerTimeout)
		stop = cancel
		tasks.Go(func() {
			// Without a connection it is sent when there is one again.
			err := m.link.Call(sending, methodState, next, nil)
			if err != nil && sending.Err() == context.DeadlineExceeded {
				m.wake()
			}
		})
	}
}

// guard ends the calls when the server has been out of reach for a while: nobody else can.
func (m *ModemSide) guard(ctx context.Context) {
	ticker := time.NewTicker(m.patience / 5)
	defer ticker.Stop()
	reached := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if m.link.Up() {
			reached = time.Now()
		} else if time.Since(reached) > m.patience {
			m.endCalls("the server is out of reach")
		}
	}
}

// endCalls hangs up what the server had answered or placed. Calls that nobody answered go on.
func (m *ModemSide) endCalls(reason string) {
	m.mu.Lock()
	var calls []simbox.Call
	if m.state != nil {
		calls = m.state.Calls
	}
	m.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), controlTimeout)
	defer cancel()
	for _, call := range calls {
		if call.State == simbox.Ringing || call.State == simbox.Ended {
			continue
		}
		m.log.Warn("ending the call", "reason", reason)
		if err := m.box.HangUp(ctx, call.ID); err != nil {
			m.log.Warn("hang up failed", "error", err)
		}
	}
}

// handle serves a method with its parameters read.
func handle[P any](m *ModemSide, method string, serve func(context.Context, P) error) {
	m.link.Handle(method, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var params P
		if err := json.Unmarshal(raw, &params); err != nil {
			return nil, err
		}
		return nil, failed(serve(ctx, params))
	})
}

func (m *ModemSide) serve() {
	handle(m, methodRelease, func(_ context.Context, id string) error {
		m.notices.Remove(id)
		m.box.Release(id)
		return nil
	})
	handle(m, methodSend, m.box.Send)
	handle(m, methodDial, m.box.Dial)
	handle(m, methodAnswer, m.box.Answer)
	handle(m, methodHangUp, m.box.HangUp)
	handle(m, methodTones, func(ctx context.Context, p tonesParams) error { return m.box.Tones(ctx, p.Call, p.Digits) })
}

// carry sends the sound of a call to the server and back until the call ends.
func (m *ModemSide) carry(ctx context.Context, tasks *sync.WaitGroup, call string) {
	// Begin once for each call.
	m.mu.Lock()
	begun := m.carried[call]
	m.carried[call] = true
	m.mu.Unlock()
	if begun {
		return
	}
	sound, err := m.box.Sound(call)
	if err != nil {
		return // It is over already.
	}
	stream := m.link.Stream(call)
	receiver, receiveErr := jitter.NewReceiver()
	enc, encodeErr := opus.NewEncoder(opus.EncoderConfig{SampleRate: voice.SampleRate, Channels: 1, Bitrate: bitrate})
	if stream == nil || receiveErr != nil || encodeErr != nil {
		m.log.Warn("call without sound", "error", link.ErrDown)
		tasks.Go(func() { m.stop(call) })
		return
	}

	// Each direction has its own goroutine. The sound of the call fails when that is over, or its card is gone.
	ctx, cancel := context.WithCancel(ctx)
	tasks.Go(func() {
		defer cancel()
		frame, packet := make([]int16, voice.FrameSamples), make([]byte, 1276)
		for sound.Read(frame) == nil {
			if n, err := enc.Encode(frame, packet); err == nil {
				stream.Send(packet[:n])
			}
		}
	})
	tasks.Go(func() {
		_ = receiver.Play(ctx, stream.Receive(), sound.Write)
		m.stop(call)
		<-ctx.Done()
		stream.Close()
		logSound(m.log, stream)
	})
}

// stop hangs up a call whose sound has ended, unless it is over.
func (m *ModemSide) stop(call string) {
	ctx, cancel := context.WithTimeout(context.Background(), controlTimeout)
	defer cancel()
	if err := m.box.HangUp(ctx, call); err != nil {
		m.log.Warn("hang up failed", "error", err)
	}
}
