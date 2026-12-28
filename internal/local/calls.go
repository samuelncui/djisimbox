package local

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/samuelncui/djisimbox/internal/modem"
	"github.com/samuelncui/djisimbox/internal/simbox"
	"github.com/samuelncui/djisimbox/internal/voice"
)

// call is a call on one of the modems. Its fields are guarded by Box.mu.
type call struct {
	simbox.Call
	device dbus.ObjectPath
	sysfs  string
	// object is the call in ModemManager; empty until it was placed.
	object dbus.ObjectPath
	// sound is where its sound goes, known once it is answered or placed, and line is there while it is active.
	sound voice.Path
	line  Line
	// answered is when the modem had taken the answer.
	answered time.Time

	// ctx ends with the call, since when is over; tidied closes once nothing is left of it.
	ctx    context.Context
	cancel context.CancelFunc
	over   time.Time
	tidied chan struct{}
}

func (b *Box) newCall(c simbox.Call, device dbus.ObjectPath, sysfs string) *call {
	ctx, cancel := context.WithCancel(b.ctx)
	return &call{Call: c, device: device, sysfs: sysfs, ctx: ctx, cancel: cancel, tidied: make(chan struct{})}
}

// add takes a call into the state; false means that there is one with its ID already.
func (b *Box) add(c *call) bool {
	b.mu.Lock()
	known := b.find(c.ID) != nil
	if !known {
		b.calls = append(b.calls, c)
	}
	b.mu.Unlock()
	if known {
		c.cancel()
		return false
	}
	b.publish()
	return true
}

// find returns a call, or nil; b.mu is held.
func (b *Box) find(id string) *call {
	if i := slices.IndexFunc(b.calls, func(c *call) bool { return c.ID == id }); i >= 0 {
		return b.calls[i]
	}
	return nil
}

// forget drops the calls that have been over for a while; b.mu is held.
func (b *Box) forget() {
	b.calls = slices.DeleteFunc(b.calls, func(c *call) bool { return c.State == simbox.Ended && time.Since(c.over) > b.times.Keep })
}

// busy reports whether there is a call that is not over.
func (b *Box) busy() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.ContainsFunc(b.calls, func(c *call) bool { return c.State != simbox.Ended })
}

// rings takes in a new incoming call.
func (b *Box) rings(m modem.Message) {
	c := b.newCall(simbox.Call{ID: m.SourceKey, ICCID: m.SIMID, Direction: simbox.In, Number: m.Sender, State: simbox.Ringing}, m.Modem, "")
	c.object = m.Path
	if b.add(c) {
		b.task(func() { b.follow(c) })
	}
}

// Dial places a call.
func (b *Box) Dial(ctx context.Context, wanted simbox.Call) error {
	// Without sound the call would be of no use to anyone.
	device, path, err := b.withSound(ctx, wanted.ICCID)
	if err != nil {
		return err
	}

	// From here on it can be hung up, also while the modem is still busy placing it.
	c := b.newCall(simbox.Call{ID: wanted.ID, ICCID: wanted.ICCID, Direction: simbox.Out, Number: wanted.Number, State: simbox.Dialing}, device.Path, device.Sysfs)
	c.sound = path
	if !b.add(c) {
		return fmt.Errorf("dial: a call with this ID was placed already")
	}
	object, err := b.modems.Dial(ctx, device.Path, wanted.Number)
	if err != nil {
		b.end(c, "not placed")
		return err
	}
	b.mu.Lock()
	c.object = object
	ended := c.State == simbox.Ended
	b.mu.Unlock()
	if ended || !b.task(func() { b.follow(c) }) {
		b.hangUp(c)
		return simbox.ErrNoCall
	}
	return nil
}

// Answer takes a ringing call.
func (b *Box) Answer(ctx context.Context, id string) error {
	// Nobody is answered who would then hear nothing.
	b.mu.Lock()
	c := b.find(id)
	ringing := c != nil && c.State == simbox.Ringing
	b.mu.Unlock()
	if !ringing {
		return simbox.ErrNoCall
	}
	device, path, err := b.withSound(ctx, c.ICCID)
	if err != nil {
		return err
	}
	b.mu.Lock()
	if ringing = c.State == simbox.Ringing; ringing {
		c.State, c.sysfs, c.sound = simbox.Connecting, device.Sysfs, path
	}
	b.mu.Unlock()
	if !ringing {
		return simbox.ErrNoCall
	}
	b.publish()

	// The modem may take its time for this. Only then can the call be expected to connect.
	if err := b.modems.Accept(ctx, c.object); err != nil {
		b.end(c, "not answered: "+err.Error())
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	c.answered = time.Now()
	return nil
}

// HangUp ends a call, and waits until nothing is left of it or ctx ends.
func (b *Box) HangUp(ctx context.Context, id string) error {
	b.mu.Lock()
	c := b.find(id)
	b.mu.Unlock()
	if c == nil {
		return nil
	}
	b.end(c, "")
	select {
	case <-c.tidied:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Tones sends DTMF on an active call.
func (b *Box) Tones(ctx context.Context, id, digits string) error {
	b.mu.Lock()
	c := b.find(id)
	active := c != nil && c.State == simbox.Active
	b.mu.Unlock()
	if !active {
		return simbox.ErrNoCall
	}
	return b.modems.SendDTMF(ctx, c.object, digits)
}

// Sound is that of an active call.
func (b *Box) Sound(id string) (simbox.Sound, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if c := b.find(id); c != nil && c.State == simbox.Active {
		return c.line, nil
	}
	return nil, simbox.ErrNoCall
}

// follow watches a call until it is over, and opens its sound once it is connected.
func (b *Box) follow(c *call) {
	answers := time.Now()
	for {
		state, err := b.modems.CallState(c.ctx, c.object)
		if c.ctx.Err() != nil {
			return
		}
		if err == nil {
			answers = time.Now()
		}
		b.mu.Lock()
		phase, answered := c.State, c.answered
		b.mu.Unlock()
		switch {
		case err != nil && time.Since(answers) > b.times.Silent:
			b.end(c, "the modem does not answer")
			return
		case err != nil:
		case state == modem.CallTerminated:
			b.end(c, "")
			return
		case state == modem.CallActive && (phase == simbox.Dialing || phase == simbox.Connecting):
			b.connect(c)
		case phase == simbox.Connecting && !answered.IsZero() && time.Since(answered) > b.times.Answer:
			b.end(c, fmt.Sprintf("not connected after it was answered; still in state %d", state))
			return
		}
		select {
		case <-c.ctx.Done():
			return
		case <-time.After(b.times.Poll):
		}
	}
}

// connect opens the sound of a call that has just been connected. Only then is it active for others.
func (b *Box) connect(c *call) {
	// The call before must have given up the card.
	b.mu.Lock()
	sysfs, path := c.sysfs, c.sound
	b.mu.Unlock()
	lock := &b.card(sysfs).use
	lock.Lock()
	line, err := b.audio.Open(c.ctx, path)

	// Without sound both sides are hung up first, because closing what was opened can take long.
	if err != nil {
		if c.ctx.Err() == nil {
			b.log.Warn("call audio failed", "modem", c.device, "error", err)
		}
		b.end(c, "no sound: "+err.Error())
		if line != nil {
			_ = line.Close()
		}
		lock.Unlock()
		return
	}
	b.mu.Lock()
	ended := c.State == simbox.Ended
	if !ended {
		c.State, c.line = simbox.Active, &heldLine{Line: line, lock: lock}
	}
	b.mu.Unlock()
	if ended {
		_ = line.Close()
		lock.Unlock()
		return
	}
	b.log.Info("call connected", "modem", c.device, "sound_card", path.Card)
	b.publish()
}

// heldLine keeps the sound card of a call until it is closed.
type heldLine struct {
	Line
	lock *sync.Mutex
	once sync.Once
	err  error
}

func (l *heldLine) Close() error {
	l.once.Do(func() {
		l.err = l.Line.Close()
		l.lock.Unlock()
	})
	return l.err
}

// end makes a call over, whoever ended it, and tidies up after it in the background. failure is why it ended when
// neither side hung up.
func (b *Box) end(c *call, failure string) {
	b.mu.Lock()
	if c.State == simbox.Ended {
		b.mu.Unlock()
		return
	}
	c.State, c.Failure, c.over = simbox.Ended, failure, time.Now()
	line := c.line
	b.mu.Unlock()
	c.cancel()
	b.publish()

	// The far end is hung up while the sound is turned off, which can take seconds.
	go func() {
		defer close(c.tidied)
		var both sync.WaitGroup
		both.Go(func() { b.hangUp(c) })
		if line != nil {
			if err := line.Close(); err != nil {
				b.log.Warn("call audio stream failed", "error", err)
			}
		}
		both.Wait()
	}()
}

// hangUp ends a call in ModemManager and takes it off its list.
func (b *Box) hangUp(c *call) {
	b.mu.Lock()
	object := c.object
	b.mu.Unlock()
	if object == "" {
		return // Dial sees to it.
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := b.modems.Hangup(ctx, object); err != nil {
		b.log.Warn("hang up SIM call failed", "modem", c.device, "error", err)
	}
	if err := b.modems.DeleteCall(ctx, c.device, object); err != nil {
		b.log.Debug("delete finished call failed", "modem", c.device, "error", err)
	}
}
