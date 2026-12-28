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

// Modems is what the board does with its modems (modem.Client).
type Modems interface {
	Run(context.Context, func(context.Context, modem.Message) error) error
	Delete(context.Context, modem.Message) error
	Wake()
	gateway.Modem
}

// Board serves the modems and sound cards of this machine to a hub.
type Board struct {
	link   *link.Peer
	modems Modems
	audio  gateway.Audio
	log    *slog.Logger
	// opening is held from when a sound card is opened until that is done, or cleaned up after a failure.
	opening sync.Mutex

	mu sync.Mutex
	// offered are the notices that the hub has not confirmed yet, by their source.
	offered map[string]modem.Message
	// calls are those that the hub answered or placed, and may have to be ended here; lines is their sound.
	calls map[dbus.ObjectPath]dbus.ObjectPath
	lines map[uint32]*boardLine
	next  uint32
}

// NewBoard makes a board that belongs to the hub with the same key.
func NewBoard(key link.Key, modems Modems, audio gateway.Audio, logger *slog.Logger) *Board {
	b := &Board{modems: modems, audio: audio, log: logger, offered: map[string]modem.Message{},
		calls: map[dbus.ObjectPath]dbus.ObjectPath{}, lines: map[uint32]*boardLine{}}
	b.link = link.New(link.Options{Key: key, Log: logger,
		// Whatever waited for the hub is offered at once.
		Connected: modems.Wake,
		// A hub that was started again knows nothing of the calls.
		Replaced: func() { go b.endCalls("the hub was started again") }})
	b.serve()
	return b
}

// Run keeps size connections to the hub, spread over urls, and serves the modems until ctx ends or they change.
func (b *Board) Run(ctx context.Context, urls []string, size int) error {
	ctx, cancel := context.WithCancel(ctx)
	var tasks sync.WaitGroup
	defer tasks.Wait()
	defer cancel()
	tasks.Go(func() { b.link.Dial(ctx, urls, size) })
	tasks.Go(func() { b.guard(ctx) })
	defer b.endCalls("the board stops")
	return b.modems.Run(ctx, b.offer)
}

// offer passes a notice to the hub. An SMS that it does not take stays on the modem and comes up again. A call
// does not, so its notice is kept: it counts as taken here, and is offered until the hub confirms it.
func (b *Board) offer(ctx context.Context, message modem.Message) error {
	b.mu.Lock()
	b.offered[message.SourceKey] = message
	b.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, offerTimeout)
	defer cancel()
	err := b.link.Call(ctx, methodMessage, message, nil)
	if err != nil && message.Kind == modem.IncomingCall {
		b.log.Warn("notice of a call kept until the hub takes it", "modem", message.Modem, "error", err)
		return nil
	}
	return err
}

// guard ends the calls when the hub has been out of reach for a while: nobody else can.
func (b *Board) guard(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	reached := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if b.link.Up() {
			reached = time.Now()
		} else if time.Since(reached) > patience {
			b.endCalls("the hub is out of reach")
		}
	}
}

// endCalls hangs up what the hub had answered or placed, and closes the sound.
func (b *Board) endCalls(reason string) {
	b.mu.Lock()
	calls, lines := b.calls, b.lines
	b.calls, b.lines = map[dbus.ObjectPath]dbus.ObjectPath{}, map[uint32]*boardLine{}
	b.mu.Unlock()
	if len(calls) == 0 && len(lines) == 0 {
		return
	}
	b.log.Warn("ending the call", "reason", reason)
	ctx, cancel := context.WithTimeout(context.Background(), controlTimeout)
	defer cancel()
	for call := range calls {
		if err := b.modems.Hangup(ctx, call); err != nil {
			b.log.Warn("hang up failed", "error", err)
		}
	}
	for _, line := range lines {
		_ = line.close()
	}
}

// began and over keep track of the calls that endCalls has to end.
func (b *Board) began(call, device dbus.ObjectPath) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls[call] = device
}

func (b *Board) over(call dbus.ObjectPath) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.calls, call)
}

// handle serves a method with its parameters read.
func handle[P any](b *Board, method string, serve func(context.Context, P) (any, error)) {
	b.link.Handle(method, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var params P
		if err := json.Unmarshal(raw, &params); err != nil {
			return nil, err
		}
		result, err := serve(ctx, params)
		return result, failed(err)
	})
}

func (b *Board) serve() {
	// Notices.
	handle(b, methodDelete, func(ctx context.Context, source string) (any, error) {
		b.mu.Lock()
		message, offered := b.offered[source]
		b.mu.Unlock()
		if !offered {
			return nil, errors.New("notification source unavailable")
		}
		if err := b.modems.Delete(ctx, message); err != nil {
			return nil, err
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		delete(b.offered, source)
		return nil, nil
	})
	handle(b, methodWake, func(context.Context, any) (any, error) { b.modems.Wake(); return nil, nil })

	// Calls and SMS.
	handle(b, methodDevices, func(ctx context.Context, _ any) (any, error) {
		devices, err := b.modems.Devices(ctx)
		if err != nil {
			return nil, err
		}
		listed := make([]device, 0, len(devices))
		for _, d := range devices {
			listed = append(listed, device{Device: d, ICCID: d.SIMID, Number: d.OwnNumber})
		}
		return listed, nil
	})
	handle(b, methodDial, func(ctx context.Context, p callParams) (any, error) {
		call, err := b.modems.Dial(ctx, p.Modem, p.Number)
		if err == nil {
			b.began(call, p.Modem)
		}
		return call, err
	})
	handle(b, methodAccept, func(ctx context.Context, p callParams) (any, error) {
		err := b.modems.Accept(ctx, p.Call)
		if err == nil {
			b.began(p.Call, p.Modem)
		}
		return nil, err
	})
	handle(b, methodHangup, func(ctx context.Context, p callParams) (any, error) {
		err := b.modems.Hangup(ctx, p.Call)
		if err == nil {
			b.over(p.Call)
		}
		return nil, err
	})
	handle(b, methodTones, func(ctx context.Context, p callParams) (any, error) {
		return nil, b.modems.SendDTMF(ctx, p.Call, p.Digits)
	})
	handle(b, methodState, func(ctx context.Context, p callParams) (any, error) { return b.modems.CallState(ctx, p.Call) })
	handle(b, methodDeleteCall, func(ctx context.Context, p callParams) (any, error) {
		return nil, b.modems.DeleteCall(ctx, p.Modem, p.Call)
	})
	handle(b, methodSMS, func(ctx context.Context, p smsParams) (any, error) {
		return nil, b.modems.SendSMS(ctx, p.Modem, p.Number, p.Text, func(r modem.DeliveryReport) {
			// It is called by who reads the modems, and must not hold that up.
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
				defer cancel()
				if err := b.link.Call(ctx, methodReport, reportParams{Report: p.Report, Outcome: r}, nil); err != nil {
					b.log.Warn("SMS delivery report not passed on", "error", err)
				}
			}()
		})
	})

	// Sound.
	handle(b, methodPrepare, func(ctx context.Context, sysfs string) (any, error) { return b.audio.Prepare(ctx, sysfs) })
	handle(b, methodPair, func(ctx context.Context, sysfs string) (any, error) { return b.audio.Pair(ctx, sysfs) })
	handle(b, methodOpen, b.open)
	handle(b, methodClose, func(_ context.Context, p soundParams) (any, error) {
		b.mu.Lock()
		line := b.lines[p.Sound]
		delete(b.lines, p.Sound)
		b.mu.Unlock()
		if line == nil {
			return nil, nil // Closed here already.
		}
		return nil, line.close()
	})
}

// boardLine carries the sound of a call between a sound card and the hub.
type boardLine struct {
	board  *Board
	line   gateway.Line
	stream *link.Stream
	stop   context.CancelFunc
	tasks  sync.WaitGroup
	once   sync.Once
	err    error
}

func (b *Board) open(ctx context.Context, path voice.Path) (any, error) {
	// A failed start is reported before the cleanup, which can take many seconds; the next one waits for that.
	type outcome struct {
		line gateway.Line
		err  error
	}
	opened := make(chan outcome, 2)
	go func() {
		b.opening.Lock()
		defer b.opening.Unlock()
		line, err := b.audio.Open(context.WithoutCancel(ctx), path, func() { opened <- outcome{err: errors.New("the sound card could not be opened")} })
		if err != nil {
			b.log.Warn("call audio failed", "error", err)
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

	b.mu.Lock()
	b.next++
	id := b.next
	b.mu.Unlock()
	stream := b.link.Stream(id)
	receiver, err := jitter.NewReceiver()
	enc, encErr := opus.NewEncoder(opus.EncoderConfig{SampleRate: voice.SampleRate, Channels: 1, Bitrate: bitrate})
	if stream == nil {
		err = link.ErrDown
	}
	if err = errors.Join(err, encErr); err != nil {
		return nil, errors.Join(err, o.line.Close())
	}
	running, stop := context.WithCancel(context.Background())
	l := &boardLine{board: b, line: o.line, stream: stream, stop: stop}
	b.mu.Lock()
	b.lines[id] = l
	b.mu.Unlock()

	// Each direction has its own goroutine; the first to fail tells the hub, which then closes the line.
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

// capture sends the far end of the call to the hub until the line closes.
func (l *boardLine) capture(enc *opus.Encoder) error {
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

func (l *boardLine) failed(id uint32) {
	ctx, cancel := context.WithTimeout(context.Background(), offerTimeout)
	defer cancel()
	_ = l.board.link.Call(ctx, methodEnded, soundParams{Sound: id, Error: "the sound card of the board stopped"}, nil)
}

func (l *boardLine) close() error {
	l.once.Do(func() {
		l.stop()
		l.err = l.line.Close()
		l.tasks.Wait()
		l.stream.Close()
		logSound(l.board.log, l.stream)
	})
	return l.err
}
