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

	"github.com/samuelncui/djisimbox/internal/telegram"
	"github.com/samuelncui/djisimbox/internal/tgcalls"
	"github.com/samuelncui/djisimbox/internal/voice"
)

// Account is the part of the Telegram account the adapter uses (internal/telegram.Account).
type Account interface {
	Call(ctx context.Context, user int64) (*tgcalls.Conn, error)
	Hangup(ctx context.Context, reason tgcalls.DiscardReason) error
	Send(ctx context.Context, chatID, text string) (int64, error)
	Replied(ctx context.Context, id int) (telegram.Header, error)
}

// connectTimeout bounds media setup after the user answered.
const connectTimeout = 20 * time.Second

// TelegramAccount adapts the account's call client to Telegram.
type TelegramAccount struct{ Account Account }

// Ring places the call and waits until its media is connected.
func (t TelegramAccount) Ring(ctx context.Context, user int64) (Peer, error) {
	conn, err := t.Account.Call(ctx, user)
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
			conn, err := in.Accept(ctx)
			if err != nil {
				return nil, err
			}
			return waitConnected(ctx, newPeer(conn))
		},
		Reject: in.Reject,
	}
}

func waitConnected(ctx context.Context, p *peer) (Peer, error) {
	timer := time.NewTimer(connectTimeout)
	defer timer.Stop()
	select {
	case <-p.connected:
		return p, nil
	case <-p.done:
		return nil, errors.New("Telegram call ended before its media connected")
	case <-timer.C:
		return nil, errors.New("Telegram call media did not connect")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// EndCall hangs up the current Telegram call.
func (t TelegramAccount) EndCall(ctx context.Context) error {
	return t.Account.Hangup(ctx, tgcalls.DiscardHangup)
}

// Send sends a text message through the account.
func (t TelegramAccount) Send(ctx context.Context, chatID, text string) (int64, error) {
	return t.Account.Send(ctx, chatID, text)
}

// Replied reads the account's notice or call record with this message ID.
func (t TelegramAccount) Replied(ctx context.Context, id int) (telegram.Header, error) {
	return t.Account.Replied(ctx, id)
}

// peer carries Opus over a connected Telegram call.
type peer struct {
	conn      *tgcalls.Conn
	connected chan struct{}
	done      chan struct{}
	incoming  chan []byte
	packet    rtp.Packet
}

func newPeer(conn *tgcalls.Conn) *peer {
	p := &peer{conn: conn, connected: make(chan struct{}), done: make(chan struct{}),
		incoming: make(chan []byte, 64),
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
		case p.incoming <- packet.Payload:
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

func (p *peer) Receive() <-chan []byte { return p.incoming }
func (p *peer) Done() <-chan struct{}  { return p.done }

func (p *peer) Route() (string, time.Duration, bool) { return p.conn.Route() }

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
func (s SoundCards) Open(ctx context.Context, path voice.Path) (Line, error) {
	route, err := path.StartRoute(ctx, s.ADB)
	if err != nil {
		return nil, err
	}
	l := &line{route: route, adb: s.ADB}
	if l.in, l.capture, err = path.Capture(ctx); err != nil {
		_ = l.Close()
		return nil, err
	}
	if l.out, l.playback, err = path.Playback(ctx); err != nil {
		_ = l.Close()
		return nil, err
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
