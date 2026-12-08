// Package gateway connects the SIM's phone calls to the recipient's Telegram. A
// ringing SIM rings the recipient through the gateway account; once both sides
// are connected, call audio is bridged between the modem's sound card and the
// Telegram call. One call is handled at a time, the most a Telegram account can hold.
package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/samuelncui/djisimbox/internal/modem"
	"github.com/samuelncui/djisimbox/internal/telegram"
	"github.com/samuelncui/djisimbox/internal/tgcalls"
	"github.com/samuelncui/djisimbox/internal/voice"
)

// Modem is the call control the gateway needs from ModemManager.
type Modem interface {
	Devices(ctx context.Context) ([]modem.Device, error)
	Accept(ctx context.Context, call dbus.ObjectPath) error
	Hangup(ctx context.Context, call dbus.ObjectPath) error
	CallState(ctx context.Context, call dbus.ObjectPath) (int32, error)
	DeleteCall(ctx context.Context, modem, call dbus.ObjectPath) error
}

// Telegram is the gateway account.
type Telegram interface {
	// Ring calls a user and returns once the call is answered and connected. When the
	// user declines, the error is a *tgcalls.DiscardedError. Canceling ctx withdraws the call.
	Ring(ctx context.Context, user int64) (Peer, error)
	// EndCall hangs up the current Telegram call.
	EndCall(ctx context.Context) error
	Send(ctx context.Context, chatID, text string) (int64, error)
}

// Peer is a connected Telegram call carrying Opus audio.
type Peer interface {
	Send(opus []byte) error
	Receive() <-chan []byte
	// Done is closed when the call ends on the Telegram side.
	Done() <-chan struct{}
}

// Audio reaches a modem's sound card.
type Audio interface {
	Pair(ctx context.Context, sysfs string) (voice.Path, error)
	// Open starts audio routing for a connected call and returns its PCM line.
	Open(ctx context.Context, path voice.Path) (Line, error)
}

// Line is a connected call's audio: 8 kHz mono PCM in frames of voice.FrameSamples.
type Line interface {
	Read(frame []int16) error
	Write(pcm []int16) error
	// Close stops the streams and the routing; it may be called more than once.
	Close() error
}

// Ring is an incoming SIM call to forward, with the routing the app resolved for it.
type Ring struct {
	Call modem.Message
	// User is the Telegram user to ring: the first recipient of the SIM's route.
	User  int64
	Label string
	// Notice is the queue ID of the text notice, sent before the Telegram call rings.
	Notice int64
}

// Gateway forwards calls; Run handles them one at a time.
type Gateway struct {
	language string
	modem    Modem
	telegram Telegram
	audio    Audio
	// noticeSent reports whether the text notice with a queue ID was delivered.
	noticeSent func(id int64) bool
	log        *slog.Logger
	requests   chan Ring

	// Timing, shortened by tests.
	noticeWait  time.Duration
	ringTimeout time.Duration
	poll        time.Duration
	answerWait  time.Duration
}

// New builds a gateway; noticeSent reports whether a queued text notice was delivered.
func New(language string, m Modem, tg Telegram, audio Audio, noticeSent func(int64) bool, logger *slog.Logger) *Gateway {
	return &Gateway{language: language, modem: m, telegram: tg, audio: audio, noticeSent: noticeSent, log: logger,
		requests: make(chan Ring), noticeWait: 2 * time.Second, ringTimeout: 60 * time.Second,
		poll: 250 * time.Millisecond, answerWait: 5 * time.Second}
}

// Incoming hands over a ringing SIM call. While another call is in progress it is
// left to the text notice alone.
func (g *Gateway) Incoming(ring Ring) {
	select {
	case g.requests <- ring:
	default:
		g.log.Info("call arrived during another call; text notice only", "modem", ring.Call.Modem)
	}
}

// Run handles calls until ctx ends.
func (g *Gateway) Run(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case ring := <-g.requests:
			g.incoming(ctx, ring)
		}
	}
}

func (g *Gateway) incoming(ctx context.Context, ring Ring) {
	call := ring.Call
	path, err := g.pair(ctx, call.Modem)
	if err != nil {
		g.log.Warn("call audio unavailable; text notice only", "modem", call.Modem, "error", err)
		return
	}

	// The notice carries the caller's number, which the Telegram call cannot show.
	g.waitNotice(ctx, ring.Notice)
	record := telegram.CallRecord{Language: g.language, Label: ring.Label, Number: call.Sender}
	defer func() { g.sendRecord(ctx, ring.User, record) }()

	peer, outcome := g.ring(ctx, call, ring.User)
	record.Outcome = outcome
	if peer == nil {
		return
	}
	record.Duration, record.Outcome = g.connect(ctx, call, path, peer)
}

func (g *Gateway) pair(ctx context.Context, modemPath dbus.ObjectPath) (voice.Path, error) {
	devices, err := g.modem.Devices(ctx)
	if err != nil {
		return voice.Path{}, err
	}
	for _, device := range devices {
		if device.Path == modemPath {
			return g.audio.Pair(ctx, device.Sysfs)
		}
	}
	return voice.Path{}, errors.New("modem disappeared")
}

// waitNotice waits briefly for the text notice so it reaches the phone before the call.
func (g *Gateway) waitNotice(ctx context.Context, id int64) {
	deadline := time.Now().Add(g.noticeWait)
	for !g.noticeSent(id) && time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(g.poll / 2):
		}
	}
}

// ring calls the user on Telegram while the SIM call rings. It returns the connected
// peer, or nil and how the call ended.
func (g *Gateway) ring(ctx context.Context, call modem.Message, user int64) (Peer, telegram.Outcome) {
	ringCtx, stop := context.WithTimeout(ctx, g.ringTimeout)
	defer stop()

	// Withdraw the Telegram call if the caller hangs up first.
	callerGone := make(chan struct{})
	watching := make(chan struct{})
	go func() {
		defer close(watching)
		for {
			select {
			case <-ringCtx.Done():
				return
			case <-time.After(g.poll):
			}
			if g.callEnded(ringCtx, call.Path) {
				close(callerGone)
				stop()
				return
			}
		}
	}()
	peer, err := g.telegram.Ring(ringCtx, user)
	stop()
	<-watching

	select {
	case <-callerGone:
		if peer != nil {
			g.endTelegram(ctx)
		}
		g.hangup(ctx, call) // Only removes the ended call from the modem's list.
		return nil, telegram.Missed
	default:
	}
	if err == nil {
		return peer, telegram.Answered
	}
	var discarded *tgcalls.DiscardedError
	if errors.As(err, &discarded) && discarded.Known &&
		(discarded.Reason == tgcalls.DiscardBusy || discarded.Reason == tgcalls.DiscardHangup) {
		// Declined on Telegram: end the SIM call so the caller hears it.
		g.hangup(ctx, call)
		return nil, telegram.Declined
	}
	g.log.Info("Telegram call not answered", "error", err)
	return nil, telegram.Missed
}

// connect answers the SIM call and bridges audio until either side hangs up.
func (g *Gateway) connect(ctx context.Context, call modem.Message, path voice.Path, peer Peer) (time.Duration, telegram.Outcome) {
	defer g.endTelegram(ctx)
	defer g.hangup(ctx, call)
	if err := g.modem.Accept(ctx, call.Path); err != nil {
		g.log.Warn("answer SIM call failed", "modem", call.Modem, "error", err)
		return 0, telegram.Failed
	}
	if err := g.waitActive(ctx, call.Path); err != nil {
		g.log.Warn("SIM call did not connect", "modem", call.Modem, "error", err)
		return 0, telegram.Failed
	}
	line, err := g.audio.Open(ctx, path)
	if err != nil {
		g.log.Warn("call audio failed", "modem", call.Modem, "error", err)
		return 0, telegram.Failed
	}
	g.log.Info("call connected", "modem", call.Modem)
	start := time.Now()
	reason := g.bridge(ctx, line, peer, call.Path)
	duration := time.Since(start)
	g.log.Info("call ended", "modem", call.Modem, "reason", reason, "seconds", int64(duration/time.Second))
	return duration, telegram.Answered
}

func (g *Gateway) waitActive(ctx context.Context, call dbus.ObjectPath) error {
	deadline := time.Now().Add(g.answerWait)
	for {
		state, err := g.modem.CallState(ctx, call)
		if err == nil && state == modem.CallActive {
			return nil
		}
		if err == nil && state == modem.CallTerminated {
			return errors.New("caller hung up")
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("still in state %d", state)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(g.poll / 2):
		}
	}
}

func (g *Gateway) callEnded(ctx context.Context, call dbus.ObjectPath) bool {
	state, err := g.modem.CallState(ctx, call)
	return err == nil && state == modem.CallTerminated
}

// Cleanup runs on its own bounded context so a shutdown still hangs up both sides.

func (g *Gateway) hangup(ctx context.Context, call modem.Message) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := g.modem.Hangup(ctx, call.Path); err != nil {
		g.log.Warn("hang up SIM call failed", "modem", call.Modem, "error", err)
	}
	if err := g.modem.DeleteCall(ctx, call.Modem, call.Path); err != nil {
		g.log.Debug("delete finished call failed", "modem", call.Modem, "error", err)
	}
}

func (g *Gateway) endTelegram(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := g.telegram.EndCall(ctx); err != nil {
		g.log.Warn("hang up Telegram call failed", "error", err)
	}
}

func (g *Gateway) sendRecord(ctx context.Context, user int64, record telegram.CallRecord) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if _, err := g.telegram.Send(ctx, strconv.FormatInt(user, 10), telegram.FormatCallRecord(record)); err != nil {
		g.log.Warn("call record not sent", "error", err)
	}
}
