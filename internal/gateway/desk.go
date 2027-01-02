package gateway

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/samuelncui/djisimbox/internal/agent"
	"github.com/samuelncui/djisimbox/internal/assistant"
	"github.com/samuelncui/djisimbox/internal/jitter"
	"github.com/samuelncui/djisimbox/internal/simbox"
	"github.com/samuelncui/djisimbox/internal/telegram"
	"github.com/samuelncui/djisimbox/internal/voice"
)

// deskTimes are the times the program keeps while the assistant talks, however well the assistant follows its
// rules; tests shorten them.
type deskTimes struct {
	// owner is how long the owner's Telegram rings while the caller hears a ringback tone.
	owner time.Duration
	// message is how long the caller has to leave a message once the owner did not answer.
	message time.Duration
	// quiet is how long nobody speaks before the assistant is told so, and giveUp how long after that the call ends.
	quiet, giveUp time.Duration
	// lastWords bounds what the assistant says before the call is transferred or ended.
	lastWords time.Duration
	// stall is how long the caller may speak without a word from the model before it counts as lost.
	stall time.Duration
	// hearOut is how long the text of the caller's last words may take after they hung up.
	hearOut time.Duration
	// opening is how long who was called may take to speak first.
	opening time.Duration
}

var defaultDeskTimes = deskTimes{owner: 30 * time.Second, message: time.Minute, quiet: 10 * time.Second, giveUp: 10 * time.Second, lastWords: 10 * time.Second,
	stall: 30 * time.Second, hearOut: 2 * time.Second}

// defaultErrandTimes are those for a call that the assistant placed. Who is called lets it wait while they look something
// up, in silence or with music, which the model may take for someone who speaks on and on: only the time limit ends that.
var defaultErrandTimes = deskTimes{owner: 30 * time.Second, message: 30 * time.Second, quiet: 15 * time.Second, giveUp: 90 * time.Second, lastWords: 10 * time.Second,
	stall: time.Hour, hearOut: 2 * time.Second, opening: 3 * time.Second}

// tailFrames of silence follow the last words, so that the sound card has played them before the call ends.
const tailFrames = 20

// startAssistant connects the assistant for a call. It returns nil when the SIM has no rules for it, and also when
// it cannot take the call, which it tells the user.
func (g *Gateway) startAssistant(ctx context.Context, call simbox.Call, user int64) Talk {
	route, _ := g.cfg.Route(call.ICCID)
	if g.assistant == nil || !g.cfg.Assisted(route) {
		return nil
	}

	// The rules are read for every call, so that a change needs no restart.
	rules, err := os.ReadFile(route.AssistantFile)
	if err == nil && strings.TrimSpace(string(rules)) == "" {
		err = fmt.Errorf("%s is empty", route.AssistantFile)
	}
	var talk Talk
	if err == nil {
		voice, language := g.cfg.Speaker("")
		talk, err = g.assistant.Start(ctx, assistant.Brief{Rules: string(rules), Voice: voice, Language: language})
	}
	if err == nil {
		return talk
	}

	// Nobody is rung instead once the call is over.
	if ctx.Err() == nil {
		g.log.Warn("assistant not started; the recipient is rung instead", "error", err)
		g.later(ctx, user, g.words().assistFailed)
	}
	return nil
}

// assisted answers a call and lets the assistant talk, then the user if the assistant passes the call on. It
// fills in the record.
func (g *Gateway) assisted(ctx context.Context, r ring, talk Talk, record *telegram.CallRecord) {
	// The caller may have given up while the assistant was connecting.
	defer talk.Close()
	call, sim := r.call, suffix(r.call.ICCID)
	if g.live.Call(call.ID).State == simbox.Ended {
		g.log.Info("incoming call: caller hung up while the assistant connected", "sim_suffix", sim)
		record.Outcome = telegram.Missed
		return
	}

	// Answer the caller. The greeting is asked for meanwhile, because it takes a moment to come.
	g.log.Info("incoming call: the assistant answers", "sim_suffix", sim)
	record.Outcome = telegram.Failed
	end := sync.OnceFunc(func() { g.endCalls(ctx, call) })
	defer end()
	if err := talk.Tell(assistant.Answered); err != nil {
		g.log.Warn("assistant not greeting", "error", err)
	}
	sound := g.answer(ctx, call)
	if sound == nil {
		return
	}

	d := &desk{g: g, call: call, user: r.user, label: r.label, sound: sound, talk: talk, times: g.desk, opened: true}
	g.converse(ctx, d, g.cfg.Assistant.Limit, end, record)
}

// converse lets the assistant talk on a connected call until that is over or the user takes it, for about limit, and
// fills in the record. It ends both calls with end.
func (g *Gateway) converse(ctx context.Context, d *desk, limit time.Duration, end func(), record *telegram.CallRecord) {
	// The assistant talks.
	start, sim := time.Now(), suffix(d.call.ICCID)
	d.limit, d.spoke, d.latest = start.Add(limit), start, start
	peer, reason := d.run(ctx)
	d.talk.Close()
	usage, err := d.talk.Result()
	heard := d.level.Levels()
	if err != nil {
		g.log.Warn("assistant failed during the call", "sim_suffix", sim, "error", err)
	}
	g.log.Info("assistant finished", "sim_suffix", sim, "reason", reason, "seconds", int64(time.Since(start)/time.Second),
		"transferred", peer != nil, "sim_loudest", heard.Loudest, "sim_noise", heard.Noise, "sim_gain", heard.Gain, "answers", d.answers,
		"answer_ms", (d.waited / time.Duration(max(d.answers, 1))).Milliseconds(), "interrupted", d.interrupted, "cut_off", d.cutOff, "text_in", usage.TextIn, "audio_in", usage.AudioIn,
		"text_out", usage.TextOut, "audio_out", usage.AudioOut)
	g.log.Info("assistant conversation", "sim_suffix", sim, "summary", d.summary, "said", d.transcript())

	// Without the user, both sides are hung up.
	if peer == nil {
		record.Outcome, record.Duration, record.Problem = telegram.Assisted, time.Since(start), d.problem
		record.Summary, record.Conversation = d.summary, d.conversation
		end()

		// A Telegram call that was still ringing has been withdrawn, or was answered at the last moment.
		if d.owner != nil {
			if a := <-d.owner; a.peer != nil {
				g.endTelegram(ctx)
			}
		}
		return
	}

	// The user takes over; what was said so far is in the notice of the transfer.
	if d.errand != nil {
		d.errand.talks(agent.WithOwner)
	}
	g.contacted(d.user, d.call.Number)
	defer g.keypad(ctx, d.user, d.label, d.call.Number)()
	reason, duration, stats := g.bridge(ctx, d.sound, &d.level, peer, d.call.ID, end)
	g.report(sim, reason, duration, stats)
	record.Outcome, record.Duration = telegram.Answered, duration
}

// desk is one call on which the assistant talks. Its fields belong to run, except deaf and level, which listen uses too.
type desk struct {
	g *Gateway
	// user is whose call it is, and label names the SIM to them.
	call  simbox.Call
	user  int64
	label string
	// errand is what the assistant calls for; nil on an incoming call.
	errand *errand
	sound  simbox.Sound
	talk   Talk
	times  deskTimes
	// opened is set once the call has begun with a word of either side, and brokeOff once it ends because the assistant is
	// lost.
	opened, brokeOff bool
	// keys are those to press, in order.
	keys chan string

	// speech is what the assistant said and the caller has not heard yet, and silence counts the frames played
	// since there was any.
	speech  []int16
	silence int
	// turns counts what the assistant finished saying; said is what it says now.
	turns int
	said  strings.Builder

	// owner receives the user's answer while their Telegram rings, and is nil otherwise. tone counts the frames
	// of the ringback tone, which starts once the assistant has finished its turn.
	owner    chan answer
	withdraw context.CancelFunc
	tone     int
	// missed is set once the user did not answer, and problem tells why, if there is something to tell.
	missed  bool
	problem string

	// last is the turn after which the call is transferred or, when ending is set, ended, and lastBy when that
	// happens at the latest.
	last   int
	lastBy time.Time
	ending bool

	// limit is when the assistant's time is over, and timeUp is set once it was told. spoke is when anyone was
	// last heard, and speaking whether the caller is. nudged is when the assistant was told that nobody speaks,
	// and zero once the caller does.
	limit    time.Time
	timeUp   bool
	spoke    time.Time
	speaking bool
	nudged   time.Time
	// latest is when the model last gave any sign, and lost is set once it gives none or the conversation broke off.
	latest time.Time
	lost   bool
	// unwritten is set from when the caller speaks until the text of it comes.
	unwritten bool

	conversation []telegram.Line
	summary      string
	// interrupted and cutOff count what went wrong with the assistant's speech; repeating is set while it is
	// saying a sentence again.
	interrupted, cutOff int
	repeating           bool

	// asked is when the model reported that the caller had stopped, half a second or more after they did, until
	// the assistant answers; answers and waited add up how often and how long that took.
	asked   time.Time
	answers int
	waited  time.Duration

	// deaf keeps the caller's sound from the assistant, and level evens it out, also for the user later on.
	deaf  atomic.Bool
	level voice.Leveler
}

// answer is how ringing the user ended.
type answer struct {
	peer Peer
	err  error
}

// run goes on until the call is over, which is told by the reason, or the user has taken it on the returned peer.
func (d *desk) run(ctx context.Context) (Peer, string) {
	// Listen to the caller, and see when they hang up, each on its own goroutine: both can block.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	listening := make(chan error, 1)
	go func() { listening <- d.listen(ctx) }()
	d.keys = make(chan string, 16)
	go d.dial(ctx)
	gone := make(chan struct{})
	go func() {
		if _, err := d.g.live.Wait(ctx, d.call.ID, simbox.Ended); err == nil {
			close(gone)
		}
	}()
	defer func() {
		if d.owner != nil {
			d.withdraw() // The answer is awaited once the caller is hung up.
		}
	}()

	// Everything else happens here, one thing at a time. The sound also fails because the call is over.
	events := d.talk.Events()
	over := func(err error) (Peer, string) {
		d.endTurn()
		switch {
		case d.g.live.Call(d.call.ID).State == simbox.Ended:
			d.hearOut(events)
			return nil, "SIM call ended"
		case ctx.Err() != nil:
			return nil, "ended by the recipient"
		}
		return nil, simAudio + err.Error()
	}
	ticker := time.NewTicker(frameTime)
	defer ticker.Stop()
	pace := jitter.StartPace()
	frame := make([]int16, voice.FrameSamples)
	for {
		select {
		case <-ctx.Done():
			return over(ctx.Err())
		case <-gone:
			return over(io.EOF)
		case err := <-listening:
			return over(err)
		case event, ok := <-events:
			if !ok {
				events, d.lost = nil, true
				continue
			}
			d.take(ctx, event)
		case a := <-d.owner:
			if a.err != nil {
				d.ownerMissed(a.err)
				continue
			}

			// The user talks from here on, so nobody else may read the line.
			d.owner = nil
			cancel()
			select {
			case <-listening:
				return a.peer, "transferred"
			case <-time.After(time.Second):
				return nil, "SIM audio stalled"
			}
		case <-ticker.C:
			// Play as much as is due.
			for range pace.Due() {
				d.fill(frame)
				if err := d.sound.Write(frame); err != nil {
					return over(err)
				}
			}
			if reason := d.check(ctx, time.Now()); reason != "" {
				d.endTurn()
				return nil, reason
			}
		}
	}
}

// listen passes the caller's sound on until ctx ends or the sound does. A failure of the assistant shows in its events.
func (d *desk) listen(ctx context.Context) error {
	frame := make([]int16, voice.FrameSamples)
	for ctx.Err() == nil {
		if err := d.sound.Read(frame); err != nil {
			return err
		}
		if !d.deaf.Load() {
			d.level.Apply(frame) // Not while the ringback tone plays, whose echo would pass for a caller.
			_ = d.talk.Hear(frame)
		}
	}
	return ctx.Err()
}

// hearOut waits a moment for the text of what the caller said last: it comes only after they stopped, and people
// hang up right after leaving a message.
func (d *desk) hearOut(events <-chan any) {
	if !d.unwritten || d.lost {
		return
	}
	d.deaf.Store(true)
	_ = d.talk.Pause()
	timer := time.NewTimer(d.times.hearOut)
	defer timer.Stop()
	for {
		select {
		case event, ok := <-events:
			if !ok {
				return
			}
			if text, ok := event.(assistant.Heard); ok {
				d.say(false, string(text))
				return
			}
		case <-timer.C:
			return
		}
	}
}

// take handles one event of the conversation.
func (d *desk) take(ctx context.Context, event any) {
	d.latest = time.Now()
	switch e := event.(type) {
	case assistant.Speech:
		if !d.asked.IsZero() {
			d.answers, d.waited, d.asked = d.answers+1, d.waited+time.Since(d.asked), time.Time{}
		}
		d.opened = true
		if d.tone == 0 {
			d.speech = append(d.speech, e...)
		}
	case assistant.Said:
		d.said.WriteString(string(e))
	case assistant.Heard:
		d.unwritten = false
		d.say(false, string(e))
	case assistant.Talking:
		d.opened = true
		d.speaking, d.nudged, d.asked = bool(e), time.Time{}, time.Time{}
		if d.speaking {
			d.unwritten = true
		} else {
			d.asked = time.Now()
		}
	case assistant.Interrupted:
		d.interrupted++
		d.speech = nil
		d.turns++
		d.endTurn()
	case assistant.TurnEnd:
		d.finishTurn()
	case assistant.Goodbye:
		d.summary = cmp.Or(e.Summary, d.summary)
		if d.owner == nil && !d.ending {
			d.ending, d.last, d.lastBy = true, d.turns, time.Now().Add(d.times.lastWords)
		}
	case assistant.Keys:
		d.press(string(e))
	case assistant.Transfer:
		switch {
		case d.timeUp:
			_ = d.talk.Tell(assistant.TimeUp)
		case d.missed:
			_ = d.talk.Tell(assistant.OwnerMissed)
		case d.owner == nil:
			d.transfer(ctx, e)
		}
	}
}

// endTurn keeps what the assistant said of a sentence it did not finish.
func (d *desk) endTurn() {
	if text := strings.TrimSpace(d.said.String()); text != "" {
		d.say(true, text+"…")
	}
	d.said.Reset()
	d.repeating = false
}

// finishTurn keeps what the assistant said. When it broke off by itself, which the model does now and then, it
// is asked to say the sentence again.
func (d *desk) finishTurn() {
	text := strings.TrimSpace(d.said.String())
	d.said.Reset()
	d.turns++
	if text == "" {
		return
	}
	d.say(true, text)
	if !brokeOff(text) {
		d.repeating = false
		return
	}
	d.cutOff++
	if d.owner == nil && !d.repeating {
		d.repeating = true
		_ = d.talk.Tell(assistant.CutOff)
	}
}

// brokeOff reports whether text ends in the middle of a sentence. It can only tell where sentences end in a
// punctuation mark, as others in the same text show.
func brokeOff(text string) bool {
	last, _ := utf8.DecodeLastRuneInString(text)
	return strings.ContainsFunc(text, unicode.IsPunct) && (!unicode.IsPunct(last) || strings.ContainsRune(",，、", last))
}

// press has keys pressed, and notes them in the conversation.
func (d *desk) press(keys string) {
	keys = strings.ToUpper(normalize(keys))
	if !tones.MatchString(keys) {
		d.g.log.Warn("the assistant asked for keys that do not exist")
		return
	}
	select {
	case d.keys <- keys:
		d.say(true, "["+keys+"]")
	default:
		d.g.log.Warn("the assistant asked for too many keys")
	}
}

// dial sends the tones of the keys one after another until ctx ends. The model is told nothing of a failure: it hears
// that the machine goes on waiting.
func (d *desk) dial(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case keys := <-d.keys:
			if err := d.g.box.Tones(ctx, d.call.ID, keys); err != nil && ctx.Err() == nil {
				d.g.log.Warn("DTMF failed", "error", err)
			}
		}
	}
}

// say adds words to the conversation, to the same line while the same side goes on.
func (d *desk) say(byAssistant bool, text string) {
	if d.errand != nil {
		defer func() { d.errand.said(d.conversation) }()
	}
	if n := len(d.conversation); n > 0 && d.conversation[n-1].Assistant == byAssistant {
		d.conversation[n-1].Text += " " + text
		return
	}
	d.conversation = append(d.conversation, telegram.Line{Assistant: byAssistant, Text: text})
}

// transcript is the conversation for the log, which stays in the memory of the box.
func (d *desk) transcript() []string {
	said, other := make([]string, 0, len(d.conversation)), "caller: "
	if d.errand != nil {
		other = "callee: "
	}
	for _, line := range d.conversation {
		speaker := other
		if line.Assistant {
			speaker = "AI: "
		}
		said = append(said, speaker+line.Text)
	}
	return said
}

// transfer rings the user and shows them what the call is about. The assistant hears nothing meanwhile: it has
// nothing more to say than to hold on.
func (d *desk) transfer(ctx context.Context, t assistant.Transfer) {
	g := d.g
	if d.errand != nil {
		t.Caller = d.errand.task.Callee
	}
	d.ending, d.last, d.lastBy = false, d.turns, time.Now().Add(d.times.lastWords)
	d.deaf.Store(true)
	_ = d.talk.Pause()
	g.log.Info("assistant passes the call on: ringing the recipient on Telegram", "sim_suffix", suffix(d.call.ICCID))

	// Neither waits for the other.
	parts := telegram.FormatTransfer(telegram.TransferNotice{Caller: t.Caller, Purpose: t.Purpose, Conversation: d.conversation,
		Outgoing: d.errand != nil, Call: telegram.Call{Language: g.cfg.Language, Label: d.label, Number: d.call.Number}})
	g.tasks.Go(func() { g.sendParts(ctx, d.user, parts) })
	ringing, withdraw := context.WithCancel(ctx)
	owner := make(chan answer, 1)
	d.owner, d.withdraw = owner, withdraw
	go func() {
		peer, err := g.phone.Ring(ringing, d.user, d.times.owner)
		owner <- answer{peer, err}
	}()
}

// ownerMissed lets the assistant take a message instead.
func (d *desk) ownerMissed(err error) {
	d.g.log.Info("Telegram call not connected", "error", err)
	d.withdraw()
	d.owner, d.missed, d.tone = nil, true, 0
	d.problem = d.g.callProblem(err)
	now := time.Now()
	d.limit, d.spoke, d.speaking, d.nudged = now.Add(d.times.message), now, false, time.Time{}
	d.deaf.Store(false)
	_ = d.talk.Tell(assistant.OwnerMissed)
}

// fill puts the next sound for the caller into frame.
func (d *desk) fill(frame []int16) {
	if d.tone > 0 {
		ringbackFrame(frame, d.tone-1)
		d.tone++
		return
	}
	n := copy(frame, d.speech)
	clear(frame[n:])
	d.speech = d.speech[n:]
	d.silence++
	if n > 0 {
		d.silence, d.spoke = 0, time.Now()
	}
}

// check keeps the times, and returns why the call is over once it is.
func (d *desk) check(ctx context.Context, now time.Time) string {
	// Last words are spoken before what follows them. The model may also have none.
	finished := d.lost || now.After(d.lastBy) || (d.turns > d.last && len(d.speech) == 0)
	switch {
	case d.owner != nil:
		if finished && d.tone == 0 {
			d.speech, d.tone = nil, 1
		}
		return ""
	case d.ending && (now.After(d.lastBy) || finished && d.silence >= tailFrames):
		return "ended by the assistant"
	case d.ending:
		return ""
	case d.lost && d.errand != nil:
		d.brokeOff, d.problem = true, d.g.words().errandLost // The user does not expect to be rung about it.
		return "assistant lost"
	case d.lost && d.missed:
		return "assistant lost"
	case d.lost:
		d.transfer(ctx, assistant.Transfer{Purpose: d.g.words().assistLost})
		return ""
	}

	// Who is called speaks first, as people do. A few do not.
	if !d.opened && now.Sub(d.spoke) > d.times.opening {
		d.opened = true
		_ = d.talk.Tell(assistant.Answered)
	}

	// Time is over: the user is to decide, unless they did not answer already or the call is the assistant's own.
	if now.After(d.limit) {
		switch {
		case d.timeUp:
			return "time over"
		case d.missed || d.errand != nil:
			d.timeUp, d.limit = true, now.Add(d.times.lastWords)
			_ = d.talk.Tell(assistant.TimeUp)
		default:
			_ = d.talk.Tell(assistant.Connecting)
			d.transfer(ctx, assistant.Transfer{Purpose: d.g.words().assistUnclear})
		}
		return ""
	}

	// A caller who speaks on and on is one whose end the model no longer reports.
	if d.speaking && now.Sub(d.latest) > d.times.stall {
		d.lost = true
		return ""
	}

	// Nobody speaks.
	wait := d.times.quiet
	if !d.nudged.IsZero() {
		wait = d.times.giveUp
	}
	if d.speaking || now.Sub(d.spoke) < wait {
		if d.speaking {
			d.spoke = now
		}
		return ""
	}
	switch {
	case d.nudged.IsZero():
		d.nudged, d.spoke = now, now
		_ = d.talk.Tell(assistant.Quiet)
	case d.latest.Before(d.nudged) && d.errand == nil: // On a call that it placed, it may have been asked to wait.
		d.lost = true // The model did not even react to that.
	default:
		return "nobody spoke"
	}
	return ""
}
