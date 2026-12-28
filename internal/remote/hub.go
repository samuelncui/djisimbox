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

// Hub stands in for the modems and sound cards of a board: it is an app.Inbox, a gateway.Modem and a gateway.Audio.
type Hub struct {
	link *link.Peer
	log  *slog.Logger
	// restarted closes when the program on the board was started again.
	restarted chan struct{}
	restart   sync.Once
	// ready closes once accept is set.
	ready  chan struct{}
	accept func(context.Context, modem.Message) error

	mu sync.Mutex
	// reports are the SMS whose delivery may still be reported, and next is the last name given to one.
	reports map[uint64]func(modem.DeliveryReport)
	next    uint64
	lines   map[uint32]*hubLine
}

// NewHub makes a hub for the board that has the same key. ServeHTTP takes the board's connections.
func NewHub(key link.Key, logger *slog.Logger) *Hub {
	h := &Hub{log: logger, restarted: make(chan struct{}), ready: make(chan struct{}),
		reports: map[uint64]func(modem.DeliveryReport){}, lines: map[uint32]*hubLine{}}
	h.link = link.New(link.Options{Key: key, Server: true, Log: logger,
		Replaced: func() { h.restart.Do(func() { close(h.restarted) }) }})
	h.link.Handle(methodMessage, h.message)
	h.link.Handle(methodReport, h.report)
	h.link.Handle(methodEnded, h.soundEnded)
	return h
}

func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.link.ServeHTTP(w, r) }

// Run passes the notices of the board to accept until ctx ends. When the program on the board was started again,
// its modems and messages have new names, so it ends with modem.ErrSourcesChanged like a modem.Client whose
// modems changed.
func (h *Hub) Run(ctx context.Context, accept func(context.Context, modem.Message) error) error {
	h.accept = accept
	close(h.ready)
	select {
	case <-ctx.Done():
		return nil
	case <-h.restarted:
		return modem.ErrSourcesChanged
	}
}

func (h *Hub) message(ctx context.Context, params json.RawMessage) (any, error) {
	var message modem.Message
	if err := json.Unmarshal(params, &message); err != nil {
		return nil, err
	}
	select {
	case <-h.ready:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return nil, h.accept(ctx, message)
}

func (h *Hub) report(_ context.Context, params json.RawMessage) (any, error) {
	var p reportParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}

	// Only a report that the carrier still tries is followed by another.
	h.mu.Lock()
	report := h.reports[p.Report]
	if p.Outcome.Outcome != modem.DeliveryRetrying {
		delete(h.reports, p.Report)
	}
	h.mu.Unlock()
	if report != nil {
		report(p.Outcome)
	}
	return nil, nil
}

// ask calls a method of the board within the time that such a thing may take.
func (h *Hub) ask(ctx context.Context, method string, params, result any) error {
	ctx, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()
	return arrived(h.link.Call(ctx, method, params, result))
}

// Delete confirms that a notice has been delivered.
func (h *Hub) Delete(ctx context.Context, message modem.Message) error {
	return h.ask(ctx, methodDelete, message.SourceKey, nil)
}

// Wake asks the board to look at its modems again.
func (h *Hub) Wake() {
	go func() { _ = h.ask(context.Background(), methodWake, nil, nil) }() // The board also looks by itself.
}

// Devices lists the modems of the board.
func (h *Hub) Devices(ctx context.Context) ([]modem.Device, error) {
	var listed []device
	if err := h.ask(ctx, methodDevices, nil, &listed); err != nil {
		return nil, err
	}
	devices := make([]modem.Device, 0, len(listed))
	for _, d := range listed {
		d.Device.SIMID, d.Device.OwnNumber = d.ICCID, d.Number
		devices = append(devices, d.Device)
	}
	return devices, nil
}

// Dial places a call from a modem of the board.
func (h *Hub) Dial(ctx context.Context, device dbus.ObjectPath, number string) (dbus.ObjectPath, error) {
	var call dbus.ObjectPath
	err := h.ask(ctx, methodDial, callParams{Modem: device, Number: number}, &call)
	return call, err
}

// Accept answers a ringing call.
func (h *Hub) Accept(ctx context.Context, call dbus.ObjectPath) error {
	return h.ask(ctx, methodAccept, callParams{Call: call}, nil)
}

// Hangup ends a call. The board does the same by itself when the link is lost.
func (h *Hub) Hangup(ctx context.Context, call dbus.ObjectPath) error {
	return h.ask(ctx, methodHangup, callParams{Call: call}, nil)
}

// SendDTMF sends tones on a call.
func (h *Hub) SendDTMF(ctx context.Context, call dbus.ObjectPath, digits string) error {
	return h.ask(ctx, methodTones, callParams{Call: call, Digits: digits}, nil)
}

// CallState reads the state of a call.
func (h *Hub) CallState(ctx context.Context, call dbus.ObjectPath) (int32, error) {
	var state int32
	err := h.ask(ctx, methodState, callParams{Call: call}, &state)
	return state, err
}

// DeleteCall removes a finished call from the modem's list.
func (h *Hub) DeleteCall(ctx context.Context, device, call dbus.ObjectPath) error {
	return h.ask(ctx, methodDeleteCall, callParams{Modem: device, Call: call}, nil)
}

// SendSMS sends an SMS, as modem.Client.SendSMS does.
func (h *Hub) SendSMS(ctx context.Context, device dbus.ObjectPath, number, text string, report func(modem.DeliveryReport)) error {
	h.mu.Lock()
	h.next++
	name := h.next
	h.reports[name] = report
	h.mu.Unlock()

	// The modem bounds the sending itself. When the result gets lost, the SMS may have been sent.
	err := arrived(h.link.Call(ctx, methodSMS, smsParams{Modem: device, Number: number, Text: text, Report: name}, nil))
	if err == nil {
		return nil
	}
	var failure *link.Error
	if !errors.Is(err, link.ErrDown) && !errors.Is(err, modem.ErrOutcomeUnknown) && !errors.As(err, &failure) {
		err = fmt.Errorf("%w: %w", modem.ErrOutcomeUnknown, err)
	}
	if !errors.Is(err, modem.ErrOutcomeUnknown) {
		h.mu.Lock()
		delete(h.reports, name)
		h.mu.Unlock()
	}
	return err
}

// Prepare loads the voice runtime into a modem of the board.
func (h *Hub) Prepare(ctx context.Context, sysfs string) (bool, error) {
	var loaded bool
	err := h.ask(ctx, methodPrepare, sysfs, &loaded)
	return loaded, err
}

// Pair finds a modem's sound card.
func (h *Hub) Pair(ctx context.Context, sysfs string) (voice.Path, error) {
	var path voice.Path
	err := h.ask(ctx, methodPair, sysfs, &path)
	return path, err
}

// Open starts the sound of a connected call.
func (h *Hub) Open(ctx context.Context, path voice.Path, end func()) (gateway.Line, error) {
	var opened soundParams
	if err := h.ask(ctx, methodOpen, path, &opened); err != nil {
		end()
		return nil, err
	}
	line, err := h.newLine(opened.Sound)
	if err != nil {
		end()
		return nil, errors.Join(err, h.ask(context.WithoutCancel(ctx), methodClose, opened, nil))
	}
	return line, nil
}

// hubLine is the sound of a call on the board, as a gateway.Line. Read keeps the pace of the sound card.
type hubLine struct {
	hub    *Hub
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
	// ended receives why the board stopped the sound.
	ended chan string
}

func (h *Hub) newLine(id uint32) (*hubLine, error) {
	receiver, err := jitter.NewReceiver()
	if err != nil {
		return nil, err
	}
	enc, err := opus.NewEncoder(opus.EncoderConfig{SampleRate: voice.SampleRate, Channels: 1, Bitrate: bitrate})
	if err != nil {
		return nil, err
	}
	stream := h.link.Stream(id)
	if stream == nil {
		return nil, link.ErrDown
	}
	l := &hubLine{hub: h, id: id, stream: stream, enc: enc, packet: make([]byte, 1276), receiver: receiver,
		pace: jitter.StartPace(), ticker: time.NewTicker(20 * time.Millisecond), latest: time.Now(),
		closed: make(chan struct{}), ended: make(chan string, 1)}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lines[id] = l
	return l, nil
}

func (h *Hub) soundEnded(_ context.Context, params json.RawMessage) (any, error) {
	var p soundParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	h.mu.Lock()
	line := h.lines[p.Sound]
	h.mu.Unlock()
	if line != nil {
		select {
		case line.ended <- p.Error:
		default:
		}
	}
	return nil, nil
}

// Read waits for the next frame of the far end. It fails when the board stops the sound, or none came for a while.
func (l *hubLine) Read(frame []int16) error {
	for l.due == 0 {
		select {
		case <-l.closed:
			return io.EOF
		case <-l.stream.Done():
			return errors.New("the board was started again")
		case reason := <-l.ended:
			return errors.New(reason)
		case packet := <-l.stream.Receive():
			l.receiver.Take(packet)
			l.latest = time.Now()
		case <-l.ticker.C:
			if time.Since(l.latest) > patience {
				return errors.New("no more sound from the board")
			}
			l.due = l.pace.Due()
		}
	}
	l.due--
	l.receiver.Next(frame)
	return nil
}

func (l *hubLine) Write(pcm []int16) error {
	n, err := l.enc.Encode(pcm, l.packet)
	if err != nil {
		return err
	}
	l.stream.Send(l.packet[:n])
	return nil
}

func (l *hubLine) Close() error {
	l.closing.Do(func() {
		close(l.closed)
		l.ticker.Stop()
		ctx, cancel := context.WithTimeout(context.Background(), controlTimeout)
		defer cancel()
		l.err = l.hub.ask(ctx, methodClose, soundParams{Sound: l.id}, nil)
		l.stream.Close()
		l.hub.mu.Lock()
		delete(l.hub.lines, l.id)
		l.hub.mu.Unlock()
		logSound(l.hub.log, l.stream)
	})
	return l.err
}

// logSound tells how well the connections carried a call.
func logSound(log *slog.Logger, stream *link.Stream) {
	stats := stream.Stats()
	log.Info("link sound ended", "packets", stats.Received, "repeated", stats.Repeated, "first_by_connection", stats.First)
}
