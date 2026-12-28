package gateway

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"

	"github.com/samuelncui/djisimbox/internal/assistant"
	"github.com/samuelncui/djisimbox/internal/jitter"
	"github.com/samuelncui/djisimbox/internal/telegram"
	"github.com/samuelncui/djisimbox/internal/tgcalls"
	"github.com/samuelncui/djisimbox/internal/voice"
)

// Account is the part of the phone-call account the adapter uses (internal/telegram.Account).
type Account interface {
	Call(ctx context.Context, user int64) (*tgcalls.Conn, error)
	Hangup(ctx context.Context, reason tgcalls.DiscardReason) error
}

const (
	// connectTimeout bounds media setup after the user answered.
	connectTimeout = 20 * time.Second
	// answerTimeout bounds answering a user's call: their app confirms it by itself at once.
	answerTimeout = 20 * time.Second
)

// errNoMedia means the user answered on Telegram but the sound never connected.
var errNoMedia = errors.New("Telegram call media did not connect")

// TelegramAccount adapts the account's call client to Phone.
type TelegramAccount struct{ Account Account }

// Ring places the call and waits until its media is connected; only the ringing is
// bound by wait.
func (t TelegramAccount) Ring(ctx context.Context, user int64, wait time.Duration) (Peer, error) {
	ringing, stop := context.WithTimeout(ctx, wait)
	conn, err := t.Account.Call(ringing, user)
	stop()
	if err != nil {
		return nil, err
	}
	return waitConnected(ctx, newPeer(conn))
}

// IncomingCallback adapts a Telegram call placed to the account.
func IncomingCallback(in *tgcalls.IncomingCall) Callback {
	return Callback{
		User: in.UserID(),
		Answer: func(ctx context.Context) (Peer, error) {
			answering, stop := context.WithTimeout(ctx, answerTimeout)
			conn, err := in.Accept(answering)
			stop()
			switch {
			case errors.Is(err, context.DeadlineExceeded):
				return nil, errors.New("the caller's app did not confirm the call")
			case err != nil:
				return nil, telegram.CallError(err)
			}
			return waitConnected(ctx, newPeer(conn))
		},
		Reject: in.Reject,
	}
}

// waitConnected waits for an answered call's media. A call that does not get there
// is ended on Telegram, that call and no other.
func waitConnected(ctx context.Context, p *peer) (Peer, error) {
	err := p.awaitMedia(ctx)
	if err == nil {
		return p, nil
	}
	return nil, errors.Join(err, p.end(ctx, tgcalls.DiscardDisconnect))
}

// awaitMedia returns nil once the media is connected, and otherwise why it is not.
func (p *peer) awaitMedia(ctx context.Context) error {
	timer := time.NewTimer(p.timeout)
	defer timer.Stop()
	select {
	case <-p.connected:
		return nil
	case <-p.done:
		// A hang-up keeps its own reason; otherwise the transport failed.
		if err := p.ended(); err != nil {
			return err
		}
		return errNoMedia
	case <-timer.C:
		return errNoMedia
	case <-ctx.Done():
		return ctx.Err()
	}
}

// EndCall hangs up the current Telegram call.
func (t TelegramAccount) EndCall(ctx context.Context) error {
	return t.Account.Hangup(ctx, tgcalls.DiscardHangup)
}

// peer carries Opus over a connected Telegram call.
type peer struct {
	conn      *tgcalls.Conn
	connected chan struct{}
	done      chan struct{}
	incoming  chan jitter.Packet
	packet    rtp.Packet
	// end discards this call, ended tells why the other side ended it, and timeout
	// bounds media setup.
	end     func(context.Context, tgcalls.DiscardReason) error
	ended   func() error
	timeout time.Duration
}

func newPeer(conn *tgcalls.Conn) *peer {
	p := &peer{conn: conn, connected: make(chan struct{}), done: make(chan struct{}),
		end: conn.Discard, ended: conn.PeerDiscarded, timeout: connectTimeout,
		incoming: make(chan jitter.Packet, 64),
		packet:   rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 111, SSRC: conn.AudioSSRC()}}}
	var connectOnce, doneOnce sync.Once
	// The Conn calls OnTrack while still setting up the call, so read on another goroutine.
	conn.OnTrack(func(remote *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		if remote.Kind() == webrtc.RTPCodecTypeAudio {
			go p.read(remote)
		}
	})
	conn.OnDisconnected(func() { doneOnce.Do(func() { close(p.done) }) })
	conn.OnConnected(func() { connectOnce.Do(func() { close(p.connected) }) })
	return p
}

func (p *peer) read(remote *webrtc.TrackRemote) {
	for {
		packet, _, err := remote.ReadRTP()
		if err != nil {
			return
		}
		select {
		case p.incoming <- jitter.Packet{Sequence: packet.SequenceNumber, Opus: packet.Payload}:
		default: // A stalled consumer loses audio rather than memory.
		}
	}
}

// Send writes one 20 ms Opus packet; the RTP clock runs at 48 kHz for Opus.
func (p *peer) Send(opus []byte) error {
	p.packet.Payload = opus
	err := p.conn.AudioTrack().WriteRTP(&p.packet)
	p.packet.SequenceNumber++
	p.packet.Timestamp += 960
	return err
}

func (p *peer) Receive() <-chan jitter.Packet { return p.incoming }
func (p *peer) Done() <-chan struct{}         { return p.done }

func (p *peer) Route() (string, time.Duration, bool) { return p.conn.Route() }

// Gemini adapts assistant.Client to Assistant.
type Gemini struct{ Client assistant.Client }

// Start connects the model.
func (g Gemini) Start(ctx context.Context, rules string) (Talk, error) {
	talk, err := g.Client.Start(ctx, rules)
	if err != nil {
		return nil, err // Not a nil *assistant.Talk inside a Talk.
	}
	return talk, nil
}

// SoundCards adapts internal/voice to Audio.
type SoundCards struct {
	Pairer  voice.Pairer
	ADB     voice.ADB
	Runtime voice.Runtime
}

// Prepare loads the voice runtime into the modem when it lacks it.
func (s SoundCards) Prepare(ctx context.Context, sysfs string) (bool, error) {
	transport, err := s.Pairer.Transport(ctx, sysfs)
	if err != nil {
		return false, err
	}
	return s.Runtime.Ensure(ctx, transport)
}

// Pair finds the modem's ADB transport and sound card.
func (s SoundCards) Pair(ctx context.Context, sysfs string) (voice.Path, error) {
	return s.Pairer.Pair(ctx, sysfs)
}

// Open starts a fresh audio route for this call and the card's capture and playback.
func (s SoundCards) Open(ctx context.Context, path voice.Path, end func()) (Line, error) {
	route, err := path.StartRoute()
	if err != nil {
		return nil, err
	}

	// Both sides are hung up before the cleanup, which still ends before the next call: it
	// would stop that call's route as well.
	l := &line{route: route, adb: s.ADB}
	if err := l.start(ctx, path); err != nil {
		end()
		return nil, errors.Join(err, l.Close())
	}
	return l, nil
}

type line struct {
	route    *voice.Route
	adb      voice.ADB
	in       io.Reader
	out      io.Writer
	capture  *voice.Stream
	playback *voice.Stream
	buf      []byte
	once     sync.Once
	err      error
}

// start waits for the route, then starts capture and playback.
func (l *line) start(ctx context.Context, path voice.Path) (err error) {
	if err = l.route.Wait(ctx); err != nil {
		return err
	}
	if l.in, l.capture, err = path.Capture(ctx); err != nil {
		return err
	}
	l.out, l.playback, err = path.Playback(ctx)
	return err
}

func (l *line) Read(frame []int16) error {
	if cap(l.buf) < 2*len(frame) {
		l.buf = make([]byte, 2*len(frame))
	}
	buf := l.buf[:2*len(frame)]
	if _, err := io.ReadFull(l.in, buf); err != nil {
		return err
	}
	for i := range frame {
		frame[i] = int16(binary.LittleEndian.Uint16(buf[2*i:]))
	}
	return nil
}

func (l *line) Write(pcm []int16) error {
	buf := make([]byte, 2*len(pcm))
	for i, sample := range pcm {
		binary.LittleEndian.PutUint16(buf[2*i:], uint16(sample))
	}
	_, err := l.out.Write(buf)
	return err
}

// Close stops capture and playback, then turns the routing off inside the modem.
func (l *line) Close() error {
	l.once.Do(func() {
		var errs []error
		for _, stream := range []*voice.Stream{l.capture, l.playback} {
			if stream != nil {
				errs = append(errs, stream.Close())
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		errs = append(errs, l.route.Close(ctx, l.adb))
		l.err = errors.Join(errs...)
	})
	return l.err
}
