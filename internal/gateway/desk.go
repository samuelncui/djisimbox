package gateway

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/samuelncui/djisimbox/internal/assistant"
	"github.com/samuelncui/djisimbox/internal/modem"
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
	// quiet is how long nobody speaks before the assistant asks after the caller, and again before the call ends.
	quiet time.Duration
	// lastWords bounds what the assistant says before the call is transferred or ended.
	lastWords time.Duration
	// stall is how long the caller may speak without a word from the model before it counts as lost.
	stall time.Duration
	// hearOut is how long the text of the caller's last words may take after they hung up.
	hearOut time.Duration
}

var defaultDeskTimes = deskTimes{owner: 30 * time.Second, message: time.Minute, quiet: 10 * time.Second, lastWords: 10 * time.Second,
	stall: 30 * time.Second, hearOut: 2 * time.Second}

// tailFrames of silence follow the last words, so that the sound card has played them before the line closes.
const tailFrames = 20

// startAssistant connects the assistant for a call. It returns nil when the SIM has no rules for it, and also when
// it cannot take the call, which it tells the user.
func (g *Gateway) startAssistant(ctx context.Context, call modem.Message, user int64) Talk {
	route, _ := g.cfg.Route(call.SIMID)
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
		talk, err = g.assistant.Start(ctx, string(rules))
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
func (g *Gateway) assisted(ctx context.Context, ring Ring, path voice.Path, talk Talk, record *telegram.CallRecord) {
	// The caller may have given up while the assistant was connecting.
	defer talk.Close()
	call := ring.Call
	if g.callEnded(ctx, call.Path) {
		g.log.Info("incoming call: caller hung up while the assistant connected", "modem", call.Modem)
		g.hangup(ctx, call) // Only removes the ended call from the modem's list.
		record.Outcome = telegram.Missed
		return
	}

	// Answer the caller. The greeting is asked for meanwhile, because it takes a moment to come.
	g.log.Info("incoming call: the assistant answers", "modem", call.Modem)
	record.Outcome = telegram.Failed
	end := sync.OnceFunc(func() { g.endCalls(ctx, call) })
	defer end()
	if err := talk.Tell(assistant.Answered); err != nil {
		g.log.Warn("assistant not greeting", "error", err)
	}
	line := g.answer(ctx, call, path, end)
	if line == nil {
		return
	}

	// The assistant talks until the call is over or the user takes it.
	start := time.Now()
	d := &desk{g: g, ring: ring, line: line, talk: talk, limit: start.Add(g.cfg.Assistant.Limit), spoke: start, latest: start}
	peer, reason := d.run(ctx)
	talk.Close()
	usage, err := talk.Result()
	heard := d.level.Levels()
	if err != nil {
		g.log.Warn("assistant failed during the call", "modem", call.Modem, "error", err)
	}
	g.log.Info("assistant finished", "modem", call.Modem, "reason", reason, "seconds", int64(time.Since(start)/time.Second),
		"transferred", peer != nil, "sim_loudest", heard.Loudest, "sim_noise", heard.Noise, "sim_gain", heard.Gain, "answers", d.answers,
		"answer_ms", (d.waited / time.Duration(max(d.answers, 1))).Milliseconds(), "interrupted", d.interrupted, "cut_off", d.cutOff, "text_in", usage.TextIn, "audio_in", usage.AudioIn,
		"text_out", usage.TextOut, "audio_out", usage.AudioOut)
	g.log.Info("assistant conversation", "modem", call.Modem, "summary", d.summary, "said", d.transcript())

	// Without the user, both sides are hung up first and the line is closed meanwhile, which can take seconds.
	if peer == nil {
		record.Outcome, record.Duration, record.Problem = telegram.Assisted, time.Since(start), d.problem
		record.Summary, record.Conversation = d.summary, d.conversation
		closed := make(chan error, 1)
		go func() { closed <- line.Close() }()
		end()
		if err := <-closed; err != nil {
			g.log.Warn("call audio stream failed", "error", err)
		}

		// A Telegram call that was still ringing has been withdrawn, or was answered at the last moment.
		if d.owner != nil {
			if a := <-d.owner; a.peer != nil {
				g.endTelegram(ctx)
			}
		}
		return
	}

	// The user takes over; what was said so far is in the notice of the transfer.
	g.contacted(ring.User, call.Sender)
	defer g.keypad(ctx, ring.User, ring.Label, call.Sender)()
	reason, duration, stats := g.bridge(ctx, line, &d.level, peer, call.Path, end)
	g.report(call.Modem, reason, duration, stats)
	record.Outcome, record.Duration = telegram.Answered, duration
}

// desk is one call the assistant answers. Its fields belong to run, except deaf and level, which listen uses too.
type desk struct {
	g    *Gateway
	ring Ring
	line Line
	talk Talk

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
	gone := make(chan struct{})
	go d.watch(ctx, gone)
	defer func() {
		if d.owner != nil {
			d.withdraw() // The answer is awaited once the caller is hung up.
		}
	}()

	// Everything else happens here, one thing at a time. The line also fails because the call is over.
	events := d.talk.Events()
	over := func(err error) (Peer, string) {
		d.endTurn()
		select {
		case <-gone:
			d.hearOut(events)
			return nil, "SIM call ended"
		default:
		}
		if ctx.Err() != nil {
			return nil, "ended by the recipient"
		}
		return nil, fmt.Sprintf("SIM audio: %v", err)
	}
	ticker := time.NewTicker(frameTime)
	defer ticker.Stop()
	start, written := time.Now(), 0
	frame := make([]int16, voice.FrameSamples)
	for {
		select {
		case <-ctx.Done():
			return over(ctx.Err())
		case <-gone:
			return over(nil)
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
			due := int(time.Since(start) / frameTime)
			written = max(written, due-maxCatchUp)
			for ; written < due; written++ {
				d.fill(frame)
				if err := d.line.Write(frame); err != nil {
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

// listen passes the caller's sound on until ctx ends or the line fails. A failure of the assistant shows in its events.
func (d *desk) listen(ctx context.Context) error {
	frame := make([]int16, voice.FrameSamples)
	for ctx.Err() == nil {
		if err := d.line.Read(frame); err != nil {
			return err
		}
		if !d.deaf.Load() {
			d.level.Apply(frame) // Not while the ringback tone plays, whose echo would pass for a caller.
			_ = d.talk.Hear(frame)
		}
	}
	return ctx.Err()
}

// watch closes gone when the caller hangs up, and then the line, which frees whoever waits for its sound.
func (d *desk) watch(ctx context.Context, gone chan<- struct{}) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(d.g.poll):
		}
		if d.g.callEnded(ctx, d.ring.Call.Path) {
			close(gone)
			_ = d.line.Close() // Reported by the one who closes it again.
			return
		}
	}
}

// hearOut waits a moment for the text of what the caller said last: it comes only after they stopped, and people
// hang up right after leaving a message.
func (d *desk) hearOut(events <-chan any) {
	if !d.unwritten || d.lost {
		return
	}
	d.deaf.Store(true)
	_ = d.talk.Pause()
	timer := time.NewTimer(d.g.desk.hearOut)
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
		if d.tone == 0 {
			d.speech = append(d.speech, e...)
		}
	case assistant.Said:
		d.said.WriteString(string(e))
	case assistant.Heard:
		d.unwritten = false
		d.say(false, string(e))
	case assistant.Talking:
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
			d.ending, d.last, d.lastBy = true, d.turns, time.Now().Add(d.g.desk.lastWords)
		}
	case assistant.Transfer:
		switch {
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

// say adds words to the conversation, to the same line while the same side goes on.
func (d *desk) say(byAssistant bool, text string) {
	if n := len(d.conversation); n > 0 && d.conversation[n-1].Assistant == byAssistant {
		d.conversation[n-1].Text += " " + text
		return
	}
	d.conversation = append(d.conversation, telegram.Line{Assistant: byAssistant, Text: text})
}

// transcript is the conversation for the log, which stays in the memory of the box.
func (d *desk) transcript() []string {
	said := make([]string, 0, len(d.conversation))
	for _, line := range d.conversation {
		speaker := "caller: "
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
	d.ending, d.last, d.lastBy = false, d.turns, time.Now().Add(g.desk.lastWords)
	d.deaf.Store(true)
	_ = d.talk.Pause()
	g.log.Info("assistant passes the call on: ringing the recipient on Telegram", "modem", d.ring.Call.Modem)

	// Neither waits for the other.
	parts := telegram.FormatTransfer(telegram.TransferNotice{Caller: t.Caller, Purpose: t.Purpose, Conversation: d.conversation,
		Call: telegram.Call{Language: g.cfg.Language, Label: d.ring.Label, Number: d.ring.Call.Sender}})
	g.tasks.Go(func() { g.sendParts(ctx, d.ring.User, parts) })
	ringing, withdraw := context.WithCancel(ctx)
	owner := make(chan answer, 1)
	d.owner, d.withdraw = owner, withdraw
	go func() {
		peer, err := g.phone.Ring(ringing, d.ring.User, g.desk.owner)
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
	d.limit, d.spoke, d.speaking, d.nudged = now.Add(d.g.desk.message), now, false, time.Time{}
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
	case d.lost && d.missed:
		return "assistant lost"
	case d.lost:
		d.transfer(ctx, assistant.Transfer{Purpose: d.g.words().assistLost})
		return ""
	}

	// Time is over: the user is to decide, or did not answer already.
	if now.After(d.limit) {
		switch {
		case d.timeUp:
			return "time over"
		case d.missed:
			d.timeUp, d.limit = true, now.Add(d.g.desk.lastWords)
			_ = d.talk.Tell(assistant.TimeUp)
		default:
			_ = d.talk.Tell(assistant.Connecting)
			d.transfer(ctx, assistant.Transfer{Purpose: d.g.words().assistUnclear})
		}
		return ""
	}

	// A caller who speaks on and on is one whose end the model no longer reports.
	if d.speaking && now.Sub(d.latest) > d.g.desk.stall {
		d.lost = true
		return ""
	}

	// Nobody speaks.
	if d.speaking || now.Sub(d.spoke) < d.g.desk.quiet {
		if d.speaking {
			d.spoke = now
		}
		return ""
	}
	switch {
	case d.nudged.IsZero():
		d.nudged, d.spoke = now, now
		_ = d.talk.Tell(assistant.Quiet)
	case d.latest.Before(d.nudged):
		d.lost = true // The model did not even react to that.
	default:
		return "nobody spoke"
	}
	return ""
}
