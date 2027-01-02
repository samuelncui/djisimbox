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

	"github.com/samuelncui/djisimbox/internal/agent"
	"github.com/samuelncui/djisimbox/internal/assistant"
	"github.com/samuelncui/djisimbox/internal/config"
	"github.com/samuelncui/djisimbox/internal/jitter"
	"github.com/samuelncui/djisimbox/internal/simbox"
	"github.com/samuelncui/djisimbox/internal/telegram"
	"github.com/samuelncui/djisimbox/internal/tgcalls"
	"github.com/samuelncui/djisimbox/internal/voice"
)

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
	// Edit replaces the text of a message, and the buttons under it.
	Edit(ctx context.Context, chatID string, messageID int64, text string, keyboard telegram.Keyboard) error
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

// Assistant is the AI that can talk on a call.
type Assistant interface {
	// Start connects it for a call.
	Start(ctx context.Context, brief assistant.Brief) (Talk, error)
}

// Talk is a conversation of the AI on a call (assistant.Talk).
type Talk interface {
	// Hear passes on the next sound of the other party, and Pause says that none follows for a while.
	Hear(frame []int16) error
	Pause() error
	Tell(notice assistant.Notice) error
	// Events closes when the conversation is over; Result then tells why.
	Events() <-chan any
	Result() (assistant.Usage, error)
	Close()
}

// ring is an incoming SIM call to forward, with the routing resolved for it.
type ring struct {
	call simbox.Call
	// user is the Telegram user to ring: the first recipient of the SIM's route.
	user  int64
	label string
	// noticeOnly leaves the call to its text notice: the SIM is kept out of phone calls.
	noticeOnly bool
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
	ring     *ring
	dial     *dial
	callback *Callback
	errand   *errand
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
	call   string
	cancel context.CancelFunc
}

// Gateway forwards calls; Run handles them one at a time.
type Gateway struct {
	cfg *config.Config
	box simbox.Box
	// live is the box's latest state.
	live simbox.Live
	// phone is nil when no account for phone calls is set up.
	phone Phone
	chat  Chat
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
	// rung are the ringing calls that were seen, and sent the SMS whose delivery may still be reported.
	rung map[string]bool
	sent []sentSMS
	// tasks tracks replies and SMS sent outside the call loop; Run waits for them.
	tasks sync.WaitGroup
	// stopped closes when Run ends, for the tasks that would otherwise go on.
	stopped chan struct{}

	// Timing, shortened by tests.
	// simLost is how long a SIM must have been unable to receive before its recipients are told. A modem that
	// restarts, or a network that is gone for a moment, is back sooner.
	watchEvery, simLost time.Duration
	ringTimeout         time.Duration
	dialTimeout         time.Duration
	// poll is how often the network path of a Telegram call is looked at.
	poll time.Duration
	// answerWait bounds the wait for an answered call to connect. The box gives up sooner by itself.
	answerWait time.Duration
	// smsWait is how long a send stays silent: most report within seconds, and a user
	// who hears nothing for much longer is likely to send the message again.
	smsWait time.Duration
	// resend is the wait before a call record that did not get through is sent again.
	resend time.Duration
	// desk is for the calls that the assistant answers, and errand for those it makes.
	desk, errand deskTimes
	// approval is how long the user may take to approve a call that an agent wants made at once, tooLate how long after
	// its time a later one is still made, and tick how often the clock is looked at for that.
	approval, tooLate, tick time.Duration
	// doubleTap is how soon after an approval a tap on the same spot is taken for a part of it.
	doubleTap time.Duration
	errands   errands
	// resumed are the errands of an earlier run of the program, which Run attends to.
	resumed []*errand
}

// New builds a gateway; phone is nil when phone calls are not set up, which leaves
// the commands that need no call, and helper is nil without an AI for calls.
func New(cfg *config.Config, box simbox.Box, phone Phone, chat Chat, helper Assistant, logger *slog.Logger) *Gateway {
	g := &Gateway{cfg: cfg, box: box, phone: phone, chat: chat, assistant: helper, log: logger, desk: defaultDeskTimes, errand: defaultErrandTimes, approval: agent.ApprovalTime, tooLate: tooLate, tick: time.Second, doubleTap: 2 * time.Second, stopped: make(chan struct{}), resend: 15 * time.Second,
		requests: make(chan job), callers: map[int64]caller{}, contacts: map[int64][]string{}, rung: map[string]bool{},
		watchEvery: 30 * time.Second, simLost: 5 * time.Minute, ringTimeout: 60 * time.Second, dialTimeout: 90 * time.Second,
		poll: 250 * time.Millisecond, answerWait: 30 * time.Second, smsWait: 40 * time.Second}
	g.errands.path = appointmentsPath(cfg)
	if err := g.loadErrands(); err != nil {
		logger.Error("the calls for a later time cannot be read or kept", "error", err)
	}
	g.resumed = slices.Clone(g.errands.list)
	return g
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

// State takes the latest state of the box, and forwards the calls that have begun to ring.
func (g *Gateway) State(s simbox.State) {
	// See which calls are new.
	g.live.Set(s)
	var fresh []simbox.Call
	g.mu.Lock()
	rung := make(map[string]bool, len(s.Calls))
	for _, call := range s.Calls {
		rung[call.ID] = true
		if call.State == simbox.Ringing && !g.rung[call.ID] {
			fresh = append(fresh, call)
		}
	}
	g.rung = rung
	g.mu.Unlock()

	// Ring the first recipient of the SIM. An unknown SIM has none, and without the phone account nobody can be rung.
	for _, call := range fresh {
		route, known := g.cfg.Route(call.ICCID)
		if g.phone == nil || !known {
			continue
		}
		user, err := strconv.ParseInt(route.Recipients[0], 10, 64)
		if err != nil {
			continue
		}
		g.incomingCall(ring{call: call, user: user, label: g.labelFor(route), noticeOnly: route.CallsOff()})
	}
}

// incomingCall hands over a ringing SIM call. While another call is in progress it is
// left to the text notice alone, and its caller can still be called back. A noticeOnly
// call is never touched: it rings until the caller or the network ends it.
func (g *Gateway) incomingCall(r ring) {
	g.remember(r)
	if r.noticeOnly {
		return
	}
	if !g.submit(job{ring: &r}) {
		g.log.Info("call arrived during another call; text notice only", "sim_suffix", suffix(r.call.ICCID))
	}
}

// suffix is what the log may have of an ICCID.
func suffix(iccid string) string { return iccid[max(len(iccid)-4, 0):] }

// remember keeps the recipient's last caller for call-back. A call that cannot be called
// back, without a number or noticeOnly, leaves nothing to call back, rather than an older caller.
func (g *Gateway) remember(r ring) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if r.call.Number == "" || r.noticeOnly {
		delete(g.callers, r.user)
		return
	}
	g.callers[r.user] = caller{number: r.call.Number, iccid: r.call.ICCID, label: r.label}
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

// Run handles calls until ctx ends.
func (g *Gateway) Run(ctx context.Context) error {
	defer g.tasks.Wait()
	defer close(g.stopped)
	g.tasks.Go(func() { g.watchSIMs(ctx) })
	for _, e := range g.resumed {
		g.tasks.Go(func() { g.resume(e) })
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

func (g *Gateway) handle(ctx context.Context, j job) {
	user := int64(0)
	switch {
	case j.ring != nil:
		user = j.ring.user
	case j.dial != nil:
		user = j.dial.user
	case j.callback != nil:
		user = j.callback.User
	case j.errand != nil:
		user = j.errand.user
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
	case j.errand != nil:
		g.run(ctx, j.errand)
	}
}

func (g *Gateway) incoming(ctx context.Context, r ring) {
	if err := g.ready(r.call.ICCID); err != nil {
		g.log.Warn("incoming call: text notice only", "sim_suffix", suffix(r.call.ICCID), "error", err)
		return
	}

	// The text notice, sent meanwhile, carries the caller's number, which the Telegram call cannot show.
	record := telegram.CallRecord{Language: g.cfg.Language, Label: r.label, Number: r.call.Number}
	defer func() { g.sendRecord(ctx, r.user, record) }()

	// The assistant takes the call on a SIM that has rules for it, and the recipient when it cannot.
	if talk := g.startAssistant(ctx, r.call, r.user); talk != nil {
		g.assisted(ctx, r, talk, &record)
		return
	}
	g.log.Info("incoming call: ringing the recipient on Telegram", "sim_suffix", suffix(r.call.ICCID))
	peer, outcome, problem := g.ring(ctx, r.call, r.user)
	record.Outcome, record.Problem = outcome, problem
	if peer == nil {
		return
	}
	g.log.Info("incoming call: answered on Telegram", "sim_suffix", suffix(r.call.ICCID))
	record.Duration, record.Outcome = g.connect(ctx, r.call, peer, r.label)
}

// ready tells why no call with sound can go through a SIM now, or nil.
func (g *Gateway) ready(iccid string) error {
	state, known := g.live.State()
	sim, found := g.live.SIM(iccid)
	switch {
	case !known:
		return fmt.Errorf("%w yet", simbox.ErrModems)
	case state.Problem == simbox.ProblemLink:
		return simbox.ErrUnreachable
	case state.Problem != "":
		return simbox.ErrModems
	case !found:
		return simbox.ErrNoSIM
	case !sim.Calls:
		return simbox.ErrNoSound
	}
	return nil
}

// outgoing rings the user first, and dials the number once they answer.
func (g *Gateway) outgoing(ctx context.Context, d dial) {
	sim := suffix(d.route.ICCID)
	if err := g.ready(d.route.ICCID); err != nil {
		g.log.Warn("outgoing call: not possible now", "sim_suffix", sim, "error", err)
		g.send(ctx, d.user, fmt.Sprintf(g.words().unavailable, g.cause(err)))
		return
	}
	g.log.Info("outgoing call: ringing the recipient on Telegram", "sim_suffix", sim)
	peer, err := g.phone.Ring(ctx, d.user, g.ringTimeout)
	if err != nil {
		g.log.Info("outgoing call canceled: Telegram call not connected", "error", err)
		if problem := g.callProblem(err); problem != "" {
			g.send(ctx, d.user, problem)
		}
		return
	}
	g.log.Info("outgoing call: answered on Telegram", "sim_suffix", sim)
	g.place(ctx, peer, d.route, d.number)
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
	if err := g.ready(last.iccid); err != nil {
		g.log.Warn("call-back: not possible now", "sim_suffix", suffix(last.iccid), "error", err)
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
	g.log.Info("call-back: answered the recipient's Telegram call", "sim_suffix", suffix(last.iccid))
	g.place(ctx, peer, g.cfg.Routes[i], last.number)
}

// place dials a number on a connected Telegram call, plays a ringback tone until
// the far end answers, then bridges audio. It ends both calls before it sends the record.
func (g *Gateway) place(ctx context.Context, peer Peer, route config.Route, number string) {
	sim := suffix(route.ICCID)
	record := telegram.CallRecord{Language: g.cfg.Language, Outgoing: true, Number: number, Outcome: telegram.Failed,
		Label: g.labelFor(route)}
	defer func() { g.sendRecord(ctx, g.activeUser(), record) }()

	// Dial, and let the user hear the call ring until the far end answers or the call ends.
	call := simbox.Call{ID: simbox.NewID(), ICCID: route.ICCID, Direction: simbox.Out, Number: number, State: simbox.Dialing}
	end := sync.OnceFunc(func() { g.endCalls(ctx, call) })
	defer end()
	sound, outcome := g.reach(ctx, call, func(ctx context.Context) (simbox.Call, bool) { return g.ringback(ctx, peer, call) })
	if sound == nil {
		record.Outcome = outcome
		return
	}

	// Carry the conversation.
	defer g.keypad(ctx, g.activeUser(), record.Label, number)()
	reason, duration, stats := g.bridge(ctx, sound, new(voice.Leveler), peer, call.ID, end)
	record.Duration, record.Outcome = duration, telegram.Answered
	g.report(sim, reason, duration, stats)
}

// reach dials a call and returns its sound once the far end has answered, or nil and how it ended. wait is for what
// happens meanwhile: it returns the call once it was answered or has ended, and false when nobody waits any longer. The
// call has to be hung up in any case, also when nobody can tell whether it was placed.
func (g *Gateway) reach(ctx context.Context, call simbox.Call, wait func(context.Context) (simbox.Call, bool)) (simbox.Sound, telegram.Outcome) {
	// Dial.
	sim := suffix(call.ICCID)
	if err := g.box.Dial(ctx, call); err != nil {
		g.log.Warn("dial failed", "sim_suffix", sim, "error", err)
		return nil, telegram.Failed
	}
	g.setCall(call.ID)
	g.contacted(g.activeUser(), call.Number)
	g.log.Info("dialing", "sim_suffix", sim)

	// Wait for the far end.
	dialed := time.Now()
	waiting, cancel := context.WithTimeout(ctx, g.dialTimeout)
	defer cancel()
	call, reached := wait(waiting)
	waited := int64(time.Since(dialed) / time.Second)
	switch {
	case !reached:
		g.log.Info("dialing stopped before the far end answered", "sim_suffix", sim, "dial_seconds", waited)
		return nil, telegram.Failed
	case call.State == simbox.Ended && call.Failure == "":
		g.log.Info("far end did not answer: busy, rejected or unreachable", "sim_suffix", sim, "dial_seconds", waited)
		return nil, telegram.Missed
	case call.State == simbox.Ended:
		g.log.Warn("outgoing call failed", "sim_suffix", sim, "dial_seconds", waited, "error", call.Failure)
		return nil, telegram.Failed
	}
	g.log.Info("far end answered", "sim_suffix", sim, "dial_seconds", waited)

	// Its sound is there by now.
	sound, err := g.box.Sound(call.ID)
	if err != nil {
		g.log.Warn("call audio failed", "sim_suffix", sim, "error", err)
		return nil, telegram.Failed
	}
	g.log.Info("outgoing call connected", "sim_suffix", sim)
	return sound, telegram.Answered
}

// ring calls the user on Telegram while the SIM call rings. It returns the connected
// peer, or nil, how the call ended and, when Telegram failed, what to tell the user.
func (g *Gateway) ring(ctx context.Context, call simbox.Call, user int64) (Peer, telegram.Outcome, string) {
	ringCtx, stop := context.WithCancel(ctx)
	defer stop()

	// Withdraw the Telegram call if the caller hangs up first.
	callerGone := make(chan struct{})
	watching := make(chan struct{})
	go func() {
		defer close(watching)
		if _, err := g.live.Wait(ringCtx, call.ID, simbox.Ended); err == nil {
			close(callerGone)
			stop()
		}
	}()
	peer, err := g.phone.Ring(ringCtx, user, g.ringTimeout)
	stop()
	<-watching

	select {
	case <-callerGone:
		g.log.Info("incoming call: caller hung up while ringing", "sim_suffix", suffix(call.ICCID))
		if peer != nil {
			g.endTelegram(ctx)
		}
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
		g.log.Info("incoming call: declined on Telegram", "sim_suffix", suffix(call.ICCID))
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
	case errors.Is(err, simbox.ErrNoSIM):
		return g.words().noModem
	case errors.Is(err, simbox.ErrNoSound):
		return g.words().noAudio
	case errors.Is(err, simbox.ErrUnreachable):
		return g.words().noLink
	}
	return g.words().seeLog
}

// connect answers the SIM call, bridges audio until either side hangs up and ends both
// calls; label names the SIM on the keypad shown meanwhile.
func (g *Gateway) connect(ctx context.Context, call simbox.Call, peer Peer, label string) (time.Duration, telegram.Outcome) {
	// Answer the caller, and end both calls however this ends.
	end := sync.OnceFunc(func() { g.endCalls(ctx, call) })
	defer end()
	sound := g.answer(ctx, call)
	if sound == nil {
		return 0, telegram.Failed
	}

	// Carry the conversation.
	g.contacted(g.activeUser(), call.Number)
	defer g.keypad(ctx, g.activeUser(), label, call.Number)()
	reason, duration, stats := g.bridge(ctx, sound, new(voice.Leveler), peer, call.ID, end)
	g.report(suffix(call.ICCID), reason, duration, stats)
	return duration, telegram.Answered
}

// answer takes the SIM call and returns its sound, or nil when it did not connect.
func (g *Gateway) answer(ctx context.Context, call simbox.Call) simbox.Sound {
	// Take the call.
	sim := suffix(call.ICCID)
	if err := g.box.Answer(ctx, call.ID); err != nil {
		g.log.Warn("answer SIM call failed", "sim_suffix", sim, "error", err)
		return nil
	}
	g.setCall(call.ID)

	// It is active once it is connected and its sound is there.
	waiting, cancel := context.WithTimeout(ctx, g.answerWait)
	defer cancel()
	now, err := g.live.Wait(waiting, call.ID, simbox.Active, simbox.Ended)
	if err != nil || now.State == simbox.Ended {
		g.log.Warn("SIM call did not connect", "sim_suffix", sim, "failure", now.Failure, "error", err)
		return nil
	}
	sound, err := g.box.Sound(call.ID)
	if err != nil {
		g.log.Warn("call audio failed", "sim_suffix", sim, "error", err)
		return nil
	}
	g.log.Info("call connected", "sim_suffix", sim)
	return sound
}

func (g *Gateway) setCall(call string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active != nil {
		g.active.call = call
	}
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
func (g *Gateway) endCalls(ctx context.Context, call simbox.Call) {
	var sides sync.WaitGroup
	sides.Go(func() { g.hangup(ctx, call) })
	sides.Go(func() { g.endTelegram(ctx) })
	sides.Wait()
}

func (g *Gateway) hangup(ctx context.Context, call simbox.Call) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	if err := g.box.HangUp(ctx, call.ID); err != nil {
		g.log.Warn("hang up SIM call failed", "sim_suffix", suffix(call.ICCID), "error", err)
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
