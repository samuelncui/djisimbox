package local

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/samuelncui/djisimbox/internal/simbox"
	"github.com/samuelncui/djisimbox/internal/voice"
)

// Audio reaches a modem's sound card.
type Audio interface {
	// Prepare loads the voice runtime into the modem when it lacks it and reports whether it did.
	Prepare(ctx context.Context, sysfs string) (bool, error)
	Pair(ctx context.Context, sysfs string) (voice.Path, error)
	// Open starts the sound of a connected call. After an error the line has to be closed as well, unless it is nil:
	// that turns off in the modem what was turned on already, and can take many seconds.
	Open(ctx context.Context, path voice.Path) (Line, error)
}

// Line is the sound of a call until it is closed.
type Line interface {
	simbox.Sound
	// Close stops the streams and the routing; it may be called more than once.
	Close() error
}

// SoundCards are those of the modems plugged in here.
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
	route, err := path.StartRoute()
	if err != nil {
		return nil, err
	}
	l := &line{route: route, adb: s.ADB}
	return l, l.start(ctx, path)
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
