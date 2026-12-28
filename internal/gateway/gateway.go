// Package gateway connects the SIM's phone calls to the recipient's Telegram and
// takes the recipient's commands and button taps from the bot. A ringing SIM rings
// the recipient through the phone-call account; a recipient can also have the
// gateway dial out, call back the last caller, send tones and SMS. Once both sides
// are connected, call audio is bridged between the modem's sound card and the
// Telegram call. One call is handled at a time, the most a Telegram account can hold.
package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/samuelncui/djisimbox/internal/assistant"
	"github.com/samuelncui/djisimbox/internal/config"
	"github.com/samuelncui/djisimbox/internal/jitter"
	"github.com/samuelncui/djisimbox/internal/modem"
	"github.com/samuelncui/djisimbox/internal/telegram"
	"github.com/samuelncui/djisimbox/internal/tgcalls"
	"github.com/samuelncui/djisimbox/internal/voice"
)

// Why a SIM cannot be used, in the terms replies are worded in.
var (
	errNoModem = errors.New("the SIM is not in a connected modem")
	errNoAudio = errors.New("call audio is not ready")
)

// Modem is the call and SMS control the gateway needs from ModemManager.
type Modem interface {
	Devices(ctx context.Context) ([]modem.Device, error)
	Dial(ctx context.Context, modem dbus.ObjectPath, number string) (dbus.ObjectPath, error)
	Accept(ctx context.Context, call dbus.ObjectPath) error
	Hangup(ctx context.Context, call dbus.ObjectPath) error
	SendDTMF(ctx context.Context, call dbus.ObjectPath, digits string) error
	CallState(ctx context.Context, call dbus.ObjectPath) (int32, error)
	DeleteCall(ctx context.Context, modem, call dbus.ObjectPath) error
	SendSMS(ctx context.Context, modem dbus.ObjectPath, number, text string, report func(modem.DeliveryReport)) error
}

// Phone is the Telegram user account that places and takes calls.
type Phone interface {
	// Ring calls a user, for at most wait, and returns once the call is answered and connected.
	// When the user declines, the error is a *tgcalls.DiscardedError. Canceling ctx withdraws the
	// call. A call that fails after ringing started is ended before Ring returns.
	Ring(ctx context.Context, user int64, wait time.Duration) (Peer, error)
	// EndCall hangs up the current Telegram call.
	EndCall(ctx context.Context) error
}

// Chat is the bot, which talks to the recipients (telegram.Bot).
type Chat interface {
	Send(ctx context.Context, chatID, text string, keyboard telegram.Keyboard) (int64, error)
	// Prompt asks for text that comes back as a reply to the prompt.
	Prompt(ctx context.Context, chatID, text string) (int64, error)
	// Edit replaces the text of a message.
	Edit(ctx context.Context, chatID string, messageID int64, text string) error
	ClearKeyboard(ctx context.Context, chatID string, messageID int64) error
	// Answer acknowledges a button press, showing text briefly when it is not empty.
	Answer(ctx context.Context, pressID, text string) error
}

// Peer is a connected Telegram call carrying Opus audio.
type Peer interface {
	Send(opus []byte) error
	Receive() <-chan jitter.Packet
	// Done is closed when the call ends on the Telegram side.
	Done() <-chan struct{}
	// Route reports the media's network path and round-trip time once connected.
	Route() (path string, rtt time.Duration, ok bool)
}

// Audio reaches a modem's sound card.
type Audio interface {
	// Prepare loads the voice runtime into the modem when it lacks it and reports whether it did.
	Prepare(ctx context.Context, sysfs string) (bool, error)
	Pair(ctx context.Context, sysfs string) (voice.Path, error)
	// Open starts audio routing for a connected call and returns its PCM line. When it fails, it
	// calls end to hang up both calls before it cleans up, which can take many seconds.
	Open(ctx context.Context, path voice.Path, end func()) (Line, error)
}

// Line is a connected call's audio: 8 kHz mono PCM in frames of voice.FrameSamples.
type Line interface {
	Read(frame []int16) error
	Write(pcm []int16) error
	// Close stops the streams and the routing; it may be called more than once.
	Close() error
}

// Assistant is the AI that can answer a call.
type Assistant interface {
	// Start connects it to a conversation that follows the owner's rules.
	Start(ctx context.Context, rules string) (Talk, error)
}

// Talk is a conversation of the AI with a caller (assistant.Talk).
type Talk interface {
	// Hear passes on the caller's next sound, and Pause says that none follows for a while.
	Hear(frame []int16) error
	Pause() error
	Tell(notice assistant.Notice) error
	// Events closes when the conversation is over; Result then tells why.
	Events() <-chan any
	Result() (assistant.Usage, error)
	Close()
}

// Ring is an incoming SIM call to forward, with the routing the app resolved for it.
type Ring struct {
	Call modem.Message
	// User is the Telegram user to ring: the first recipient of the SIM's route.
	User  int64
	Label string
	// NoticeOnly leaves the call to its text notice: the SIM is kept out of phone calls.
	NoticeOnly bool
}

// Callback is a Telegram call a recipient placed to the gateway account.
type Callback struct {
	User   int64
	Answer func(ctx context.Context) (Peer, error)
	Reject func(ctx context.Context) error
}

// dial is an outgoing call a recipient asked for.
type dial struct {
	user   int64
	route  config.Route
	number string
}

// job is one call for the Run loop; exactly one field is set.
type job struct {
	ring     *Ring
	dial     *dial
	callback *Callback
}

// caller is the last incoming caller of a recipient, for call-back.
type caller struct {
	number string
	iccid  string
	label  string
}

// session is the call in progress, for tones and hanging up.
type session struct {
	user   int64
	call   dbus.ObjectPath
	cancel context.CancelFunc
}

// Gateway forwards calls; Run handles them one at a time.
type Gateway struct {
	cfg   *config.Config
	modem Modem
	// phone is nil when no account for phone calls is set up.
	phone Phone
	chat  Chat
	audio Audio
	// assistant is nil when no AI is set up.
	assistant Assistant
	log       *slog.Logger
	// requests hands calls to the Run loop.
	requests chan job

	mu      sync.Mutex
	active  *session
	callers map[int64]caller
	// contacts are the numbers each user was in touch with, the latest first.
	contacts map[int64][]string
	// tasks tracks replies and SMS sent outside the call loop; Run waits for them.
	tasks sync.WaitGroup
	// stopped closes when Run ends, for the tasks that would otherwise go on.
	stopped chan struct{}

	// prepared remembers the last runtime problem reported per modem, to report each once.
	prepared map[dbus.ObjectPath]string

	// Timing, shortened by tests.
	prepareEvery time.Duration
	// simLost is how long a SIM must have been unable to receive before its recipients are told. A modem that
	// restarts, or a network that is gone for a moment, is back sooner.
	watchEvery, simLost time.Duration
	ringTimeout         time.Duration
	dialTimeout         time.Duration
	poll                time.Duration
	answerWait          time.Duration
	// smsWait is how long a send stays silent: most report within seconds, and a user
	// who hears nothing for much longer is likely to send the message again.
	smsWait time.Duration
	// resend is the wait before a call record that did not get through is sent again.
	resend time.Duration
	desk   deskTimes
}

// New builds a gateway; phone is nil when phone calls are not set up, which leaves
// the commands that need no call, and helper is nil without an AI that answers calls.
func New(cfg *config.Config, m Modem, phone Phone, chat Chat, audio Audio, helper Assistant, logger *slog.Logger) *Gateway {
	return &Gateway{cfg: cfg, modem: m, phone: phone, chat: chat, audio: audio, assistant: helper, log: logger, desk: defaultDeskTimes, stopped: make(chan struct{}), resend: 15 * time.Second,
		requests: make(chan job), callers: map[int64]caller{}, contacts: map[int64][]string{}, prepared: map[dbus.ObjectPath]string{},
		prepareEvery: 15 * time.Second, watchEvery: 30 * time.Second, simLost: 5 * time.Minute, ringTimeout: 60 * time.Second, dialTimeout: 90 * time.Second,
		poll: 250 * time.Millisecond, answerWait: 5 * time.Second, smsWait: 40 * time.Second}
}

// submit hands a job to an idle Run loop and reports whether it was taken.
func (g *Gateway) submit(j job) bool {
	select {
	case g.requests <- j:
		return true
	default:
		return false
	}
}

// Incoming hands over a ringing SIM call. While another call is in progress it is
// left to the text notice alone, and its caller can still be called back. A NoticeOnly
// call is never touched: it rings until the caller or the network ends it.
func (g *Gateway) Incoming(ring Ring) {
	g.remember(ring)
	if ring.NoticeOnly {
		return
	}
	if !g.submit(job{ring: &ring}) {
		g.log.Info("call arrived during another call; text notice only", "modem", ring.Call.Modem)
	}
}

// remember keeps the recipient's last caller for call-back. A call that cannot be called
// back, without a number or NoticeOnly, leaves nothing to call back, rather than an older caller.
func (g *Gateway) remember(ring Ring) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if ring.Call.Sender == "" || ring.NoticeOnly {
		delete(g.callers, ring.User)
		return
	}
	g.callers[ring.User] = caller{number: ring.Call.Sender, iccid: ring.Call.SIMID, label: ring.Label}
}

// Callback takes a Telegram call a user placed to the account; it reports false when
// the caller is not a recipient or another call is in progress, and the call should be rejected.
func (g *Gateway) Callback(c Callback) bool {
	if len(g.routesFor(c.User)) == 0 {
		return false
	}
	return g.submit(job{callback: &c})
}

// maxContacts is how many numbers are offered when a user is asked for one.
const maxContacts = 5

// contacted remembers that a user called, was called by, or wrote to a number.
func (g *Gateway) contacted(user int64, number string) {
	if number = normalize(number); !dialable.MatchString(number) {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	numbers := slices.DeleteFunc(slices.Clone(g.contacts[user]), func(n string) bool { return n == number })
	numbers = slices.Insert(numbers, 0, number)
	g.contacts[user] = numbers[:min(len(numbers), maxContacts)]
}

// PhoneStopped tells every recipient once that phone calls are off until the account
// signs in again; SMS and the other commands keep working.
func (g *Gateway) PhoneStopped(ctx context.Context) {
	told := map[string]bool{}
	for _, route := range g.cfg.Routes {
		for _, chat := range route.Recipients {
			if told[chat] {
				continue
			}
			told[chat] = true

			// Each recipient is told on its own; one the bot cannot reach does not stop the rest.
			sendCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			if _, err := g.chat.Send(sendCtx, chat, g.words().phoneStopped, nil); err != nil {
				g.log.Warn("notice that phone calls stopped not sent", "error", err)
			}
			cancel()
		}
	}
}

// Run handles calls until ctx ends, and keeps the voice runtime loaded in every modem.
func (g *Gateway) Run(ctx context.Context) error {
	defer g.tasks.Wait()
	defer close(g.stopped)
	g.tasks.Go(func() { g.watchSIMs(ctx) })
	if g.phone != nil {
		g.tasks.Go(func() { g.keepPrepared(ctx) })
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case j := <-g.requests:
			g.handle(ctx, j)
		}
	}
}

// keepPrepared loads the runtime into modems that lack it: on start, and periodically,
// because a modem reboot clears it and modems can be plugged in at any time. It leaves the
// modems alone during a call, whose audio shares their USB connection.
func (g *Gateway) keepPrepared(ctx context.Context) {
	for {
		if !g.busy() {
			g.prepare(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(g.prepareEvery):
		}
	}
}

func (g *Gateway) prepare(ctx context.Context) {
	devices, err := g.modem.Devices(ctx)
	if err != nil {
		return
	}
	for _, device := range devices {
		loaded, err := g.audio.Prepare(ctx, device.Sysfs)
		problem := ""
		switch {
		case err == nil && loaded:
			g.log.Info("voice runtime loaded", "modem", device.Path)
		case errors.Is(err, voice.ErrNoRuntime), errors.Is(err, voice.ErrNoADB):
			// Voice not installed, or the modem is not unlocked or not up yet.
		case err != nil:
			problem = err.Error()
		}
		if problem != "" && g.prepared[device.Path] != problem {
			g.log.Warn("voice runtime not loaded", "modem", device.Path, "error", problem)
		}
		g.prepared[device.Path] = problem
	}
}

func (g *Gateway) handle(ctx context.Context, j job) {
	user := int64(0)
	switch {
	case j.ring != nil:
		user = j.ring.User
	case j.dial != nil:
		user = j.dial.user
	case j.callback != nil:
		user = j.callback.User
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	g.mu.Lock()
	g.active = &session{user: user, cancel: cancel}
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		g.active = nil
		g.mu.Unlock()
	}()

	switch {
	case j.ring != nil:
		g.incoming(ctx, *j.ring)
	case j.dial != nil:
		g.outgoing(ctx, *j.dial)
	case j.callback != nil:
		g.callBack(ctx, *j.callback)
	}
}

func (g *Gateway) incoming(ctx context.Context, ring Ring) {
	call := ring.Call
	_, path, err := g.lineFor(ctx, func(d modem.Device) bool { return d.Path == call.Modem })
	if err != nil {
		g.log.Warn("call audio unavailable; text notice only", "modem", call.Modem, "error", err)
		return
	}

	// The text notice, sent meanwhile, carries the caller's number, which the Telegram call cannot show.
	record := telegram.CallRecord{Language: g.cfg.Language, Label: ring.Label, Number: call.Sender}
	defer func() { g.sendRecord(ctx, ring.User, record) }()

	// The notice can come late, from a modem side that had no connection meanwhile. Nobody is rung for a call that is over.
	if g.callEnded(ctx, call.Path) {
		g.log.Info("incoming call: already over", "modem", call.Modem)
		g.hangup(ctx, call) // Only removes the ended call from the modem's list.
		record.Outcome = telegram.Missed
		return
	}

	// The assistant takes the call on a SIM that has rules for it, and the recipient when it cannot.
	if talk := g.startAssistant(ctx, call, ring.User); talk != nil {
		g.assisted(ctx, ring, path, talk, &record)
		return
	}
	g.log.Info("incoming call: ringing the recipient on Telegram", "modem", call.Modem)
	peer, outcome, problem := g.ring(ctx, call, ring.User)
	record.Outcome, record.Problem = outcome, problem
	if peer == nil {
		return
	}
	g.log.Info("incoming call: answered on Telegram", "modem", call.Modem)
	record.Duration, record.Outcome = g.connect(ctx, call, path, peer, ring.Label)
}

// outgoing rings the user first, and dials the number once they answer.
func (g *Gateway) outgoing(ctx context.Context, d dial) {
	device, path, err := g.lineFor(ctx, func(dev modem.Device) bool { return dev.SIMID == d.route.ICCID })
	if err != nil {
		g.log.Warn("outgoing call: call audio unavailable", "error", err)
		g.send(ctx, d.user, fmt.Sprintf(g.words().unavailable, g.cause(err)))
		return
	}
	g.log.Info("outgoing call: ringing the recipient on Telegram", "modem", device.Path)
	peer, err := g.phone.Ring(ctx, d.user, g.ringTimeout)
	if err != nil {
		g.log.Info("outgoing call canceled: Telegram call not connected", "error", err)
		if problem := g.callProblem(err); problem != "" {
			g.send(ctx, d.user, problem)
		}
		return
	}
	g.log.Info("outgoing call: answered on Telegram", "modem", device.Path)
	g.place(ctx, peer, device, path, d.route, d.number)
}

// callBack answers the user's Telegram call and dials their last caller.
func (g *Gateway) callBack(ctx context.Context, c Callback) {
	g.mu.Lock()
	last, ok := g.callers[c.User]
	g.mu.Unlock()
	reject := func(text string) {
		rejectCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = c.Reject(rejectCtx)
		g.send(ctx, c.User, text)
	}
	if !ok {
		reject(g.words().noCallback)
		return
	}
	i := slices.IndexFunc(g.cfg.Routes, func(r config.Route) bool { return r.ICCID == last.iccid })
	if i < 0 {
		reject(g.words().noCallback)
		return
	}
	device, path, err := g.lineFor(ctx, func(dev modem.Device) bool { return dev.SIMID == last.iccid })
	if err != nil {
		g.log.Warn("call-back: call audio unavailable", "error", err)
		reject(fmt.Sprintf(g.words().unavailable, g.cause(err)))
		return
	}
	peer, err := c.Answer(ctx)
	if err != nil {
		g.log.Warn("answer Telegram call failed", "error", err)
		if problem := g.callProblem(err); problem != "" {
			g.send(ctx, c.User, problem)
		}
		return
	}
	g.log.Info("call-back: answered the recipient's Telegram call", "modem", device.Path)
	g.place(ctx, peer, device, path, g.cfg.Routes[i], last.number)
}

// place dials a number on a connected Telegram call, plays a ringback tone until
// the far end answers, then bridges audio. It ends both calls before it sends the record.
func (g *Gateway) place(ctx context.Context, peer Peer, device modem.Device, path voice.Path,
	route config.Route, number string) {
	record := telegram.CallRecord{Language: g.cfg.Language, Outgoing: true, Number: number, Outcome: telegram.Failed,
		Label: route.Label(g.cfg.Language, device.OwnNumber)}
	defer func() { g.sendRecord(ctx, g.activeUser(), record) }()

	// Dial, and from then on end both calls however this ends.
	callPath, err := g.modem.Dial(ctx, device.Path, number)
	if err != nil {
		g.log.Warn("dial failed", "modem", device.Path, "error", err)
		g.endTelegram(ctx)
		return
	}
	end := sync.OnceFunc(func() { g.endCalls(ctx, modem.Message{Modem: device.Path, Path: callPath}) })
	defer end()
	g.setCall(callPath)
	g.contacted(g.activeUser(), number)
	g.log.Info("dialing; playing ringback on Telegram", "modem", device.Path)

	// Let the user hear the call ring until the far end answers or the call ends.
	dialed := time.Now()
	state := g.ringback(ctx, peer, callPath)
	waited := int64(time.Since(dialed) / time.Second)
	switch state {
	case modem.CallActive:
		g.log.Info("far end answered", "modem", device.Path, "dial_seconds", waited)
	case modem.CallTerminated:
		g.log.Info("far end did not answer: busy, rejected or unreachable", "modem", device.Path, "dial_seconds", waited)
		record.Outcome = telegram.Missed
		return
	default:
		g.log.Info("dialing stopped before the far end answered", "modem", device.Path, "dial_seconds", waited)
		return
	}

	// Carry the conversation.
	line, err := g.audio.Open(ctx, path, end)
	if err != nil {
		g.log.Warn("call audio failed", "modem", device.Path, "error", err)
		return
	}
	g.log.Info("outgoing call connected", "modem", device.Path, "sound_card", path.Card)
	defer g.keypad(ctx, g.activeUser(), record.Label, number)()
	reason, duration, stats := g.bridge(ctx, line, new(voice.Leveler), peer, callPath, end)
	record.Duration, record.Outcome = duration, telegram.Answered
	g.report(device.Path, reason, duration, stats)
}

// lineFor finds the modem matching a condition and its call-audio path.
func (g *Gateway) lineFor(ctx context.Context, match func(modem.Device) bool) (modem.Device, voice.Path, error) {
	devices, err := g.modem.Devices(ctx)
	if err != nil {
		return modem.Device{}, voice.Path{}, err
	}
	for _, device := range devices {
		if match(device) {
			path, err := g.audio.Pair(ctx, device.Sysfs)
			if err != nil {
				err = fmt.Errorf("%w: %w", errNoAudio, err)
			}
			return device, path, err
		}
	}
	return modem.Device{}, voice.Path{}, errNoModem
}

// ring calls the user on Telegram while the SIM call rings. It returns the connected
// peer, or nil, how the call ended and, when Telegram failed, what to tell the user.
func (g *Gateway) ring(ctx context.Context, call modem.Message, user int64) (Peer, telegram.Outcome, string) {
	ringCtx, stop := context.WithCancel(ctx)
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
	peer, err := g.phone.Ring(ringCtx, user, g.ringTimeout)
	stop()
	<-watching

	select {
	case <-callerGone:
		g.log.Info("incoming call: caller hung up while ringing", "modem", call.Modem)
		if peer != nil {
			g.endTelegram(ctx)
		}
		g.hangup(ctx, call) // Only removes the ended call from the modem's list.
		return nil, telegram.Missed, ""
	default:
	}
	if err == nil {
		return peer, telegram.Answered, ""
	}
	var discarded *tgcalls.DiscardedError
	if errors.As(err, &discarded) && discarded.Known &&
		(discarded.Reason == tgcalls.DiscardBusy || discarded.Reason == tgcalls.DiscardHangup) {
		// Declined on Telegram: end the SIM call so the caller hears it.
		g.log.Info("incoming call: declined on Telegram", "modem", call.Modem)
		g.hangup(ctx, call)
		return nil, telegram.Declined, ""
	}
	g.log.Info("Telegram call not connected", "error", err)
	if problem := g.callProblem(err); problem != "" {
		return nil, telegram.Failed, problem
	}
	return nil, telegram.Missed, ""
}

// callProblem tells why a Telegram call could not be placed or connected; "" when
// the user declined it, did not answer, or it was withdrawn.
func (g *Gateway) callProblem(err error) string {
	var discarded *tgcalls.DiscardedError
	switch {
	case errors.Is(err, errNoMedia):
		return g.words().noMedia
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return ""
	case errors.As(err, &discarded) && discarded.Known && discarded.Reason != tgcalls.DiscardDisconnect:
		return ""
	case telegram.ReasonOf(err) == telegram.ReasonWithdrawn:
		return ""
	}
	return g.reasonText(telegram.ReasonOf(err))
}

// reasonText words a reason the Telegram account gives for a failed call.
func (g *Gateway) reasonText(reason telegram.Reason) string { return g.words().callReasons[reason] }

// cause words why a SIM cannot be used; what the user cannot act on is left to the log.
func (g *Gateway) cause(err error) string {
	switch {
	case errors.Is(err, errNoModem):
		return g.words().noModem
	case errors.Is(err, errNoAudio):
		return g.words().noAudio
	}
	return g.words().seeLog
}

// connect answers the SIM call, bridges audio until either side hangs up and ends both
// calls; label names the SIM on the keypad shown meanwhile.
func (g *Gateway) connect(ctx context.Context, call modem.Message, path voice.Path, peer Peer, label string) (time.Duration, telegram.Outcome) {
	// Answer the caller, and end both calls however this ends.
	end := sync.OnceFunc(func() { g.endCalls(ctx, call) })
	defer end()
	line := g.answer(ctx, call, path, end)
	if line == nil {
		return 0, telegram.Failed
	}

	// Carry the conversation.
	g.contacted(g.activeUser(), call.Sender)
	defer g.keypad(ctx, g.activeUser(), label, call.Sender)()
	reason, duration, stats := g.bridge(ctx, line, new(voice.Leveler), peer, call.Path, end)
	g.report(call.Modem, reason, duration, stats)
	return duration, telegram.Answered
}

// answer takes the SIM call and returns its audio, or nil when it did not connect; end hangs up both calls.
func (g *Gateway) answer(ctx context.Context, call modem.Message, path voice.Path, end func()) Line {
	// Take the call.
	if err := g.modem.Accept(ctx, call.Path); err != nil {
		g.log.Warn("answer SIM call failed", "modem", call.Modem, "error", err)
		return nil
	}
	g.setCall(call.Path)
	if err := g.waitActive(ctx, call.Path); err != nil {
		g.log.Warn("SIM call did not connect", "modem", call.Modem, "error", err)
		return nil
	}

	// Its audio can only be routed once it is connected.
	line, err := g.audio.Open(ctx, path, end)
	if err != nil {
		g.log.Warn("call audio failed", "modem", call.Modem, "error", err)
		return nil
	}
	g.log.Info("call connected", "modem", call.Modem, "sound_card", path.Card)
	return line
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

func (g *Gateway) setCall(call dbus.ObjectPath) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active != nil {
		g.active.call = call
	}
}

// busy reports whether a call is in progress.
func (g *Gateway) busy() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.active != nil
}

func (g *Gateway) activeUser() int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active == nil {
		return 0
	}
	return g.active.user
}

// Cleanup runs on its own bounded context so a shutdown or /hangup still hangs up both sides.

// endCalls hangs up the SIM call and the Telegram call, both at once: whoever is still
// on the line hears only silence until their side ends.
func (g *Gateway) endCalls(ctx context.Context, call modem.Message) {
	var sides sync.WaitGroup
	sides.Go(func() { g.hangup(ctx, call) })
	sides.Go(func() { g.endTelegram(ctx) })
	sides.Wait()
}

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
	if err := g.phone.EndCall(ctx); err != nil {
		g.log.Warn("hang up Telegram call failed", "error", err)
	}
}

// sendRecord sends a call's record. One with a conversation may hold the only copy of a message for the user, so
// it is sent in the background until it arrives.
func (g *Gateway) sendRecord(ctx context.Context, user int64, record telegram.CallRecord) {
	parts := telegram.FormatCallRecord(record)
	switch {
	case user == 0:
	case len(record.Conversation) > 0:
		g.tasks.Go(func() { g.deliver(user, parts) })
	default:
		g.sendParts(ctx, user, parts)
	}
}

// deliver sends a text about a call as sendParts does, but tries again until Telegram takes it, refuses it for
// good, or the service stops.
func (g *Gateway) deliver(user int64, parts []string) {
	keyboard := telegram.NoticeKeyboard(g.cfg.Language, parts[0], true)
	for i := 0; i < len(parts); {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_, err := g.chat.Send(ctx, strconv.FormatInt(user, 10), parts[i], keyboard)
		cancel()
		var failure *telegram.Error
		if err == nil || errors.As(err, &failure) && failure.Permanent {
			if err != nil {
				g.log.Warn("call record not sent", "error", err)
			}
			i, keyboard = i+1, nil
			continue
		}
		g.log.Warn("call record not sent yet", "error", err)
		select {
		case <-g.stopped:
			return
		case <-time.After(g.resend):
		}
	}
}

// sendParts sends a text about a call, with the buttons for its number under the first part.
func (g *Gateway) sendParts(ctx context.Context, user int64, parts []string) {
	keyboard := telegram.NoticeKeyboard(g.cfg.Language, parts[0], true)
	for _, part := range parts {
		g.sendWith(ctx, user, part, keyboard)
		keyboard = nil
	}
}

func (g *Gateway) send(ctx context.Context, user int64, text string) {
	g.sendWith(ctx, user, text, nil)
}

func (g *Gateway) sendWith(ctx context.Context, user int64, text string, keyboard telegram.Keyboard) int64 {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	id, err := g.chat.Send(ctx, strconv.FormatInt(user, 10), text, keyboard)
	if err != nil {
		g.log.Warn("reply not sent", "error", err)
	}
	return id
}

// keypad shows the keypad and a hang-up button while a call is connected; the
// returned function takes them away again. The message is sent in the background, so the
// conversation does not wait for it.
func (g *Gateway) keypad(ctx context.Context, user int64, label, number string) func() {
	sent := make(chan int64, 1)
	go func() {
		sent <- g.sendWith(ctx, user, telegram.FormatInCall(g.cfg.Language, label, number), telegram.Keypad(g.cfg.Language))
	}()
	return func() {
		id := <-sent
		if id == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := g.chat.ClearKeyboard(ctx, strconv.FormatInt(user, 10), id); err != nil {
			g.log.Debug("keypad not removed", "error", err)
		}
	}
}
