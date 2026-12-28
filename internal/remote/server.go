package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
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

// Server stands in for the modems and sound cards of a modem side: it is an app.Inbox, a gateway.Modem and a gateway.Audio.
type Server struct {
	link *link.Peer
	log  *slog.Logger
	// restarted closes when the program on the modem side was started again.
	restarted chan struct{}
	restart   sync.Once
	// ready closes once accept is set.
	ready  chan struct{}
	accept func(context.Context, modem.Message) error

	mu sync.Mutex
	// reports are the SMS whose delivery may still be reported, and next is the last name given to one.
	reports map[uint64]func(modem.DeliveryReport)
	next    uint64
	lines   map[uint32]*serverLine
}

// NewServer makes a server for the modem side that has the same key. ServeHTTP takes the modem side's connections.
func NewServer(key link.Key, logger *slog.Logger) *Server {
	s := &Server{log: logger, restarted: make(chan struct{}), ready: make(chan struct{}),
		reports: map[uint64]func(modem.DeliveryReport){}, lines: map[uint32]*serverLine{}}
	s.link = link.New(link.Options{Key: key, Server: true, Log: logger,
		Replaced: func() { s.restart.Do(func() { close(s.restarted) }) }})
	s.link.Handle(methodMessage, s.message)
	s.link.Handle(methodReport, s.report)
	s.link.Handle(methodEnded, s.soundEnded)
	return s
}

// LinkStatus tells how well the machine with the modems can be reached.
func (s *Server) LinkStatus() link.Status { return s.link.Status() }

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.link.ServeHTTP(w, r) }

// Run passes the notices of the modem side to accept until ctx ends. When the program on the modem side was started again,
// its modems and messages have new names, so it ends with modem.ErrSourcesChanged like a modem.Client whose
// modems changed.
func (s *Server) Run(ctx context.Context, accept func(context.Context, modem.Message) error) error {
	s.accept = accept
	close(s.ready)
	select {
	case <-ctx.Done():
		return nil
	case <-s.restarted:
		return modem.ErrSourcesChanged
	}
}

func (s *Server) message(ctx context.Context, params json.RawMessage) (any, error) {
	var message modem.Message
	if err := json.Unmarshal(params, &message); err != nil {
		return nil, err
	}
	select {
	case <-s.ready:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return nil, s.accept(ctx, message)
}

func (s *Server) report(_ context.Context, params json.RawMessage) (any, error) {
	var p reportParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}

	// Only a report that the carrier still tries is followed by another.
	s.mu.Lock()
	report := s.reports[p.Report]
	if p.Outcome.Outcome != modem.DeliveryRetrying {
		delete(s.reports, p.Report)
	}
	s.mu.Unlock()
	if report != nil {
		report(p.Outcome)
	}
	return nil, nil
}

// ask calls a method of the modem side within the time that such a thing may take.
func (s *Server) ask(ctx context.Context, method string, params, result any) error {
	ctx, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()
	return arrived(s.link.Call(ctx, method, params, result))
}

// Delete confirms that a notice has been delivered.
func (s *Server) Delete(ctx context.Context, message modem.Message) error {
	return s.ask(ctx, methodDelete, message.SourceKey, nil)
}

// Wake asks the modem side to look at its modems again.
func (s *Server) Wake() {
	go func() { _ = s.ask(context.Background(), methodWake, nil, nil) }() // The modem side also looks by itself.
}

// Devices lists the modems of the modem side.
func (s *Server) Devices(ctx context.Context) ([]modem.Device, error) {
	var listed []device
	if err := s.ask(ctx, methodDevices, nil, &listed); err != nil {
		return nil, err
	}
	devices := make([]modem.Device, 0, len(listed))
	for _, d := range listed {
		d.Device.SIMID, d.Device.OwnNumber = d.ICCID, d.Number
		devices = append(devices, d.Device)
	}
	return devices, nil
}

// Dial places a call from a modem of the modem side.
func (s *Server) Dial(ctx context.Context, device dbus.ObjectPath, number string) (dbus.ObjectPath, error) {
	var call dbus.ObjectPath
	err := s.ask(ctx, methodDial, callParams{Modem: device, Number: number}, &call)
	return call, err
}

// Accept answers a ringing call.
func (s *Server) Accept(ctx context.Context, call dbus.ObjectPath) error {
	return s.ask(ctx, methodAccept, callParams{Call: call}, nil)
}

// Hangup ends a call. The modem side does the same by itself when the link is lost.
func (s *Server) Hangup(ctx context.Context, call dbus.ObjectPath) error {
	return s.ask(ctx, methodHangup, callParams{Call: call}, nil)
}

// SendDTMF sends tones on a call.
func (s *Server) SendDTMF(ctx context.Context, call dbus.ObjectPath, digits string) error {
	return s.ask(ctx, methodTones, callParams{Call: call, Digits: digits}, nil)
}

// CallState reads the state of a call.
func (s *Server) CallState(ctx context.Context, call dbus.ObjectPath) (int32, error) {
	var state int32
	err := s.ask(ctx, methodState, callParams{Call: call}, &state)
	return state, err
}

// DeleteCall removes a finished call from the modem's list.
func (s *Server) DeleteCall(ctx context.Context, device, call dbus.ObjectPath) error {
	return s.ask(ctx, methodDeleteCall, callParams{Modem: device, Call: call}, nil)
}

// SendSMS sends an SMS, as modem.Client.SendSMS does.
func (s *Server) SendSMS(ctx context.Context, device dbus.ObjectPath, number, text string, report func(modem.DeliveryReport)) error {
	s.mu.Lock()
	s.next++
	name := s.next
	s.reports[name] = report
	s.mu.Unlock()

	// The modem bounds the sending itself. When the result gets lost, the SMS may have been sent.
	err := arrived(s.link.Call(ctx, methodSMS, smsParams{Modem: device, Number: number, Text: text, Report: name}, nil))
	if err == nil {
		return nil
	}
	var failure *link.Error
	if !errors.Is(err, link.ErrDown) && !errors.Is(err, modem.ErrOutcomeUnknown) && !errors.As(err, &failure) {
		err = fmt.Errorf("%w: %w", modem.ErrOutcomeUnknown, err)
	}
	if !errors.Is(err, modem.ErrOutcomeUnknown) {
		s.mu.Lock()
		delete(s.reports, name)
		s.mu.Unlock()
	}
	return err
}

// Prepare loads the voice runtime into a modem of the modem side.
func (s *Server) Prepare(ctx context.Context, sysfs string) (bool, error) {
	var loaded bool
	err := s.ask(ctx, methodPrepare, sysfs, &loaded)
	return loaded, err
}

// Pair finds a modem's sound card.
func (s *Server) Pair(ctx context.Context, sysfs string) (voice.Path, error) {
	var path voice.Path
	err := s.ask(ctx, methodPair, sysfs, &path)
	return path, err
}

// Open starts the sound of a connected call.
func (s *Server) Open(ctx context.Context, path voice.Path, end func()) (gateway.Line, error) {
	var opened soundParams
	if err := s.ask(ctx, methodOpen, path, &opened); err != nil {
		end()
		return nil, err
	}
	line, err := s.newLine(opened.Sound)
	if err != nil {
		end()
		return nil, errors.Join(err, s.ask(context.WithoutCancel(ctx), methodClose, opened, nil))
	}
	return line, nil
}

// serverLine is the sound of a call on the modem side, as a gateway.Line. Read keeps the pace of the sound card.
type serverLine struct {
	server *Server
	id     uint32
	stream *link.Stream
	enc    *opus.Encoder
	packet []byte

	// These belong to the goroutine that reads.
	receiver *jitter.Receiver
	pace     jitter.Pace
	ticker   *time.Ticker
	due      int
	latest   time.Time

	closed  chan struct{}
	closing sync.Once
	err     error
	// ended receives why the modem side stopped the sound.
	ended chan string
}

func (s *Server) newLine(id uint32) (*serverLine, error) {
	receiver, err := jitter.NewReceiver()
	if err != nil {
		return nil, err
	}
	enc, err := opus.NewEncoder(opus.EncoderConfig{SampleRate: voice.SampleRate, Channels: 1, Bitrate: bitrate})
	if err != nil {
		return nil, err
	}
	stream := s.link.Stream(id)
	if stream == nil {
		return nil, link.ErrDown
	}
	l := &serverLine{server: s, id: id, stream: stream, enc: enc, packet: make([]byte, 1276), receiver: receiver,
		pace: jitter.StartPace(), ticker: time.NewTicker(20 * time.Millisecond), latest: time.Now(),
		closed: make(chan struct{}), ended: make(chan string, 1)}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lines[id] = l
	return l, nil
}

func (s *Server) soundEnded(_ context.Context, params json.RawMessage) (any, error) {
	var p soundParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	s.mu.Lock()
	line := s.lines[p.Sound]
	s.mu.Unlock()
	if line != nil {
		select {
		case line.ended <- p.Error:
		default:
		}
	}
	return nil, nil
}

// Read waits for the next frame of the far end. It fails when the modem side stops the sound, or none came for a while.
func (l *serverLine) Read(frame []int16) error {
	for l.due == 0 {
		select {
		case <-l.closed:
			return io.EOF
		case <-l.stream.Done():
			return errors.New("the modem side was started again")
		case reason := <-l.ended:
			return errors.New(reason)
		case packet := <-l.stream.Receive():
			l.receiver.Take(packet)
			l.latest = time.Now()
		case <-l.ticker.C:
			if time.Since(l.latest) > patience {
				return errors.New("no more sound from the modem side")
			}
			l.due = l.pace.Due()
		}
	}
	l.due--
	l.receiver.Next(frame)
	return nil
}

func (l *serverLine) Write(pcm []int16) error {
	n, err := l.enc.Encode(pcm, l.packet)
	if err != nil {
		return err
	}
	l.stream.Send(l.packet[:n])
	return nil
}

func (l *serverLine) Close() error {
	l.closing.Do(func() {
		close(l.closed)
		l.ticker.Stop()
		ctx, cancel := context.WithTimeout(context.Background(), controlTimeout)
		defer cancel()
		l.err = l.server.ask(ctx, methodClose, soundParams{Sound: l.id}, nil)
		l.stream.Close()
		l.server.mu.Lock()
		delete(l.server.lines, l.id)
		l.server.mu.Unlock()
		logSound(l.server.log, l.stream)
	})
	return l.err
}

// logSound tells how well the connections carried a call.
func logSound(log *slog.Logger, stream *link.Stream) {
	stats := stream.Stats()
	log.Info("link sound ended", "packets", stats.Received, "repeated", stats.Repeated, "first_by_connection", stats.First)
}
