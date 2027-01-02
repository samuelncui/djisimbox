package gateway

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/samuelncui/djisimbox/internal/assistant"
	"github.com/samuelncui/djisimbox/internal/config"
	"github.com/samuelncui/djisimbox/internal/simbox"
	"github.com/samuelncui/djisimbox/internal/telegram"
)

// fakeAssistant hands out one conversation, which the test leads.
type fakeAssistant struct {
	talk *fakeTalk
	err  error
	// connecting, when set, runs while the assistant connects.
	connecting func()
	mu         sync.Mutex
	briefs     []assistant.Brief
}

func (a *fakeAssistant) Start(_ context.Context, brief assistant.Brief) (Talk, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.briefs = append(a.briefs, brief)
	if a.connecting != nil {
		a.connecting()
	}
	if a.err != nil {
		return nil, a.err
	}
	return a.talk, nil
}

func (a *fakeAssistant) started() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.briefs)
}

type fakeTalk struct {
	mu     sync.Mutex
	events chan any
	told   []assistant.Notice
	heard  int
	pauses int
	closed bool
}

func (t *fakeTalk) Hear([]int16) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.heard++
	return nil
}

func (t *fakeTalk) Pause() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pauses++
	return nil
}

func (t *fakeTalk) Tell(n assistant.Notice) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.told = append(t.told, n)
	return nil
}

func (t *fakeTalk) Events() <-chan any               { return t.events }
func (t *fakeTalk) Result() (assistant.Usage, error) { return assistant.Usage{AudioIn: 7}, nil }

func (t *fakeTalk) Close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
}

func (t *fakeTalk) notices() []assistant.Notice {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.told)
}

func (t *fakeTalk) hearing() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.heard
}

// speak is one turn of the assistant, 40 ms long. The model gives a signal a moment before it says the words that go with it.
func (t *fakeTalk) speak(text string, signals ...any) {
	t.events <- assistant.Said(text)
	for _, signal := range signals {
		t.events <- signal
		time.Sleep(60 * time.Millisecond)
	}
	t.events <- assistant.Speech(slices.Repeat([]int16{9000}, 320))
	t.events <- assistant.TurnEnd{}
}

// deskHarness is a call to a SIM that has rules for the assistant.
type deskHarness struct {
	*harness
	helper *fakeAssistant
	talk   *fakeTalk
	done   chan struct{}
}

func newDeskHarness(t *testing.T) *deskHarness {
	h := &deskHarness{harness: newHarness(t), talk: &fakeTalk{events: make(chan any, 64)}, done: make(chan struct{})}
	h.helper = &fakeAssistant{talk: h.talk}
	h.gw.assistant = h.helper
	rules := filepath.Join(t.TempDir(), "rules.txt")
	if err := os.WriteFile(rules, []byte("Be brief."), 0600); err != nil {
		t.Fatal(err)
	}

	// The configuration as it is loaded, with short times.
	document := "version: 2\nlanguage: en\nroutes:\n  - iccid: \"" + iccidA + "\"\n    assistant_file: " + rules +
		"\n    recipients: [\"700000001\"]\n  - iccid: \"" + iccidB + "\"\n    name: work\n    recipients: [\"700000001\", \"42\"]\n"
	cfg, err := config.Parse([]byte(document), []byte("telegram:\n  bot_token: \"123456789:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA\"\n"+
		"  api_id: 1\n  api_hash: \"00000000000000000000000000000000\"\ngemini:\n  api_key: test-key\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Assistant.Limit = 5 * time.Second
	h.gw.cfg = cfg
	h.gw.ringTimeout = 5 * time.Second
	h.gw.desk = deskTimes{owner: 5 * time.Second, message: 5 * time.Second, quiet: 5 * time.Second, giveUp: 5 * time.Second, lastWords: 5 * time.Second,
		stall: 5 * time.Second, hearOut: 200 * time.Millisecond}
	h.gw.errand = h.gw.desk
	h.gw.errand.opening = 5 * time.Second
	return h
}

// begin rings.
func (h *deskHarness) begin() {
	ring := h.arrives(iccidA, "+6591234567")
	go func() {
		defer close(h.done)
		h.gw.handle(context.Background(), job{ring: &ring})
		h.gw.tasks.Wait()
	}()
}

func (h *deskHarness) finish() []string {
	h.t.Helper()
	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		h.t.Fatal("the call did not end")
	}
	h.talk.mu.Lock()
	defer h.talk.mu.Unlock()
	if h.helper.started() > 0 && h.helper.err == nil && !h.talk.closed {
		h.t.Error("the conversation was left open")
	}
	return h.tg.records()
}

func (h *deskHarness) told(want assistant.Notice) func() bool {
	return func() bool { return slices.Contains(h.talk.notices(), want) }
}

func TestAssistantAnswersAndHangsUp(t *testing.T) {
	h := newDeskHarness(t)
	h.begin()
	h.waitFor("greeting asked for", h.told(assistant.Answered))
	h.talk.speak("Hello?")
	h.waitFor("the caller is heard", func() bool { return h.talk.hearing() > 0 })
	h.talk.events <- assistant.Talking(true)
	h.talk.events <- assistant.Talking(false)
	h.talk.events <- assistant.Heard("We have a loan for you.")
	time.Sleep((tailFrames + 5) * frameTime) // Silence before the last words does not count as the one after them.
	h.talk.speak("No, thank you. Goodbye.", assistant.Goodbye{Summary: "Loan offer, turned down"})

	// The words are played before both sides are hung up, and the record says what was said.
	records := h.finish()
	if h.box.line.peak < 8000 || h.box.line.samples < 640 {
		t.Errorf("played %d samples, peak %d", h.box.line.samples, h.box.line.peak)
	}
	if accepts, hangups := h.box.counts(); accepts != 1 || hangups != 1 {
		t.Errorf("accepts=%d hangups=%d", accepts, hangups)
	}
	want := "Call log · incoming\nSIM: +6581234567\nNumber: +6591234567\nResult: Answered by the AI, duration 0:0"
	if len(records) != 1 || !strings.HasPrefix(records[0], want) ||
		!strings.HasSuffix(records[0], "\n\nSummary: Loan offer, turned down\n\nAI: Hello?\nCaller: We have a loan for you.\nAI: No, thank you. Goodbye.") {
		t.Errorf("records %q", records)
	}
	if want := (assistant.Brief{Rules: "Be brief.", Voice: "Kore", Language: "en-US"}); h.helper.briefs[0] != want ||
		!strings.Contains(h.logs.String(), "audio_in=7") || !strings.Contains(h.logs.String(), "answers=1") ||
		strings.Contains(h.logs.String(), "answer_ms=0 ") || strings.Contains(h.logs.String(), "sim_loudest=0 ") {
		t.Errorf("briefs %+v, logs %s", h.helper.briefs, h.logs.String())
	}
	if !strings.Contains(h.logs.String(), `summary="Loan offer, turned down" said="[AI: Hello? caller: We have a loan for you. AI: No, thank you. Goodbye.]"`) {
		t.Errorf("the log lacks the conversation:\n%s", h.logs.String())
	}
	if len(h.tg.rang) != 0 {
		t.Error("the user was rung")
	}
}

func TestAssistantPassesTheCallOn(t *testing.T) {
	h := newDeskHarness(t)
	h.begin()
	h.waitFor("greeting asked for", h.told(assistant.Answered))
	h.talk.events <- assistant.Heard("I'm your driver.")

	// The user answers this time.
	peer := newFakePeer(t)
	h.tg.mu.Lock()
	h.tg.answer = peer
	h.tg.mu.Unlock()
	h.talk.speak("One moment please.", assistant.Transfer{Caller: "driver", Purpose: "waiting at gate B"})
	h.waitFor("sound on Telegram", func() bool { return peer.sent() > 10 })
	h.waitFor("the keypad", func() bool { keypads, _, _, _ := h.tg.shown(); return len(keypads) == 1 })
	close(peer.done)

	// The notice came before the record, which does not repeat it.
	records := h.finish()
	if len(records) != 2 || records[0] != "Call from the AI +6591234567 → +6581234567\n\nCaller: driver\nAbout: waiting at gate B\n\n"+
		"Caller: I'm your driver.\nAI: One moment please." && records[0] != "Call from the AI +6591234567 → +6581234567\n\nCaller: driver\nAbout: waiting at gate B\n\nCaller: I'm your driver." {
		t.Errorf("records %q", records)
	}
	if len(records) == 2 && (!strings.Contains(records[1], "Result: Answered, duration") || strings.Contains(records[1], "driver")) {
		t.Errorf("record %q", records[1])
	}
	if got := telegram.ParseHeader(records[0]); got.Number != "+6591234567" || got.SIM != "+6581234567" {
		t.Errorf("a reply to the notice goes to %+v", got)
	}
	if h.talk.pauses != 1 {
		t.Errorf("paused %d times", h.talk.pauses)
	}
}

func TestAssistantTakesAMessage(t *testing.T) {
	h := newDeskHarness(t)
	h.gw.desk.owner = 200 * time.Millisecond
	h.begin()
	h.waitFor("greeting asked for", h.told(assistant.Answered))
	h.talk.speak("One moment please.", assistant.Transfer{Caller: "clinic", Purpose: "appointment"})
	<-h.tg.rang

	// While the user's Telegram rings, the caller hears the tone and the assistant nothing; another transfer changes nothing.
	h.talk.events <- assistant.Transfer{Caller: "clinic", Purpose: "again"}
	time.Sleep(60 * time.Millisecond)
	before := h.talk.hearing()
	time.Sleep(60 * time.Millisecond)
	if now := h.talk.hearing(); now != before {
		t.Errorf("the assistant heard %d frames while Telegram rang", now-before)
	}
	h.waitFor("the assistant told", h.told(assistant.OwnerMissed))
	h.waitFor("the caller heard again", func() bool { return h.talk.hearing() > before })

	// A transfer later on is answered the same way, without ringing.
	h.talk.events <- assistant.Transfer{Caller: "clinic", Purpose: "please"}
	h.waitFor("told again", func() bool {
		return len(slices.DeleteFunc(h.talk.notices(), func(n assistant.Notice) bool { return n != assistant.OwnerMissed })) == 2
	})
	h.talk.speak("I'll pass it on. Goodbye.", assistant.Goodbye{Summary: "Call back 6123 4567"})
	records := h.finish()
	if len(records) != 2 || !strings.Contains(records[1], "Summary: Call back 6123 4567") || !strings.Contains(records[1], "AI: One moment please. I'll pass it on. Goodbye.") {
		t.Errorf("records %q", records)
	}
	if len(h.tg.rang) != 0 {
		t.Error("Telegram rang again")
	}
}

func TestTheProgramEndsWhatTheAssistantDoesNot(t *testing.T) {
	for name, test := range map[string]struct {
		times  func(*deskHarness)
		event  func(*deskHarness)
		told   []assistant.Notice
		reason string
	}{
		"nobody speaks": {times: func(h *deskHarness) { h.gw.desk.quiet, h.gw.desk.giveUp = 100*time.Millisecond, 100*time.Millisecond }, event: func(h *deskHarness) {
			h.waitFor("the assistant told", h.told(assistant.Quiet))
			h.talk.speak("Are you still there?")
		}, told: []assistant.Notice{assistant.Answered, assistant.Quiet}, reason: "nobody spoke"},
		"the model falls silent": {times: func(h *deskHarness) {
			h.gw.desk.quiet, h.gw.desk.giveUp, h.gw.desk.owner = 60*time.Millisecond, 60*time.Millisecond, 60*time.Millisecond
		},
			told: []assistant.Notice{assistant.Answered, assistant.Quiet, assistant.OwnerMissed}, reason: "assistant lost"},
		"the model hears no end": {times: func(h *deskHarness) { h.gw.desk.stall, h.gw.desk.owner = 60*time.Millisecond, 60*time.Millisecond },
			event: func(h *deskHarness) { h.talk.events <- assistant.Talking(true) },
			told:  []assistant.Notice{assistant.Answered, assistant.OwnerMissed}, reason: "assistant lost"},
		"the assistant talks on": {times: func(h *deskHarness) { h.gw.desk.lastWords = 100 * time.Millisecond }, event: func(h *deskHarness) {
			h.talk.events <- assistant.Goodbye{}
			h.talk.events <- assistant.Speech(slices.Repeat([]int16{9000}, 8000*60))
		}, told: []assistant.Notice{assistant.Answered}, reason: "ended by the assistant"},
		"the sound card is stuck": {times: func(h *deskHarness) { h.box.line.stuck = true },
			event: func(h *deskHarness) { h.box.set(simbox.Ended) },
			told:  []assistant.Notice{assistant.Answered}, reason: "SIM call ended"},
		"time is over": {times: func(h *deskHarness) {
			h.gw.cfg.Assistant.Limit, h.gw.desk.owner = 60*time.Millisecond, 60*time.Millisecond
			h.gw.desk.message, h.gw.desk.lastWords = 60*time.Millisecond, 60*time.Millisecond
		}, told: []assistant.Notice{assistant.Answered, assistant.Connecting, assistant.OwnerMissed, assistant.TimeUp}, reason: "time over"},
		"the model is lost": {times: func(h *deskHarness) { h.gw.desk.owner = 60 * time.Millisecond },
			event: func(h *deskHarness) { close(h.talk.events) },
			told:  []assistant.Notice{assistant.Answered, assistant.OwnerMissed}, reason: "assistant lost"},
		"the caller hangs up": {times: func(*deskHarness) {}, event: func(h *deskHarness) { h.box.set(simbox.Ended) },
			told: []assistant.Notice{assistant.Answered}, reason: "SIM call ended"},
		"the user hangs up": {times: func(*deskHarness) {}, event: func(h *deskHarness) { h.gw.hangUp(user) },
			told: []assistant.Notice{assistant.Answered}, reason: "ended by the recipient"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newDeskHarness(t)
			test.times(h)
			h.begin()
			h.waitFor("the caller is heard", func() bool { return h.talk.hearing() > 0 })
			if test.event != nil {
				test.event(h)
			}
			h.finish()
			if got := h.talk.notices(); !slices.Equal(got, test.told) {
				t.Errorf("told %v, want %v", got, test.told)
			}
			if !strings.Contains(h.logs.String(), "reason=\""+test.reason+"\"") {
				t.Errorf("logs lack %q:\n%s", test.reason, h.logs.String())
			}
			if _, hangups := h.box.counts(); hangups != 1 {
				t.Errorf("hung up %d times", hangups)
			}
		})
	}
}

func TestACallerWhoSpeaksIsNotQuiet(t *testing.T) {
	h := newDeskHarness(t)
	h.gw.desk.quiet, h.gw.desk.giveUp = 80*time.Millisecond, 80*time.Millisecond
	h.talk.events <- assistant.Talking(true)
	h.begin()
	h.waitFor("the caller is heard", func() bool { return h.talk.hearing() > 0 })
	time.Sleep(250 * time.Millisecond)
	if got := h.talk.notices(); len(got) != 1 {
		t.Errorf("told %v while the caller spoke", got)
	}
	h.gw.hangUp(user)
	h.finish()
}

func TestABrokenOffSentenceIsRepeatedOnce(t *testing.T) {
	h := newDeskHarness(t)
	h.begin()
	count := func(want int) func() bool {
		return func() bool {
			return len(slices.DeleteFunc(h.talk.notices(), func(n assistant.Notice) bool { return n != assistant.CutOff })) == want
		}
	}
	h.waitFor("greeting asked for", h.told(assistant.Answered))
	h.talk.speak("The number is 6123, 4567. Do you")
	h.waitFor("asked to repeat", count(1))

	// Not without end, and again once a sentence was whole; one the caller interrupted needs no repetition.
	h.talk.speak("Do you, need")
	h.talk.speak("Do you need more?")
	h.talk.events <- assistant.Said("Then, well")
	h.talk.events <- assistant.Interrupted{}
	h.talk.speak("Yes, but")
	h.waitFor("asked to repeat again", count(2))
	h.gw.hangUp(user)
	if records := h.finish(); len(records) != 1 || !strings.Contains(records[0], "Then, well… Yes, but") {
		t.Errorf("records %q", records)
	}
}

func TestInterruptedSpeechIsNotPlayed(t *testing.T) {
	h := newDeskHarness(t)
	h.begin()
	h.waitFor("the caller is heard", func() bool { return h.talk.hearing() > 0 })
	h.talk.events <- assistant.Speech(slices.Repeat([]int16{9000}, 8000*60))
	h.talk.events <- assistant.Interrupted{}
	h.talk.speak("Goodbye.", assistant.Goodbye{})
	h.finish() // Not after a minute.
}

func TestTheUserIsRungWhenTheAssistantFails(t *testing.T) {
	h := newDeskHarness(t)
	h.helper.err = errors.New("key refused")
	peer := newFakePeer(t)
	h.tg.answer = peer
	h.begin()
	h.waitFor("sound on Telegram", func() bool { return peer.sent() > 10 })
	close(peer.done)
	records := h.finish()
	if len(records) != 2 || !slices.ContainsFunc(records, func(r string) bool { return strings.HasPrefix(r, "The AI cannot answer this call") }) ||
		!slices.ContainsFunc(records, func(r string) bool { return strings.Contains(r, "Result: Answered, duration") }) {
		t.Errorf("records %q", records)
	}
}

func TestTheAssistantIsNotForEveryCall(t *testing.T) {
	// A SIM without rules, and one whose rules are missing or empty, rings the user.
	for name, change := range map[string]func(*config.Route) error{
		"no rules":      func(r *config.Route) error { r.AssistantFile = ""; return nil },
		"rules missing": func(r *config.Route) error { return os.Remove(r.AssistantFile) },
		"rules empty":   func(r *config.Route) error { return os.WriteFile(r.AssistantFile, []byte(" \n"), 0600) },
	} {
		t.Run(name, func(t *testing.T) {
			h := newDeskHarness(t)
			h.tg.decline = true
			if err := change(&h.gw.cfg.Routes[0]); err != nil {
				t.Fatal(err)
			}
			h.begin()
			h.finish()
			if h.helper.started() != 0 || len(h.tg.rang) != 1 {
				t.Errorf("started %d times, rang %d times", h.helper.started(), len(h.tg.rang))
			}
		})
	}
}

func TestTheCallerHangsUpBeforeTheAssistantAnswers(t *testing.T) {
	h := newDeskHarness(t)
	h.helper.connecting = func() { h.box.set(simbox.Ended) }
	h.begin()
	records := h.finish()
	if accepts, _ := h.box.counts(); accepts != 0 || len(h.tg.rang) != 0 {
		t.Errorf("accepted %d times, rang %d times", accepts, len(h.tg.rang))
	}
	if len(records) != 1 || !strings.Contains(records[0], "Missed") {
		t.Errorf("records %q", records)
	}
}

func TestLastWordsOfACallerWhoHangsUp(t *testing.T) {
	h := newDeskHarness(t)
	h.begin()
	h.waitFor("the caller is heard", func() bool { return h.talk.hearing() > 0 })
	h.talk.events <- assistant.Said("Please leave a")
	h.talk.events <- assistant.Talking(true)
	time.Sleep(20 * time.Millisecond)
	h.box.set(simbox.Ended)
	time.Sleep(60 * time.Millisecond)
	h.talk.events <- assistant.Heard("Call me back at 6123 4567.")
	if records := h.finish(); len(records) != 1 || !strings.HasSuffix(records[0], "\n\nAI: Please leave a…\nCaller: Call me back at 6123 4567.") {
		t.Errorf("records %q", records)
	}
}

func TestATransferTakesBackTheGoodbye(t *testing.T) {
	h := newDeskHarness(t)
	h.gw.desk.owner = 60 * time.Millisecond
	h.begin()
	h.waitFor("the caller is heard", func() bool { return h.talk.hearing() > 0 })
	h.talk.events <- assistant.Goodbye{Summary: "nothing"}
	h.talk.events <- assistant.Transfer{Caller: "clinic", Purpose: "appointment"}
	h.waitFor("the assistant told", h.told(assistant.OwnerMissed))
	h.talk.speak("Please leave a message.")
	select {
	case <-h.done:
		t.Fatal("ended before a message could be left")
	case <-time.After((tailFrames + 10) * frameTime):
	}
	h.gw.hangUp(user)
	h.finish()
}

// slowPhone takes its time to withdraw a call, and may have been answered meanwhile.
type slowPhone struct {
	*fakeTelegram
	peer Peer
}

func (p slowPhone) Ring(ctx context.Context, _ int64, _ time.Duration) (Peer, error) {
	p.rang <- time.Now()
	<-ctx.Done()
	time.Sleep(400 * time.Millisecond)
	if p.peer != nil {
		return p.peer, nil
	}
	return nil, ctx.Err()
}

func TestHangingUpDoesNotWaitForTelegram(t *testing.T) {
	for name, answered := range map[string]bool{"withdrawn": false, "answered at the last moment": true} {
		t.Run(name, func(t *testing.T) {
			h := newDeskHarness(t)
			phone, want := slowPhone{fakeTelegram: h.tg}, 1
			if answered {
				phone.peer, want = newFakePeer(t), 2
			}
			h.gw.phone = phone
			h.begin()
			h.waitFor("the caller is heard", func() bool { return h.talk.hearing() > 0 })
			h.talk.events <- assistant.Transfer{Caller: "clinic", Purpose: "appointment"}
			<-h.tg.rang
			start := time.Now()
			h.gw.hangUp(user)
			h.waitFor("the caller hung up", func() bool { _, hangups := h.box.counts(); return hangups == 1 })
			if took := time.Since(start); took > 300*time.Millisecond {
				t.Errorf("hung up after %v", took)
			}

			// A Telegram call that came about after all is ended as well.
			h.finish()
			if _, ends := h.ended(); ends != want {
				t.Errorf("Telegram ended %d times", ends)
			}
		})
	}
}

func TestAMessageIsSentUntilItArrives(t *testing.T) {
	h := newDeskHarness(t)
	h.gw.resend = 20 * time.Millisecond
	h.tg.failures = 3
	h.begin()
	h.waitFor("the caller is heard", func() bool { return h.talk.hearing() > 0 })
	h.talk.speak("Goodbye.", assistant.Goodbye{Summary: "Call back 6123 4567"})
	if records := h.finish(); len(records) != 1 || !strings.Contains(records[0], "Call back 6123 4567") {
		t.Errorf("records %q", records)
	}

	// The service does not wait for it when it stops.
	h = newDeskHarness(t)
	h.gw.resend = time.Hour
	h.tg.failures = 1
	h.begin()
	h.waitFor("the caller is heard", func() bool { return h.talk.hearing() > 0 })
	h.talk.speak("Goodbye.", assistant.Goodbye{})
	h.waitFor("the first attempt", func() bool { h.tg.mu.Lock(); defer h.tg.mu.Unlock(); return h.tg.failures == 0 })
	close(h.gw.stopped)
	if records := h.finish(); len(records) != 0 {
		t.Errorf("records %q", records)
	}
}
