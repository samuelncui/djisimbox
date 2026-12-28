// Package local is the simbox.Box with the modems of this machine. It knows which modem has a SIM, keeps the sound
// cards ready, follows the calls, and deletes from the modems what has been dealt with.
package local

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/samuelncui/djisimbox/internal/modem"
	"github.com/samuelncui/djisimbox/internal/simbox"
	"github.com/samuelncui/djisimbox/internal/voice"
)

// Modems is the control of the modems through ModemManager (modem.Client).
type Modems interface {
	Run(context.Context, func(context.Context, modem.Message) error) error
	Delete(context.Context, modem.Message) error
	Devices(ctx context.Context) ([]modem.Device, error)
	Dial(ctx context.Context, modem dbus.ObjectPath, number string) (dbus.ObjectPath, error)
	Accept(ctx context.Context, call dbus.ObjectPath) error
	Hangup(ctx context.Context, call dbus.ObjectPath) error
	SendDTMF(ctx context.Context, call dbus.ObjectPath, digits string) error
	CallState(ctx context.Context, call dbus.ObjectPath) (int32, error)
	DeleteCall(ctx context.Context, modem, call dbus.ObjectPath) error
	SendSMS(ctx context.Context, modem dbus.ObjectPath, number, text string, report func(modem.DeliveryReport)) error
}

// Times are how often a Box looks and how long it waits; tests shorten them.
type Times struct {
	// Look is how often the modems are listed, and Prepare how often their sound cards are looked after: a modem
	// that restarts loses the voice runtime.
	Look, Prepare time.Duration
	// Poll is how often the state of a call is read.
	Poll time.Duration
	// Answer is how long an answered call may take to connect, and Silent how long a modem may give no answer about a
	// call before that counts as over.
	Answer, Silent time.Duration
	// Keep is how long a call that is over stays in the state.
	Keep time.Duration
}

// DefaultTimes are those of the service.
var DefaultTimes = Times{Look: 5 * time.Second, Prepare: 15 * time.Second, Poll: 100 * time.Millisecond, Answer: 5 * time.Second,
	Silent: 5 * time.Second, Keep: time.Minute}

// Box is the simbox.Box of this machine.
type Box struct {
	modems  Modems
	audio   Audio
	log     *slog.Logger
	times   Times
	watcher simbox.Watcher
	// ctx is that of Run.
	ctx context.Context

	// inbox holds the notices until they are released, and releases the IDs of those whose originals are to be deleted.
	inbox    simbox.Outbox[simbox.Notice]
	releases simbox.Outbox[string]

	// publishing keeps the states in order; told is the last one.
	publishing sync.Mutex
	told       *simbox.State

	mu      sync.Mutex
	stopped bool
	tasks   sync.WaitGroup
	// looked is set once the modems were listed, or could not be, which problem tells. devices are those listed last,
	// and cards what is known of their sound, by the modem's place in sysfs.
	looked  bool
	problem simbox.Problem
	devices []modem.Device
	cards   map[string]*card
	calls   []*call
	// originals are the messages of the notices, by ID, and deleted has when the others went: the modem client can
	// hand over once more what it had read just before.
	originals map[string]modem.Message
	deleted   map[string]time.Time
}

// card is what is known about a modem's sound card. Its fields are guarded by Box.mu, but for problem, which belongs
// to look.
type card struct {
	// path is where it is, and paired whether it was found.
	path   voice.Path
	paired bool
	// missing is set when the voice runtime is not installed or cannot be loaded into this modem, and prepared is when
	// that was last looked at.
	missing  bool
	prepared time.Time
	// problem is the last one reported, to report each once.
	problem string
	// use is held by the call that has the card: the end of one must not stop the sound of the next.
	use sync.Mutex
}

// New makes the box for the modems of this machine. audio is nil when nobody is going to make calls with sound.
func New(modems Modems, audio Audio, times Times, logger *slog.Logger) *Box {
	b := &Box{modems: modems, audio: audio, log: logger, times: times, originals: map[string]modem.Message{}, deleted: map[string]time.Time{},
		cards: map[string]*card{}}
	b.releases.Offer = b.delete
	b.inbox.Refused = func(n simbox.Notice, err error) {
		logger.Warn("notice retained for later", "kind", n.Kind, "error", err)
	}
	return b
}

// Run serves the modems until ctx ends or they change, which modem.ErrSourcesChanged tells.
func (b *Box) Run(ctx context.Context, w simbox.Watcher) error {
	ctx, cancel := context.WithCancel(ctx)
	defer b.tasks.Wait()
	defer func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.stopped = true
	}()
	defer cancel()
	b.watcher, b.ctx, b.inbox.Offer = w, ctx, w.Notice
	b.task(func() { b.inbox.Run(ctx) })
	b.task(func() { b.releases.Run(ctx) })
	b.task(func() { b.look(ctx) })
	return b.modems.Run(ctx, b.take)
}

// task runs something that Run waits for; false means that Run is over.
func (b *Box) task(run func()) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopped {
		return false
	}
	b.tasks.Go(run)
	return true
}

// look keeps the list of SIMs up to date.
func (b *Box) look(ctx context.Context) {
	failures := 0
	for {
		// Tell what there is first: a call may be ringing already, and loading the voice runtime can take long.
		devices, err := b.modems.Devices(ctx)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			for _, d := range devices {
				if d.Voice && !b.card(d.Sysfs).paired {
					b.pair(ctx, d)
				}
			}
		}

		// A single failure says little: ModemManager may be busy for a moment.
		if failures++; err == nil {
			failures = 0
		}
		b.mu.Lock()
		switch {
		case err == nil:
			b.looked, b.problem, b.devices = true, "", devices
		case failures > 1:
			b.looked, b.problem, b.devices = true, simbox.ProblemModems, nil
		}
		b.forget()
		b.mu.Unlock()
		b.publish()

		// Then look after the sound cards.
		for _, d := range devices {
			b.prepare(ctx, d)
		}
		b.publish()
		select {
		case <-ctx.Done():
			return
		case <-time.After(b.times.Look):
		}
	}
}

// card returns what is known about the sound card of the modem at a place in sysfs.
func (b *Box) card(sysfs string) *card {
	b.mu.Lock()
	defer b.mu.Unlock()
	c := b.cards[sysfs]
	if c == nil {
		c = &card{}
		b.cards[sysfs] = c
	}
	return c
}

// pair finds the sound card of a modem.
func (b *Box) pair(ctx context.Context, d modem.Device) (voice.Path, error) {
	if b.audio == nil {
		return voice.Path{}, simbox.ErrNoSound
	}
	path, err := b.audio.Pair(ctx, d.Sysfs)
	if err != nil {
		err = fmt.Errorf("%w: %w", simbox.ErrNoSound, err)
	}
	c := b.card(d.Sysfs)
	b.mu.Lock()
	defer b.mu.Unlock()
	c.path, c.paired = path, err == nil
	return path, err
}

// prepare loads the voice runtime into a modem from time to time, because a modem that restarts loses it. The modems
// are left alone during a call, whose sound shares their USB connection.
func (b *Box) prepare(ctx context.Context, d modem.Device) {
	c := b.card(d.Sysfs)
	if b.audio == nil || !d.Voice || time.Since(c.prepared) < b.times.Prepare || b.busy() {
		return
	}
	loaded, err := b.audio.Prepare(ctx, d.Sysfs)
	problem := ""
	missing := errors.Is(err, voice.ErrNoRuntime) || errors.Is(err, voice.ErrNoADB) || errors.Is(err, exec.ErrNotFound)
	switch {
	case err == nil && loaded:
		b.log.Info("voice runtime loaded", "modem", d.Path)
	case err != nil && !missing: // Otherwise voice is not installed, or the modem is not unlocked or not up yet.
		problem = err.Error()
	}
	if problem != "" && problem != c.problem {
		b.log.Warn("voice runtime not loaded", "modem", d.Path, "error", problem)
	}
	c.problem = problem
	b.mu.Lock()
	c.missing, c.prepared = missing, time.Now()
	b.mu.Unlock()
	_, _ = b.pair(ctx, d)
}

// publish tells the watcher the state if it has changed.
func (b *Box) publish() {
	b.publishing.Lock()
	defer b.publishing.Unlock()
	b.mu.Lock()
	if !b.looked {
		b.mu.Unlock()
		return // The SIMs of the calls are not known yet.
	}
	state := simbox.State{Problem: b.problem, SIMs: make([]simbox.SIM, 0, len(b.devices)), Calls: make([]simbox.Call, 0, len(b.calls))}
	for _, d := range b.devices {
		if d.SIMID == "" {
			continue
		}
		c := b.cards[d.Sysfs]
		state.SIMs = append(state.SIMs, simbox.SIM{ICCID: d.SIMID, Number: d.OwnNumber, Online: d.Registered(),
			Calls: d.Voice && c != nil && c.paired && !c.missing})
	}
	slices.SortFunc(state.SIMs, func(a, b simbox.SIM) int { return cmp.Compare(a.ICCID, b.ICCID) })
	for _, c := range b.calls {
		state.Calls = append(state.Calls, c.Call)
	}
	b.mu.Unlock()
	if b.told != nil && reflect.DeepEqual(*b.told, state) {
		return
	}
	b.told = &state
	b.watcher.State(state)
}

// device finds the modem that has a SIM: among those listed a moment ago, or else among those there are now.
func (b *Box) device(ctx context.Context, iccid string) (modem.Device, error) {
	has := func(d modem.Device) bool { return d.SIMID == iccid }
	b.mu.Lock()
	devices := b.devices
	b.mu.Unlock()
	if i := slices.IndexFunc(devices, has); i >= 0 {
		return devices[i], nil
	}
	devices, err := b.modems.Devices(ctx)
	if err != nil {
		return modem.Device{}, fmt.Errorf("%w: %w", simbox.ErrModems, err)
	}
	if i := slices.IndexFunc(devices, has); i >= 0 {
		return devices[i], nil
	}
	return modem.Device{}, simbox.ErrNoSIM
}

// withSound finds the modem that has a SIM, and its sound card.
func (b *Box) withSound(ctx context.Context, iccid string) (modem.Device, voice.Path, error) {
	device, err := b.device(ctx, iccid)
	if err != nil {
		return device, voice.Path{}, err
	}
	c := b.card(device.Sysfs)
	b.mu.Lock()
	path, paired := c.path, c.paired
	b.mu.Unlock()
	if paired {
		return device, path, nil
	}
	path, err = b.pair(ctx, device)
	return device, path, err
}

// Send sends an SMS.
func (b *Box) Send(ctx context.Context, sms simbox.SMS) error {
	device, err := b.device(ctx, sms.ICCID)
	if err != nil {
		return err
	}
	err = b.modems.SendSMS(ctx, device.Path, sms.Number, sms.Text, func(r modem.DeliveryReport) {
		outcome := outcomes[r.Outcome]
		id := sms.ID + "/" + string(outcome)
		b.inbox.Put(id, simbox.Notice{ID: id, Kind: simbox.KindReport, ICCID: sms.ICCID, OwnNumber: device.OwnNumber,
			Report: simbox.Report{SMS: sms.ID, Outcome: outcome, After: r.After}})
	})
	if errors.Is(err, modem.ErrOutcomeUnknown) {
		return fmt.Errorf("%w: %w", simbox.ErrOutcomeUnknown, err)
	}
	return err
}

var outcomes = map[modem.DeliveryOutcome]simbox.Outcome{modem.DeliveryUnconfirmed: simbox.Unconfirmed, modem.Delivered: simbox.Delivered,
	modem.DeliveryRetrying: simbox.Retrying, modem.Undelivered: simbox.Undelivered}
