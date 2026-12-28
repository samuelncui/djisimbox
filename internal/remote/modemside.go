package remote

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/tphakala/go-opus/opus"

	"github.com/samuelncui/djisimbox/internal/gateway"
	"github.com/samuelncui/djisimbox/internal/jitter"
	"github.com/samuelncui/djisimbox/internal/link"
	"github.com/samuelncui/djisimbox/internal/modem"
	"github.com/samuelncui/djisimbox/internal/voice"
)

// Modems is what the modem side does with its modems (modem.Client).
type Modems interface {
	Run(context.Context, func(context.Context, modem.Message) error) error
	Delete(context.Context, modem.Message) error
	Wake()
	gateway.Modem
}

// ModemSide serves the modems and sound cards of this machine to a server.
type ModemSide struct {
	link   *link.Peer
	modems Modems
	audio  gateway.Audio
	log    *slog.Logger
	// opening is held from when a sound card is opened until that is done, or cleaned up after a failure.
	opening sync.Mutex

	mu sync.Mutex
	// offered are the notices that the server has not confirmed yet, by their source.
	offered map[string]modem.Message
	// calls are those that the server answered or placed, and may have to be ended here; lines is their sound.
	calls map[dbus.ObjectPath]dbus.ObjectPath
	lines map[uint32]*modemLine
	next  uint32
}

// NewModemSide makes a modem side that belongs to the server with the same key.
func NewModemSide(key link.Key, modems Modems, audio gateway.Audio, logger *slog.Logger) *ModemSide {
	m := &ModemSide{modems: modems, audio: audio, log: logger, offered: map[string]modem.Message{},
		calls: map[dbus.ObjectPath]dbus.ObjectPath{}, lines: map[uint32]*modemLine{}}
	m.link = link.New(link.Options{Key: key, Log: logger,
		// Whatever waited for the server is offered at once.
		Connected: modems.Wake,
		// A server that was started again knows nothing of the calls.
		Replaced: func() { go m.endCalls("the server was started again") }})
	m.serve()
	return m
}

// Run keeps size connections to the server, spread over urls, and serves the modems until ctx ends or they change.
func (m *ModemSide) Run(ctx context.Context, urls []string, size int) error {
	ctx, cancel := context.WithCancel(ctx)
	var tasks sync.WaitGroup
	defer tasks.Wait()
	defer cancel()
	tasks.Go(func() { m.link.Dial(ctx, urls, size) })
	tasks.Go(func() { m.guard(ctx) })
	defer m.endCalls("the modem side stops")
	return m.modems.Run(ctx, m.offer)
}

// LinkStatus tells how well the server can be reached.
func (m *ModemSide) LinkStatus() link.Status { return m.link.Status() }

// offer passes a notice to the server. An SMS that it does not take stays on the modem and comes up again. A call
// does not, so its notice is kept: it counts as taken here, and is offered until the server confirms it.
func (m *ModemSide) offer(ctx context.Context, message modem.Message) error {
	m.mu.Lock()
	m.offered[message.SourceKey] = message
	m.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, offerTimeout)
	defer cancel()
	err := m.link.Call(ctx, methodMessage, message, nil)
	if err != nil && message.Kind == modem.IncomingCall {
		m.log.Warn("notice of a call kept until the server takes it", "modem", message.Modem, "error", err)
		return nil
	}
	return err
}

// guard ends the calls when the server has been out of reach for a while: nobody else can.
func (m *ModemSide) guard(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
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
		} else if time.Since(reached) > patience {
			m.endCalls("the server is out of reach")
		}
	}
}

// endCalls hangs up what the server had answered or placed, and closes the sound.
func (m *ModemSide) endCalls(reason string) {
	m.mu.Lock()
	calls, lines := m.calls, m.lines
	m.calls, m.lines = map[dbus.ObjectPath]dbus.ObjectPath{}, map[uint32]*modemLine{}
	m.mu.Unlock()
	if len(calls) == 0 && len(lines) == 0 {
		return
	}
	m.log.Warn("ending the call", "reason", reason)
	ctx, cancel := context.WithTimeout(context.Background(), controlTimeout)
	defer cancel()
	for call := range calls {
		if err := m.modems.Hangup(ctx, call); err != nil {
			m.log.Warn("hang up failed", "error", err)
		}
	}
	for _, line := range lines {
		_ = line.close()
	}
}

// began and over keep track of the calls that endCalls has to end.
func (m *ModemSide) began(call, device dbus.ObjectPath) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls[call] = device
}

func (m *ModemSide) over(call dbus.ObjectPath) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.calls, call)
}

// handle serves a method with its parameters read.
func handle[P any](m *ModemSide, method string, serve func(context.Context, P) (any, error)) {
	m.link.Handle(method, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var params P
		if err := json.Unmarshal(raw, &params); err != nil {
			return nil, err
		}
		result, err := serve(ctx, params)
		return result, failed(err)
	})
}

func (m *ModemSide) serve() {
	// Notices.
	handle(m, methodDelete, func(ctx context.Context, source string) (any, error) {
		m.mu.Lock()
		message, offered := m.offered[source]
		m.mu.Unlock()
		if !offered {
			return nil, errors.New("notification source unavailable")
		}
		if err := m.modems.Delete(ctx, message); err != nil {
			return nil, err
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.offered, source)
		return nil, nil
	})
	handle(m, methodWake, func(context.Context, any) (any, error) { m.modems.Wake(); return nil, nil })

	// Calls and SMS.
	handle(m, methodDevices, func(ctx context.Context, _ any) (any, error) {
		devices, err := m.modems.Devices(ctx)
		if err != nil {
			return nil, err
		}
		listed := make([]device, 0, len(devices))
		for _, d := range devices {
			listed = append(listed, device{Device: d, ICCID: d.SIMID, Number: d.OwnNumber})
		}
		return listed, nil
	})
	handle(m, methodDial, func(ctx context.Context, p callParams) (any, error) {
		call, err := m.modems.Dial(ctx, p.Modem, p.Number)
		if err == nil {
			m.began(call, p.Modem)
		}
		return call, err
	})
	handle(m, methodAccept, func(ctx context.Context, p callParams) (any, error) {
		err := m.modems.Accept(ctx, p.Call)
		if err == nil {
			m.began(p.Call, p.Modem)
		}
		return nil, err
	})
	handle(m, methodHangup, func(ctx context.Context, p callParams) (any, error) {
		err := m.modems.Hangup(ctx, p.Call)
		if err == nil {
			m.over(p.Call)
		}
		return nil, err
	})
	handle(m, methodTones, func(ctx context.Context, p callParams) (any, error) {
		return nil, m.modems.SendDTMF(ctx, p.Call, p.Digits)
	})
	handle(m, methodState, func(ctx context.Context, p callParams) (any, error) { return m.modems.CallState(ctx, p.Call) })
	handle(m, methodDeleteCall, func(ctx context.Context, p callParams) (any, error) {
		return nil, m.modems.DeleteCall(ctx, p.Modem, p.Call)
	})
	handle(m, methodSMS, func(ctx context.Context, p smsParams) (any, error) {
		return nil, m.modems.SendSMS(ctx, p.Modem, p.Number, p.Text, func(r modem.DeliveryReport) {
			// It is called by who reads the modems, and must not hold that up.
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
				defer cancel()
				if err := m.link.Call(ctx, methodReport, reportParams{Report: p.Report, Outcome: r}, nil); err != nil {
					m.log.Warn("SMS delivery report not passed on", "error", err)
				}
			}()
		})
	})

	// Sound.
	handle(m, methodPrepare, func(ctx context.Context, sysfs string) (any, error) { return m.audio.Prepare(ctx, sysfs) })
	handle(m, methodPair, func(ctx context.Context, sysfs string) (any, error) { return m.audio.Pair(ctx, sysfs) })
	handle(m, methodOpen, m.open)
	handle(m, methodClose, func(_ context.Context, p soundParams) (any, error) {
		m.mu.Lock()
		line := m.lines[p.Sound]
		delete(m.lines, p.Sound)
		m.mu.Unlock()
		if line == nil {
			return nil, nil // Closed here already.
		}
		return nil, line.close()
	})
}

// modemLine carries the sound of a call between a sound card and the server.
type modemLine struct {
	side   *ModemSide
	line   gateway.Line
	stream *link.Stream
	stop   context.CancelFunc
	tasks  sync.WaitGroup
	once   sync.Once
	err    error
}

func (m *ModemSide) open(ctx context.Context, path voice.Path) (any, error) {
	// A failed start is reported before the cleanup, which can take many seconds; the next one waits for that.
	type outcome struct {
		line gateway.Line
		err  error
	}
	opened := make(chan outcome, 2)
	go func() {
		m.opening.Lock()
		defer m.opening.Unlock()
		line, err := m.audio.Open(context.WithoutCancel(ctx), path, func() { opened <- outcome{err: errors.New("the sound card could not be opened")} })
		if err != nil {
			m.log.Warn("call audio failed", "error", err)
		}
		opened <- outcome{line, err}
	}()
	var o outcome
	select {
	case o = <-opened:
	case <-ctx.Done():
		// Nobody waits for it any more.
		go func() {
			if o := <-opened; o.line != nil {
				_ = o.line.Close()
			}
		}()
		return nil, ctx.Err()
	}
	if o.err != nil {
		return nil, o.err
	}

	m.mu.Lock()
	m.next++
	id := m.next
	m.mu.Unlock()
	stream := m.link.Stream(id)
	receiver, err := jitter.NewReceiver()
	enc, encErr := opus.NewEncoder(opus.EncoderConfig{SampleRate: voice.SampleRate, Channels: 1, Bitrate: bitrate})
	if stream == nil {
		err = link.ErrDown
	}
	if err = errors.Join(err, encErr); err != nil {
		return nil, errors.Join(err, o.line.Close())
	}
	running, stop := context.WithCancel(context.Background())
	l := &modemLine{side: m, line: o.line, stream: stream, stop: stop}
	m.mu.Lock()
	m.lines[id] = l
	m.mu.Unlock()

	// Each direction has its own goroutine; the first to fail tells the server, which then closes the line.
	fail := sync.OnceFunc(func() { go l.failed(id) })
	l.tasks.Go(func() {
		if l.capture(enc) != nil && running.Err() == nil {
			fail()
		}
	})
	l.tasks.Go(func() {
		if err := receiver.Play(running, stream.Receive(), l.line.Write); err != nil && running.Err() == nil {
			fail()
		}
	})
	return soundParams{Sound: id}, nil
}

// capture sends the far end of the call to the server until the line closes.
func (l *modemLine) capture(enc *opus.Encoder) error {
	frame, packet := make([]int16, voice.FrameSamples), make([]byte, 1276)
	for {
		if err := l.line.Read(frame); err != nil {
			return err
		}
		n, err := enc.Encode(frame, packet)
		if err != nil {
			return err
		}
		l.stream.Send(packet[:n])
	}
}

func (l *modemLine) failed(id uint32) {
	ctx, cancel := context.WithTimeout(context.Background(), offerTimeout)
	defer cancel()
	_ = l.side.link.Call(ctx, methodEnded, soundParams{Sound: id, Error: "the sound card of the modem side stopped"}, nil)
}

func (l *modemLine) close() error {
	l.once.Do(func() {
		l.stop()
		l.err = l.line.Close()
		l.tasks.Wait()
		l.stream.Close()
		logSound(l.side.log, l.stream)
	})
	return l.err
}
