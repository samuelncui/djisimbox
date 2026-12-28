package gateway

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/samuelncui/djisimbox/internal/config"
	"github.com/samuelncui/djisimbox/internal/simbox"
	"github.com/samuelncui/djisimbox/internal/telegram"
	"github.com/samuelncui/djisimbox/internal/tgcalls"
)

func TestAnAnsweredCallWithoutSoundIsEnded(t *testing.T) {
	hungUp := &tgcalls.DiscardedError{Reason: tgcalls.DiscardHangup, Known: true}
	for name, test := range map[string]struct {
		prepare func(p *peer, cancel context.CancelFunc)
		want    error
	}{
		"media timeout":  {func(*peer, context.CancelFunc) {}, errNoMedia},
		"transport lost": {func(p *peer, _ context.CancelFunc) { close(p.done) }, errNoMedia},
		"withdrawn":      {func(_ *peer, cancel context.CancelFunc) { cancel() }, context.Canceled},
		"hung up by the user": {func(p *peer, _ context.CancelFunc) {
			p.ended = func() error { return hungUp }
			close(p.done)
		}, hungUp},
	} {
		t.Run(name, func(t *testing.T) {
			var ended atomic.Int32
			p := &peer{connected: make(chan struct{}), done: make(chan struct{}), timeout: 20 * time.Millisecond,
				end:   func(context.Context, tgcalls.DiscardReason) error { ended.Add(1); return nil },
				ended: func() error { return nil }}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			test.prepare(p, cancel)
			if _, err := waitConnected(ctx, p); !errors.Is(err, test.want) || ended.Load() != 1 {
				t.Fatalf("err %v, ended %d times", err, ended.Load())
			}
		})
	}
}

// problems are the ways a Telegram call fails that the user is told about, with the
// words the reply must carry.
var problems = map[string]struct {
	err  error
	want string
}{
	"no sound":     {errNoMedia, "UDP"},
	"disconnected": {&tgcalls.DiscardedError{Reason: tgcalls.DiscardDisconnect, Known: true}, "log"},
	"other":        {errors.New("rpc: INTERNAL_DETAIL"), "log"},
}

func TestOutgoingCallSaysWhyItCouldNotBePlaced(t *testing.T) {
	for name, test := range problems {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.tg.ringErr = test.err
			h.gw.outgoing(context.Background(), dial{user: user, route: h.gw.cfg.Routes[0], number: "+6591234567"})
			if reply := h.record(); !strings.Contains(reply, test.want) || strings.Contains(reply, "INTERNAL_DETAIL") {
				t.Fatalf("reply %q", reply)
			}
		})
	}
	// Declining, not answering and withdrawing need no message.
	for name, err := range map[string]error{
		"declined":  &tgcalls.DiscardedError{Reason: tgcalls.DiscardBusy, Known: true},
		"missed":    &tgcalls.DiscardedError{Reason: tgcalls.DiscardMissed, Known: true},
		"ring time": context.DeadlineExceeded,
		"hung up":   context.Canceled,
	} {
		h := newHarness(t)
		h.tg.ringErr = err
		h.gw.outgoing(context.Background(), dial{user: user, route: h.gw.cfg.Routes[0], number: "+6591234567"})
		if replies := h.tg.records(); len(replies) != 0 {
			t.Errorf("%s: %q", name, replies)
		}
	}
}

func TestIncomingCallRecordSaysWhyTelegramFailed(t *testing.T) {
	for name, test := range problems {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.tg.ringErr = test.err
			h.ring()
			record := h.record()
			lines := strings.Split(record, "\n")
			if !strings.Contains(record, "Could not connect") || !strings.Contains(lines[len(lines)-1], test.want) {
				t.Fatalf("record %q", record)
			}
			// The added line leaves the header, and the SIM call to its caller, as they were.
			if header := telegram.ParseHeader(record); header != (telegram.Header{SIM: "+6581234567", Number: "+6591234567"}) {
				t.Fatalf("header %+v", header)
			}
			if _, hangups := h.box.counts(); hangups != 0 {
				t.Fatalf("hangups %d", hangups)
			}
		})
	}
}

func TestCallBackSaysWhyItCouldNotAnswer(t *testing.T) {
	h := newHarness(t)
	h.gw.callers[user] = caller{number: "+6591234567", iccid: iccidA}
	answer := func(err error) {
		h.gw.callBack(context.Background(), Callback{User: user,
			Answer: func(context.Context) (Peer, error) { return nil, err }})
	}
	answer(&tgcalls.DiscardedError{Reason: tgcalls.DiscardHangup, Known: true})
	if replies := h.tg.records(); len(replies) != 0 {
		t.Fatalf("a withdrawn call was reported: %q", replies)
	}
	answer(errNoMedia)
	if reply := h.record(); !strings.Contains(reply, "UDP") {
		t.Fatalf("reply %q", reply)
	}
}

func TestEveryCallReasonHasItsOwnWords(t *testing.T) {
	for _, language := range []string{config.LanguageChinese, config.LanguageEnglish} {
		h := newHarness(t)
		h.gw.cfg.Language = language
		var texts []string
		for _, reason := range []telegram.Reason{telegram.ReasonOther, telegram.ReasonNotContact,
			telegram.ReasonPrivacy, telegram.ReasonLoggedOut, telegram.ReasonOffline} {
			text := h.gw.reasonText(reason)
			if text == "" || slices.Contains(texts, text) {
				t.Errorf("%s: reason %d says %q", language, reason, text)
			}
			texts = append(texts, text)
		}
		if !strings.Contains(h.gw.reasonText(telegram.ReasonLoggedOut), "sudo djisimbox setup") {
			t.Errorf("%s: no setup command", language)
		}
	}
}

func TestPhoneStoppedTellsEveryRecipientOnce(t *testing.T) {
	h := newHarness(t)
	h.gw.PhoneStopped(context.Background())
	replies := h.tg.records()
	if !slices.Equal(h.tg.to, []string{"700000001", "42"}) || !strings.Contains(replies[0], "sudo djisimbox setup") ||
		!strings.Contains(replies[0], "SMS") {
		t.Fatalf("to %q: %q", h.tg.to, replies)
	}

	// A recipient the bot cannot reach does not stop the others.
	h = newHarness(t)
	h.tg.unreachable = "700000001"
	h.gw.PhoneStopped(context.Background())
	if !slices.Equal(h.tg.to, []string{"42"}) {
		t.Fatalf("to %q", h.tg.to)
	}
}

func TestSMSCommandTakesOnlyTheNumber(t *testing.T) {
	// A number typed with separators is one number; the SIM stays selectable.
	h := newHarness(t)
	h.run()
	h.message(user, "/sms @5678 0412 345 678")
	h.message(user, "/sms @work (65) 9123-4567")
	h.waitFor("prompts", func() bool { _, prompts, _, _ := h.tg.shown(); return len(prompts) == 2 })
	_, prompts, _, _ := h.tg.shown()
	var numbers []string
	for _, prompt := range prompts {
		numbers = append(numbers, telegram.ParseHeader(prompt).Number)
	}
	slices.Sort(numbers)
	if !slices.Equal(numbers, []string{"0412345678", "6591234567"}) {
		t.Fatalf("prompts %q", prompts)
	}

	// Anything else is refused without sending, and without echoing what was sent.
	h = newHarness(t)
	h.run()
	h.message(user, "/sms 0412 345 678 hello")
	h.message(user, "/sms 0412345678\nsecret")
	h.waitFor("replies", func() bool { return len(h.tg.records()) == 2 })
	for _, reply := range h.tg.records() {
		if strings.Contains(reply, "0412") || strings.Contains(reply, "hello") || strings.Contains(reply, "secret") ||
			!strings.Contains(reply, "next message") {
			t.Fatalf("reply %q", reply)
		}
	}
	if _, prompts, _, _ := h.tg.shown(); len(prompts) != 0 {
		t.Fatalf("prompts %q", prompts)
	}
	if _, _, sent := h.box.snapshot(); len(sent) != 0 {
		t.Fatalf("sent %q", sent)
	}
}

func TestSIMSelectorWithSpacesAndLetters(t *testing.T) {
	h := newHarness(t)
	h.gw.cfg.Routes = []config.Route{
		{ICCID: iccidA, Name: "work", Recipients: []string{"700000001"}},
		{ICCID: iccidB, Name: "Work Phone", Recipients: []string{"700000001"}},
		{ICCID: "890000000000000ABCDE", Name: "data", Recipients: []string{"700000001"}},
	}
	h.run()
	for _, test := range []struct{ command, sim string }{
		{"/sms @work phone +6591234567", "Work Phone"}, // The longest name wins.
		{"/sms @WORK +6591234567", "work"},
		{"/sms @bcde +6591234567", "data"},
		{"/sms @9999 +6591234567", "Work Phone"},
	} {
		_, before, _, _ := h.tg.shown()
		h.message(user, test.command)
		h.waitFor(test.command, func() bool { _, prompts, _, _ := h.tg.shown(); return len(prompts) == len(before)+1 })
		_, prompts, _, _ := h.tg.shown()
		if header := telegram.ParseHeader(prompts[len(before)]); header.SIM != test.sim || header.Number != "+6591234567" {
			t.Errorf("%s: %+v", test.command, header)
		}
	}
	h.message(user, "/sms @workshop +6591234567")
	h.waitFor("reply", func() bool { return len(h.tg.records()) == 1 })
	if reply := h.tg.records()[0]; !strings.HasPrefix(reply, "There is no such SIM: workshop.") {
		t.Fatalf("reply %q", reply)
	}
}

// callBack places a Telegram call to the account and reports whether it was answered.
func (h *harness) callBack() bool {
	h.t.Helper()
	peer := newFakePeer(h.t)
	close(peer.done)
	answered := make(chan bool, 1)
	h.run()
	time.Sleep(10 * time.Millisecond)
	h.gw.Callback(Callback{User: user,
		Answer: func(context.Context) (Peer, error) { answered <- true; return peer, nil },
		Reject: func(context.Context) error { answered <- false; return nil }})
	return <-answered
}

func TestCallBackUsesACallerThatCameDuringAnotherCall(t *testing.T) {
	arriving := func(h *harness, number string) { h.arrives(iccidA, number) }

	// No call loop takes the second call, as during another call.
	h := newHarness(t)
	h.box.dialTo = simbox.Ended
	arriving(h, "+6590000001")
	arriving(h, "+6590000002")
	if !h.callBack() {
		t.Fatal("not answered")
	}
	if dialed := h.dialedAfterBusy(); len(dialed) != 1 || dialed[0] != iccidA+" +6590000002" {
		t.Fatalf("dialed %q", dialed)
	}

	// A call without a number leaves nothing to call back.
	h = newHarness(t)
	arriving(h, "+6590000001")
	arriving(h, "")
	if h.callBack() {
		t.Fatal("called back an older caller")
	}
}

func TestRepliesCarryNoRawErrors(t *testing.T) {
	const detail = "org.example.Error.Detail"
	missing := config.Route{ICCID: "89000000000000000001", Recipients: []string{"700000001"}}
	for name, test := range map[string]struct {
		act  func(h *harness)
		want string
	}{
		"audio not ready": {func(h *harness) {
			h.box.silence()
			h.gw.outgoing(context.Background(), dial{user: user, route: h.gw.cfg.Routes[0], number: "+6591234567"})
		}, "call audio"},
		"no modem for the call": {func(h *harness) {
			h.gw.outgoing(context.Background(), dial{user: user, route: missing, number: "+6591234567"})
		}, "connected modem"},
		"no modem for the SMS": {func(h *harness) {
			h.gw.sendSMS(context.Background(), user, missing, "+6591234567", "hi")
		}, "connected modem"},
		"modems not readable": {func(h *harness) {
			h.box.send = func(context.Context) error { return fmt.Errorf("%w: %s", simbox.ErrModems, detail) }
			h.gw.sendSMS(context.Background(), user, h.gw.cfg.Routes[0], "+6591234567", "hi")
		}, "log of the device"},
		"refused": {func(h *harness) {
			h.box.send = func(context.Context) error { return errors.New(detail) }
			h.gw.sendSMS(context.Background(), user, h.gw.cfg.Routes[0], "+6591234567", "hi")
		}, "refused"},
		"unknown outcome": {func(h *harness) {
			h.box.send = func(context.Context) error { return simbox.ErrOutcomeUnknown }
			h.gw.sendSMS(context.Background(), user, h.gw.cfg.Routes[0], "+6591234567", "hi")
		}, "I do not know if the SMS"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			test.act(h)
			if reply := h.record(); !strings.Contains(reply, test.want) || strings.Contains(reply, detail) {
				t.Fatalf("reply %q", reply)
			}
			if !strings.Contains(h.logs.String(), "level=WARN") {
				t.Fatalf("not logged:\n%s", h.logs.String())
			}
		})
	}
}

func TestSlowSMSIsReportedPendingThenFinal(t *testing.T) {
	h := newHarness(t)
	h.gw.smsWait = 20 * time.Millisecond
	release := make(chan struct{})
	h.box.send = func(context.Context) error { <-release; return nil }
	h.run()
	done := sync.OnceFunc(func() { close(release) })
	t.Cleanup(done) // Before the call loop's cleanup, which waits for the send.
	h.gw.Message(context.Background(), telegram.Incoming{From: user, Text: "hi",
		Replied: telegram.FormatSMSPrompt(config.LanguageEnglish, "work", "+6591234567", false)})
	h.waitFor("pending", func() bool { return len(h.tg.records()) == 1 })
	time.Sleep(60 * time.Millisecond)
	if replies := h.tg.records(); len(replies) != 1 || !strings.Contains(replies[0], "Do not send it again") {
		t.Fatalf("replies %q", replies)
	}
	done()
	h.waitFor("result", func() bool { return len(h.tg.records()) == 2 })
	if result := h.tg.records()[1]; result != "The SMS was sent to +6591234567." {
		t.Fatalf("result %q", result)
	}
}

func TestShutdownEndsAPendingSMS(t *testing.T) {
	h := newHarness(t)
	release := make(chan struct{})
	h.box.send = func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return simbox.ErrOutcomeUnknown
		case <-release:
			return nil
		}
	}
	h.run()
	t.Cleanup(func() { close(release) })
	ctx, cancel := context.WithCancel(context.Background())
	h.gw.Message(ctx, telegram.Incoming{From: user, Text: "hi",
		Replied: telegram.FormatSMSPrompt(config.LanguageEnglish, "work", "+6591234567", false)})
	h.waitFor("send", func() bool { _, _, sent := h.box.snapshot(); return len(sent) == 1 })
	cancel()
	h.waitFor("reply", func() bool { return len(h.tg.records()) == 1 })
	if reply := h.tg.records()[0]; !strings.Contains(reply, "I do not know if the SMS") {
		t.Fatalf("reply %q", reply)
	}
}

func TestSharedNameSelectsNoSIMByItself(t *testing.T) {
	// Two of the user's SIMs have the same name: a command must not pick one of them silently.
	routes := []config.Route{{ICCID: "89000000000000001111", Name: "Work"}, {ICCID: "89000000000000002222", Name: "work"}}
	if _, typed, err := pickRoutes(routes, "@work +6591234567"); !errors.Is(err, errSharedName) || !strings.EqualFold(typed, "work") {
		t.Fatalf("err=%v, typed %q", err, typed)
	}
	picked, rest, err := pickRoutes(routes, "@2222 +6591234567")
	if err != nil || len(picked) != 1 || picked[0].ICCID != routes[1].ICCID || rest != "+6591234567" {
		t.Fatalf("routes %v, rest %q, err %v", picked, rest, err)
	}

	// A label that fits both, as two unnamed SIMs with one configured number, picks neither.
	h := newHarness(t)
	same := []config.Route{{ICCID: "89000000000000001111", Number: "+6591234567"}, {ICCID: "89000000000000002222", Number: "+6591234567"}}
	if _, err := h.gw.routeByLabel(same, "+6591234567"); !errors.Is(err, errSharedName) {
		t.Fatalf("err = %v", err)
	}
}
