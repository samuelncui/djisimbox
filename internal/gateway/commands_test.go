package gateway

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/djisimbox/internal/config"
	"github.com/samuelncui/djisimbox/internal/modem"
	"github.com/samuelncui/djisimbox/internal/telegram"
)

// run starts the call loop and stops it when the test ends.
func (h *harness) run() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.gw.Run(ctx) }()
	h.t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			h.t.Error(err)
		}
	})
}

// message delivers a text message from a user.
func (h *harness) message(from int64, text string) {
	h.gw.Message(context.Background(), telegram.Incoming{From: from, Text: text})
}

// dialedAfterBusy waits for one call the far end rejects and returns what was dialed.
func (h *harness) dialedAfterBusy() []string {
	h.t.Helper()
	h.waitFor("record", func() bool { return len(h.tg.records()) == 1 })
	dialed, _, _ := h.modem.snapshot()
	return dialed
}

// callingFromOneSIM leaves only the first SIM for phone calls, so that no call asks which to use.
func (h *harness) callingFromOneSIM() *harness {
	off := false
	h.gw.cfg.Routes[1].Calls = &off
	return h
}

// waitFor polls until cond holds.
func (h *harness) waitFor(what string, cond func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (m *fakeModem) snapshot() (dialed, tones, sms []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.dialed...), append([]string(nil), m.tones...), append([]string(nil), m.sms...)
}

func TestOutgoingCallRingsTheUserThenDials(t *testing.T) {
	h := newHarness(t).callingFromOneSIM()
	peer := newFakePeer(t)
	h.tg.answer = peer
	h.modem.dialTo = modem.CallRingingOut
	h.run()
	time.Sleep(10 * time.Millisecond)
	h.message(user, "/call +65 9123-4567")

	// The user is rung first; the number is dialed after they answer.
	<-h.tg.rang
	h.waitFor("dial", func() bool { d, _, _ := h.modem.snapshot(); return len(d) == 1 })
	if dialed, _, _ := h.modem.snapshot(); dialed[0] != string(modemPath)+" +6591234567" {
		t.Fatalf("dialed %q", dialed)
	}
	// Ringback plays until the far end answers.
	h.waitFor("ringback", func() bool { return peer.sent() >= 5 })
	h.modem.set(modem.CallActive)
	time.Sleep(100 * time.Millisecond)

	// A digit during the call is a tone, not a new call; so is a tap on the keypad shown meanwhile.
	h.waitFor("keypad", func() bool { keypads, _, _, _ := h.tg.shown(); return len(keypads) == 1 })
	if keypads, _, _, _ := h.tg.shown(); !strings.Contains(keypads[0], "On a call") || !strings.Contains(keypads[0], "+6591234567") {
		t.Fatalf("keypad %q", keypads)
	}
	h.message(user, "1#")
	h.waitFor("tones", func() bool { _, tones, _ := h.modem.snapshot(); return len(tones) == 1 })
	h.gw.Press(context.Background(), telegram.Press{From: user, ID: "1", Data: telegram.ActionTone + "5"})
	h.waitFor("tones", func() bool { _, tones, _ := h.modem.snapshot(); return len(tones) == 2 })
	if _, tones, _ := h.modem.snapshot(); tones[0] != string(callPath)+" 1#" || tones[1] != string(callPath)+" 5" {
		t.Fatalf("tones %q", tones)
	}

	// /hangup ends the call and the record follows.
	h.message(user, "/hangup")
	h.waitFor("record", func() bool { return len(h.tg.records()) == 1 })
	if record := h.tg.records()[0]; !strings.Contains(record, "outgoing") || !strings.Contains(record, "Answered") ||
		!strings.Contains(record, "+6581234567") {
		t.Fatalf("record %q", record)
	}
	if _, hangups := h.modem.counts(); hangups != 1 {
		t.Fatalf("hangups = %d", hangups)
	}
	// The keypad goes away with the call.
	if _, _, _, cleared := h.tg.shown(); len(cleared) != 1 || cleared[0] != 101 {
		t.Fatalf("cleared %v", cleared)
	}
}

func TestOutgoingCallFarEndBusy(t *testing.T) {
	h := newHarness(t).callingFromOneSIM()
	h.tg.answer = newFakePeer(t)
	h.modem.dialTo = modem.CallTerminated
	h.run()
	time.Sleep(10 * time.Millisecond)
	h.message(user, "+6591234567")
	h.waitFor("record", func() bool { return len(h.tg.records()) == 1 })
	if record := h.tg.records()[0]; !strings.Contains(record, "outgoing") || !strings.Contains(record, "Missed") {
		t.Fatalf("record %q", record)
	}
}

func TestCallBackTheLastCaller(t *testing.T) {
	h := newHarness(t)
	h.tg.decline = true
	h.ring() // An incoming call from +6591234567, declined.
	h.modem.set(modem.CallRingingIn)
	h.modem.dialTo = modem.CallActive
	h.run()
	time.Sleep(10 * time.Millisecond)

	peer := newFakePeer(t)
	close(peer.done) // The user hangs up right after the call back connects.
	answered := make(chan bool, 1)
	ok := h.gw.Callback(Callback{User: user,
		Answer: func(context.Context) (Peer, error) { answered <- true; return peer, nil },
		Reject: func(context.Context) error { answered <- false; return nil }})
	if !ok || !<-answered {
		t.Fatal("call back was not answered")
	}
	h.waitFor("dial", func() bool { d, _, _ := h.modem.snapshot(); return len(d) == 1 })
	if dialed, _, _ := h.modem.snapshot(); dialed[0] != string(modemPath)+" +6591234567" {
		t.Fatalf("dialed %q", dialed)
	}
}

func TestCallBackWithoutACaller(t *testing.T) {
	h := newHarness(t)
	h.run()
	time.Sleep(10 * time.Millisecond)
	rejected := make(chan struct{})
	h.gw.Callback(Callback{User: user,
		Answer: func(context.Context) (Peer, error) { t.Error("answered"); return nil, nil },
		Reject: func(context.Context) error { close(rejected); return nil }})
	<-rejected
	h.waitFor("reply", func() bool { return len(h.tg.records()) == 1 })
	if reply := h.tg.records()[0]; !strings.Contains(reply, "no caller to call back") {
		t.Fatalf("reply %q", reply)
	}
	// Strangers cannot call the gateway at all.
	if h.gw.Callback(Callback{User: 7}) {
		t.Fatal("a stranger's call was taken")
	}
}

func TestSMSCommand(t *testing.T) {
	h := newHarness(t)
	h.run()
	h.message(user, "/sms @work +6591234567")
	h.waitFor("prompt", func() bool { _, prompts, _, _ := h.tg.shown(); return len(prompts) == 1 })
	_, prompts, _, _ := h.tg.shown()
	h.gw.Message(context.Background(), telegram.Incoming{From: user, Text: "你好\n第二行", Replied: prompts[0]})
	h.waitFor("reply", func() bool { return len(h.tg.records()) == 1 })
	_, _, sms := h.modem.snapshot()
	if len(sms) != 1 || sms[0] != string(modemB)+" +6591234567 你好\n第二行" {
		t.Fatalf("sms %q", sms)
	}
	if reply := h.tg.records()[0]; reply != "The SMS was sent to +6591234567." {
		t.Fatalf("reply %q", reply)
	}
}

func TestDeliveryReports(t *testing.T) {
	for _, test := range []struct {
		name       string
		uneditable bool
		reports    []modem.DeliveryReport
		want       []string
	}{
		{"delivered", false, []modem.DeliveryReport{{Outcome: modem.Delivered, After: 2600 * time.Millisecond}},
			[]string{"The SMS was delivered to +6591234567. It took 3 s."}},
		{"delivered after a while", false, []modem.DeliveryReport{{Outcome: modem.DeliveryRetrying, After: time.Minute},
			{Outcome: modem.Delivered, After: 3 * time.Hour}},
			[]string{"The SMS was sent to +6591234567.", "The SMS to +6591234567 is not delivered yet. The carrier will try again. You do not have to do anything.",
				"The SMS was delivered to +6591234567. It took 3 h."}},
		{"not delivered", false, []modem.DeliveryReport{{Outcome: modem.Undelivered}},
			[]string{"The SMS was sent to +6591234567.", "The SMS to +6591234567 was not delivered. The carrier stopped trying. Check the number, or send the SMS again later."}},
		{"nothing known", false, []modem.DeliveryReport{{Outcome: modem.DeliveryUnconfirmed}}, []string{"The SMS was sent to +6591234567."}},
		{"message gone", true, []modem.DeliveryReport{{Outcome: modem.Delivered, After: 5 * time.Minute}},
			[]string{"The SMS was sent to +6591234567.", "The SMS was delivered to +6591234567. It took 5 min."}},
	} {
		t.Run(test.name, func(t *testing.T) {
			// The first report comes before the answer to the user is out.
			h := newHarness(t)
			h.tg.uneditable = test.uneditable
			h.modem.sendSMS = func(context.Context) error {
				h.modem.mu.Lock()
				report := h.modem.report
				h.modem.mu.Unlock()
				report(test.reports[0])
				return nil
			}
			h.run()
			h.gw.Message(context.Background(), telegram.Incoming{From: user, Text: "hi",
				Replied: telegram.FormatSMSPrompt(config.LanguageEnglish, "work", "+6591234567", false)})
			h.waitFor("answer", func() bool { return len(h.tg.records()) >= min(2, len(test.want)) })
			for _, report := range test.reports[1:] {
				h.modem.report(report)
			}
			h.waitFor("reports", func() bool { return slices.Equal(h.tg.records(), test.want) })
			time.Sleep(20 * time.Millisecond)
			if got := h.tg.records(); !slices.Equal(got, test.want) {
				t.Fatalf("shown %q", got)
			}
		})
	}
}

func TestUserPicksTheSIM(t *testing.T) {
	const number = "+6591234567"
	press := func(h *harness, i, row int) {
		h.t.Helper()
		h.waitFor("question", func() bool { return len(h.tg.records()) > i })
		h.tg.mu.Lock()
		text, button, first := h.tg.sent[i], h.tg.keyboards[i][row][0], h.tg.keyboards[i][0][0]
		h.tg.mu.Unlock()
		if first.Text != "+6581234567" {
			h.t.Fatalf("the first SIM is called %q", first.Text)
		}
		h.gw.Press(context.Background(), telegram.Press{From: user, ID: "1", Data: button.Data, MessageID: int64(i + 1), Message: text})
	}

	// /sms alone asks for the SIM, then for the number; a number given with it is not asked for again.
	h := newHarness(t)
	h.run()
	h.message(user, "/sms")
	h.waitFor("question", func() bool { return len(h.tg.records()) == 1 })
	if text, keyboard := h.tg.records()[0], h.tg.keyboards[0]; !strings.Contains(text, "From which SIM?") || len(keyboard) != 2 ||
		keyboard[0][0].Text != "+6581234567" || keyboard[1][0].Text != "work" {
		t.Fatalf("question %q with %+v", text, keyboard)
	}
	press(h, 0, 1)
	h.waitFor("number prompt", func() bool { _, prompts, _, _ := h.tg.shown(); return len(prompts) == 1 })
	h.message(user, "/sms "+number)
	press(h, 1, 0)
	h.waitFor("text prompt", func() bool { _, prompts, _, _ := h.tg.shown(); return len(prompts) == 2 })
	_, prompts, _, _ := h.tg.shown()
	for i, want := range []telegram.Header{{SIM: "work", Ask: telegram.AskSMSNumber}, {SIM: "+6581234567", Number: number}} {
		if got := telegram.ParseHeader(prompts[i]); got != want {
			t.Errorf("prompt %q: %+v, want %+v", prompts[i], got, want)
		}
	}
	// The buttons go away with the answer. An answer in writing picks nothing and sends nothing.
	h.waitFor("buttons removed", func() bool { _, _, _, cleared := h.tg.shown(); return len(cleared) == 2 })
	h.gw.Message(context.Background(), telegram.Incoming{From: user, Text: "On my way", Replied: h.tg.records()[1]})
	h.waitFor("hint", func() bool { return len(h.tg.records()) == 3 })
	if _, _, sent := h.modem.snapshot(); len(sent) != 0 || !strings.Contains(h.tg.records()[2], "Tap a button") {
		t.Fatalf("sent %q, replied %q", sent, h.tg.records()[2])
	}

	// Every way of asking for a call asks for the SIM too, and the call goes out from the one picked.
	for name, message := range map[string]telegram.Incoming{
		"command": {Text: "/call " + number}, "number": {Text: number}, "contact": {Contact: number},
		"contact as a reply": {Contact: number, Replied: "Commands: ..."},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.tg.answer = newFakePeer(t)
			h.modem.dialTo = modem.CallTerminated
			h.run()
			time.Sleep(10 * time.Millisecond)
			message.From = user
			h.gw.Message(context.Background(), message)
			press(h, 0, 1)
			h.waitFor("dial", func() bool { d, _, _ := h.modem.snapshot(); return len(d) == 1 })
			if dialed, _, _ := h.modem.snapshot(); dialed[0] != string(modemB)+" "+number {
				t.Fatalf("dialed %q", dialed)
			}
		})
	}

	// During another call the tap says so, and the buttons stay for another try.
	h = newHarness(t)
	h.run()
	time.Sleep(10 * time.Millisecond)
	h.message(user, "/call @5678 "+number)
	<-h.tg.rang
	h.message(user, "/call "+number)
	press(h, 0, 1)
	h.waitFor("busy", func() bool { _, _, answers, _ := h.tg.shown(); return len(answers) == 1 })
	if _, _, answers, cleared := h.tg.shown(); answers[0] != "A call is in progress. Wait until it ends. Then try again." || len(cleared) != 0 {
		t.Fatalf("answers %q, cleared %v", answers, cleared)
	}

	// A SIM that is not the user's cannot be picked, whatever the button says.
	h = newHarness(t)
	h.run()
	h.gw.Press(context.Background(), telegram.Press{From: 42, ID: "1", Data: "sms-from:" + iccidA, Message: "x"})
	h.waitFor("answer", func() bool { _, _, answers, _ := h.tg.shown(); return len(answers) == 1 })
	if _, prompts, answers, _ := h.tg.shown(); len(prompts) != 0 || !strings.HasPrefix(answers[0], "There is no such SIM: ICCID ending 5678.") {
		t.Fatalf("prompts %q, answers %q", prompts, answers)
	}
}

func TestRecentNumbersAreOffered(t *testing.T) {
	// An SMS, a call out and an answered call make a number a recent one, for that user only.
	h := newHarness(t).callingFromOneSIM()
	h.tg.answer = newFakePeer(t)
	close(h.tg.answer.done)
	h.modem.dialTo = modem.CallTerminated
	h.run()
	time.Sleep(10 * time.Millisecond)
	h.gw.Incoming(Ring{User: user, Label: "+6581234567", Call: modem.Message{Modem: modemPath, Path: callPath, Sender: "+6591234567", SIMID: iccidA}})
	h.waitFor("incoming call", func() bool { return len(h.tg.records()) == 1 && !h.gw.busy() })
	h.message(user, "/call +6590000001")
	h.waitFor("call", func() bool { d, _, _ := h.modem.snapshot(); return len(d) == 1 && !h.gw.busy() })
	h.gw.Message(context.Background(), telegram.Incoming{From: user, Text: "hi",
		Replied: telegram.FormatSMSPrompt(config.LanguageEnglish, "work", "+6590000002", false)})
	h.waitFor("SMS", func() bool { h.gw.mu.Lock(); defer h.gw.mu.Unlock(); return len(h.gw.contacts[user]) == 3 })
	if got := h.gw.contacts; !slices.Equal(got[user], []string{"+6590000002", "+6590000001", "+6591234567"}) || len(got) != 1 {
		t.Fatalf("contacts %v", got)
	}

	// Asking for a number offers them, above the question.
	offered := len(h.tg.records())
	h.message(user, "/sms @work")
	h.waitFor("question", func() bool { _, prompts, _, _ := h.tg.shown(); return len(prompts) == 1 })
	text, keyboard := h.tg.records()[offered], h.tg.keyboards[offered]
	if !strings.Contains(text, "Recent numbers:") || len(keyboard) != 3 || keyboard[1][0].Text != "+6590000001" {
		t.Fatalf("offered %q with %+v", text, keyboard)
	}

	// A tap goes on with the number, from the SIM of the question; so does one for a call.
	h.gw.Press(context.Background(), telegram.Press{From: user, ID: "1", Data: keyboard[1][0].Data, Message: text})
	h.waitFor("text prompt", func() bool { _, prompts, _, _ := h.tg.shown(); return len(prompts) == 2 })
	if _, prompts, _, _ := h.tg.shown(); telegram.ParseHeader(prompts[1]) != (telegram.Header{SIM: "work", Number: "+6590000001"}) {
		t.Fatalf("prompt %q", prompts[1])
	}
	text, keyboard = telegram.FormatContacts(config.LanguageEnglish, "+6581234567", telegram.AskCallNumber, []string{"+6590000002"})
	h.gw.Press(context.Background(), telegram.Press{From: user, ID: "2", Data: keyboard[0][0].Data, Message: text})
	h.waitFor("call", func() bool { d, _, _ := h.modem.snapshot(); return len(d) == 2 })
	if dialed, _, _ := h.modem.snapshot(); dialed[1] != string(modemPath)+" +6590000002" {
		t.Fatalf("dialed %q", dialed)
	}
}

func TestContactsAreFewAndUnique(t *testing.T) {
	h := newHarness(t)
	for _, number := range []string{"100", "101", "102", "103", "104", "105", "103", "DBS", ""} {
		h.gw.contacted(user, number)
	}
	if got := h.gw.contacts[user]; !slices.Equal(got, []string{"103", "105", "104", "102", "101"}) {
		t.Fatalf("contacts %v", got)
	}
}

func TestStrangersAreIgnored(t *testing.T) {
	h := newHarness(t)
	h.run()
	h.message(7, "/sms +6591234567")
	h.message(7, "/call +6591234567")
	time.Sleep(100 * time.Millisecond)
	if _, _, sms := h.modem.snapshot(); len(sms) != 0 || len(h.tg.records()) != 0 || len(h.tg.rang) != 0 {
		t.Fatal("a stranger's command was acted on")
	}
}

func TestSIMSelectorAndHelp(t *testing.T) {
	h := newHarness(t)
	h.run()
	h.message(user, "/sms @1234 +6591234567")
	h.message(user, "hello")
	h.message(user, "/hangup")
	h.waitFor("replies", func() bool { return len(h.tg.records()) == 3 })
	joined := strings.Join(h.tg.records(), "\n---\n")
	for _, want := range []string{"no such SIM: 1234", "Commands (", "There is no call now."} {
		if !strings.Contains(joined, want) {
			t.Fatalf("replies lack %q:\n%s", want, joined)
		}
	}
	// The ICCID's last digits select the second SIM.
	routes, rest, err := pickRoutes(h.gw.routesFor(user), "@9999 +6591234567")
	if err != nil || len(routes) != 1 || routes[0].ICCID != iccidB || rest != "+6591234567" {
		t.Fatalf("routes %+v, rest %q, %v", routes, rest, err)
	}
}

func TestRingbackCadence(t *testing.T) {
	frame := make([]int16, 160)
	ringbackFrame(frame, 10)
	if peak := maxAbs(frame); peak < 4000 {
		t.Fatalf("tone frame peak %d", peak)
	}
	ringbackFrame(frame, 100)
	if peak := maxAbs(frame); peak != 0 {
		t.Fatalf("silent frame peak %d", peak)
	}
}

func maxAbs(frame []int16) int {
	peak := 0
	for _, s := range frame {
		peak = max(peak, int(s), -int(s))
	}
	return peak
}

func TestSharedContactDials(t *testing.T) {
	h := newHarness(t).callingFromOneSIM()
	h.tg.answer = newFakePeer(t)
	h.modem.dialTo = modem.CallTerminated
	h.run()
	time.Sleep(10 * time.Millisecond)
	h.gw.Message(context.Background(), telegram.Incoming{From: user, Contact: "+65 9123 4567"})
	if dialed := h.dialedAfterBusy(); len(dialed) != 1 || dialed[0] != string(modemPath)+" +6591234567" {
		t.Fatalf("dialed %q", dialed)
	}
}

func TestReplyToNotice(t *testing.T) {
	sms := telegram.Format(telegram.Message{Language: config.LanguageEnglish, Label: "work", Sender: "+6591234567",
		Text: "Running late?"})[0]
	record := telegram.FormatCallRecord(telegram.CallRecord{Language: config.LanguageEnglish, Label: "+6581234567",
		Number: "+6598765432", Outcome: telegram.Missed})[0]
	stale := telegram.FormatCall(telegram.Call{Language: config.LanguageEnglish, Label: "old", Number: "+6591234567"})

	// Text replied to an SMS notice goes back to its sender, from the notice's SIM.
	h := newHarness(t)
	h.run()
	h.gw.Message(context.Background(), telegram.Incoming{From: user, Text: "On my way", Replied: sms})
	h.waitFor("reply", func() bool { return len(h.tg.records()) == 1 })
	if _, _, sent := h.modem.snapshot(); len(sent) != 1 || sent[0] != string(modemB)+" +6591234567 On my way" {
		t.Fatalf("sms %q", sent)
	}

	// A reply to anything else is an ordinary message; a SIM the user no longer has is reported.
	h.gw.Message(context.Background(), telegram.Incoming{From: user, Text: "hello", Replied: "Commands: ..."})
	h.gw.Message(context.Background(), telegram.Incoming{From: user, Text: "hi", Replied: stale})
	h.waitFor("replies", func() bool { return len(h.tg.records()) == 3 })
	joined := strings.Join(h.tg.records(), "\n---\n")
	for _, want := range []string{"Commands", "no such SIM: old"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("replies lack %q:\n%s", want, joined)
		}
	}

	// /call replied to a call record calls its number back, on the SIM its own number names.
	h = newHarness(t)
	h.tg.answer = newFakePeer(t)
	h.modem.dialTo = modem.CallTerminated
	h.run()
	time.Sleep(10 * time.Millisecond)
	h.gw.Message(context.Background(), telegram.Incoming{From: user, Text: "/call", Replied: record})
	if dialed := h.dialedAfterBusy(); len(dialed) != 1 || dialed[0] != string(modemPath)+" +6598765432" {
		t.Fatalf("dialed %q", dialed)
	}

	// Strangers' contacts and replies are ignored.
	h = newHarness(t)
	h.run()
	h.gw.Message(context.Background(), telegram.Incoming{From: 7, Contact: "+6591234567"})
	h.gw.Message(context.Background(), telegram.Incoming{From: 7, Text: "hi", Replied: sms})
	time.Sleep(100 * time.Millisecond)
	if dialed, _, sent := h.modem.snapshot(); len(dialed) != 0 || len(sent) != 0 || len(h.tg.records()) != 0 {
		t.Fatal("a stranger's message was acted on")
	}
}

func TestNoticeButtons(t *testing.T) {
	sms := telegram.Format(telegram.Message{Language: config.LanguageEnglish, Label: "work", Sender: "+6591234567",
		Text: "Running late?"})[0]

	// Reply by SMS asks for the text; the answer to that prompt goes to the number.
	h := newHarness(t)
	h.run()
	h.gw.Press(context.Background(), telegram.Press{From: user, ID: "1", Data: telegram.ActionSMS, Message: sms})
	h.waitFor("prompt", func() bool { _, prompts, _, _ := h.tg.shown(); return len(prompts) == 1 })
	_, prompts, _, _ := h.tg.shown()
	h.gw.Message(context.Background(), telegram.Incoming{From: user, Text: "On my way", Replied: prompts[0]})
	h.waitFor("sms", func() bool { _, _, sent := h.modem.snapshot(); return len(sent) == 1 })
	if _, _, sent := h.modem.snapshot(); sent[0] != string(modemB)+" +6591234567 On my way" {
		t.Fatalf("sms %q", sent)
	}

	// Hang up and keypad tones without a call say so; strangers' taps are not answered.
	h.gw.Press(context.Background(), telegram.Press{From: user, ID: "2", Data: telegram.ActionHangup})
	h.gw.Press(context.Background(), telegram.Press{From: user, ID: "3", Data: telegram.ActionTone + "5"})
	h.gw.Press(context.Background(), telegram.Press{From: 7, ID: "4", Data: telegram.ActionCall, Message: sms})
	h.waitFor("answers", func() bool { _, _, answers, _ := h.tg.shown(); return len(answers) == 3 })
	time.Sleep(50 * time.Millisecond)
	if _, _, answers, _ := h.tg.shown(); len(answers) != 3 || slices.Index(answers, "") < 0 ||
		strings.Count(strings.Join(answers, "|"), "There is no call now.") != 2 {
		t.Fatalf("answers %q", answers)
	}

	// Call back dials the notice's number on its SIM.
	h = newHarness(t)
	h.tg.answer = newFakePeer(t)
	h.modem.dialTo = modem.CallTerminated
	h.run()
	time.Sleep(10 * time.Millisecond)
	h.gw.Press(context.Background(), telegram.Press{From: user, ID: "5", Data: telegram.ActionCall, Message: sms})
	if dialed := h.dialedAfterBusy(); len(dialed) != 1 || dialed[0] != string(modemB)+" +6591234567" {
		t.Fatalf("dialed %q", dialed)
	}
	// The call record offers the same buttons.
	if record := h.tg.records()[0]; !strings.Contains(record, "Call log") || len(h.tg.keyboards[0]) != 1 ||
		h.tg.keyboards[0][0][0].Data != telegram.ActionCall {
		t.Fatalf("record %q with %+v", record, h.tg.keyboards)
	}
}

func TestWithoutPhoneCalls(t *testing.T) {
	h := newHarness(t)
	h.gw = New(h.gw.cfg, h.modem, nil, h.tg, h.audio, nil,
		slog.New(slog.NewTextHandler(&h.logs, nil)))
	h.run()
	h.message(user, "/call +6591234567")
	h.gw.Message(context.Background(), telegram.Incoming{From: user, Contact: "+6591234567"})
	h.message(user, "hello")
	h.gw.Message(context.Background(), telegram.Incoming{From: user, Text: "hi",
		Replied: telegram.FormatSMSPrompt(config.LanguageEnglish, "work", "+6591234567", false)})
	h.waitFor("replies", func() bool { return len(h.tg.records()) == 4 })
	joined := strings.Join(h.tg.records(), "\n---\n")
	if strings.Count(joined, "Phone calls are not set up.") != 2 || strings.Contains(joined, "/call") ||
		!strings.Contains(joined, "The SMS was sent to +6591234567.") {
		t.Fatalf("replies:\n%s", joined)
	}
	var names []string
	for _, command := range h.gw.Commands() {
		names = append(names, command.Name)
	}
	if strings.Join(names, " ") != "sms help" {
		t.Fatalf("menu %v", names)
	}
}

func TestCommandsAskForWhatIsMissing(t *testing.T) {
	// /call alone asks for the number; the reply, or a contact shared as the reply, is dialed.
	h := newHarness(t).callingFromOneSIM()
	h.tg.answer = newFakePeer(t)
	h.modem.dialTo = modem.CallTerminated
	h.run()
	time.Sleep(10 * time.Millisecond)
	h.message(user, "/call")
	h.waitFor("prompt", func() bool { _, prompts, _, _ := h.tg.shown(); return len(prompts) == 1 })
	_, prompts, _, _ := h.tg.shown()
	if !strings.HasPrefix(prompts[0], "Call\nSIM: +6581234567\n\n") {
		t.Fatalf("prompt %q", prompts[0])
	}
	h.gw.Message(context.Background(), telegram.Incoming{From: user, Text: "+65 9123 4567", Replied: prompts[0]})
	if dialed := h.dialedAfterBusy(); len(dialed) != 1 || dialed[0] != string(modemPath)+" +6591234567" {
		t.Fatalf("dialed %q", dialed)
	}
	h.gw.Message(context.Background(), telegram.Incoming{From: user, Contact: "+6598765432", Replied: prompts[0]})
	h.waitFor("second call", func() bool { d, _, _ := h.modem.snapshot(); return len(d) == 2 })
	if dialed, _, _ := h.modem.snapshot(); dialed[1] != string(modemPath)+" +6598765432" {
		t.Fatalf("dialed %q", dialed)
	}

	// /sms alone asks for the number, then for the text; /sms with a number asks for the text.
	h = newHarness(t)
	h.run()
	h.message(user, "/sms @5678")
	h.waitFor("number prompt", func() bool { _, prompts, _, _ := h.tg.shown(); return len(prompts) == 1 })
	_, prompts, _, _ = h.tg.shown()
	h.gw.Message(context.Background(), telegram.Incoming{From: user, Text: "+6591234567", Replied: prompts[0]})
	h.message(user, "/sms @work +6598765432")
	h.waitFor("text prompts", func() bool { _, prompts, _, _ := h.tg.shown(); return len(prompts) == 3 })
	_, prompts, _, _ = h.tg.shown()
	for _, prompt := range prompts[1:] {
		h.gw.Message(context.Background(), telegram.Incoming{From: user, Text: "On my way", Replied: prompt})
	}
	h.waitFor("sms", func() bool { _, _, sent := h.modem.snapshot(); return len(sent) == 2 })
	_, _, sent := h.modem.snapshot()
	slices.Sort(sent)
	want := []string{string(modemPath) + " +6591234567 On my way", string(modemB) + " +6598765432 On my way"}
	if strings.Join(sent, "|") != strings.Join(want, "|") {
		t.Fatalf("sms %q", sent)
	}

	// Without phone calls, /call says so instead of asking.
	h = newHarness(t)
	h.gw = New(h.gw.cfg, h.modem, nil, h.tg, h.audio, nil,
		slog.New(slog.NewTextHandler(&h.logs, nil)))
	h.run()
	h.message(user, "/call")
	h.waitFor("reply", func() bool { return len(h.tg.records()) == 1 })
	if _, prompts, _, _ := h.tg.shown(); len(prompts) != 0 || !strings.HasPrefix(h.tg.records()[0], "Phone calls are not set up.") {
		t.Fatalf("prompts %q, reply %q", prompts, h.tg.records())
	}
}

func TestSIMKeptOutOfPhoneCalls(t *testing.T) {
	off := false
	h := newHarness(t)
	h.gw.cfg.Routes[1].Calls = &off
	h.modem.dialTo = modem.CallTerminated
	notice := telegram.FormatCall(telegram.Call{Language: config.LanguageEnglish, Label: "work", Number: "+6591234567"})

	// Its calls are left ringing and do not ring Telegram; an older caller is not called back instead.
	ring := Ring{User: user, Label: "work", NoticeOnly: true,
		Call: modem.Message{Modem: modemB, Path: callPath, Sender: "+6591234567", SIMID: iccidB}}
	h.gw.remember(Ring{User: user, Call: modem.Message{Sender: "+6590000001", SIMID: iccidA}})
	h.gw.Incoming(ring)
	if h.callBack() { // This starts the call loop.
		t.Fatal("called back")
	}
	h.waitFor("the loop to be idle", func() bool { return !h.gw.busy() })
	h.gw.Incoming(ring)

	// No way of asking dials from it; each says why.
	h.message(user, "/call @work +6591234567")
	h.message(user, "/call @work")
	h.gw.Message(context.Background(), telegram.Incoming{From: user, Text: "/call", Replied: notice})
	h.gw.Message(context.Background(), telegram.Incoming{From: 42, Contact: "+6591234567"})
	h.waitFor("replies", func() bool { return len(h.tg.records()) == 5 }) // The first answers the call-back.
	if joined := strings.Join(h.tg.records(), "\n"); strings.Count(joined, "This SIM cannot make calls.") != 4 {
		t.Fatalf("replies:\n%s", joined)
	}
	h.gw.Press(context.Background(), telegram.Press{From: user, ID: "1", Data: telegram.ActionCall, Message: notice})
	h.waitFor("answer", func() bool { _, _, answers, _ := h.tg.shown(); return len(answers) == 1 })
	if _, _, answers, _ := h.tg.shown(); !strings.Contains(answers[0], "This SIM cannot make calls.") {
		t.Fatalf("answer %q", answers)
	}

	// Only a user with another SIM is told how to call.
	other, only := h.gw.help(h.gw.routesFor(user)), h.gw.help(h.gw.routesFor(42))
	if !strings.Contains(other, "/call") || strings.Contains(only, "/call") || !strings.Contains(only, "/sms") {
		t.Fatalf("help for two SIMs:\n%s\nfor this one:\n%s", other, only)
	}

	// SMS go out from it as before.
	h.gw.Message(context.Background(), telegram.Incoming{From: user, Text: "Call you later", Replied: notice})
	h.waitFor("sms", func() bool { _, _, sent := h.modem.snapshot(); return len(sent) == 1 })
	dialed, _, sent := h.modem.snapshot()
	if accepts, hangups := h.modem.counts(); accepts != 0 || hangups != 0 || len(dialed) != 0 ||
		sent[0] != string(modemB)+" +6591234567 Call you later" {
		t.Fatalf("accepts %d, hangups %d, dialed %q, sms %q", accepts, hangups, dialed, sent)
	}
	select {
	case <-h.tg.rang:
		t.Fatal("Telegram rang")
	default:
	}
}
