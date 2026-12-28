package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/djisimbox/internal/config"
	"github.com/samuelncui/djisimbox/internal/queue"
	"github.com/samuelncui/djisimbox/internal/simbox"
	"github.com/samuelncui/djisimbox/internal/telegram"
	"go.yaml.in/yaml/v3"
)

const testSIM = "8901000000000000001"

var noticeTime = time.Date(2026, 10, 22, 12, 0, 0, 0, time.FixedZone("", 8*3600))

// testBox keeps the IDs of the notices that it may forget.
type testBox struct {
	simbox.Box
	released []string
}

func (b *testBox) Release(id string) { b.released = append(b.released, id) }

func fixture(t *testing.T, maxPending int) (*worker, *testBox) {
	t.Helper()
	return routeFixture(t, maxPending, "测试 SIM")
}

func routeFixture(t *testing.T, maxPending int, name string) (*worker, *testBox) {
	t.Helper()
	// Create private, synthetic configuration through the same parser as production.
	dir := t.TempDir()
	secrets := filepath.Join(dir, "secrets.yaml")
	if err := os.WriteFile(secrets, []byte(`{"telegram":{"bot_token":"123456789:synthetic_test_token_0123456789","api_id":123456,"api_hash":"abababababababababababababababab"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	contents, err := yaml.Marshal(config.Config{Version: config.Version, RuntimeDir: dir,
		SecretsFile: secrets, SessionFile: filepath.Join(dir, "session.json"), MaxPending: maxPending, MaxBytes: 16777216,
		Routes: []config.Route{{ICCID: testSIM, Name: name, Recipients: []string{"123"}}}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, contents, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}

	// The queue has no files or persistent state; only synthetic static configuration uses test files.
	pending, err := queue.New(cfg.MaxPending, cfg.MaxBytes)
	if err != nil {
		t.Fatal(err)
	}
	box := &testBox{}
	return &worker{config: cfg, queue: pending, box: box, wake: make(chan struct{}, 1),
		log: slog.New(slog.NewJSONHandler(io.Discard, nil))}, box
}

func TestTheOriginalStaysUntilAllRecipientsHaveIt(t *testing.T) {
	// The same notice can be offered twice, and is queued once.
	w, box := fixture(t, 10)
	w.config.Routes[0].Recipients = []string{"123", "456"}
	message := simbox.Notice{Kind: simbox.KindSMS, ID: "source-1", ICCID: testSIM, Sender: "+1234", Text: "中文 😀"}
	for range 2 {
		if err := w.Notice(context.Background(), message); err != nil {
			t.Fatal(err)
		}
	}
	if stats := w.queue.Stats(); stats.Messages != 1 || stats.Pending != 2 {
		t.Fatalf("stats %+v", stats)
	}

	// One recipient cannot be reached at first.
	sender := make(keyboardSender, 4)
	flaky := &flakySender{keyboardSender: sender, fail: map[string]bool{"456": true}}
	w.sender = flaky
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.deliver(ctx) }()
	<-sender
	time.Sleep(50 * time.Millisecond)
	cancel()
	if err := <-done; err != nil || len(box.released) != 0 {
		t.Fatalf("error %v, released %q", err, box.released)
	}

	// Once both have it, the box may forget it, and nothing is left here.
	flaky.fail = nil
	ctx, cancel = context.WithCancel(context.Background())
	for _, delivery := range w.queue.Due(time.Now().Add(time.Hour), 1, nil) {
		if err := w.queue.Retry(delivery.ID, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	go func() { done <- w.deliver(ctx) }()
	<-sender
	time.Sleep(50 * time.Millisecond)
	cancel()
	if err := <-done; err != nil || len(box.released) != 1 || box.released[0] != "source-1" {
		t.Fatalf("error %v, released %q", err, box.released)
	}
	if stats := w.queue.Stats(); stats.Messages != 0 || stats.Forwarded != 1 || stats.Bytes != 0 {
		t.Fatalf("stats %+v", stats)
	}
}

// flakySender fails for some chats.
type flakySender struct {
	keyboardSender
	fail map[string]bool
}

func (s *flakySender) Send(ctx context.Context, chat, text string, keyboard telegram.Keyboard) (int64, error) {
	if s.fail[chat] {
		return 0, &telegram.Error{Code: 500}
	}
	return s.keyboardSender.Send(ctx, chat, text, keyboard)
}

func TestUnnamedRouteLabelsWithOwnNumberOrICCIDSuffix(t *testing.T) {
	// An unnamed route shows the SIM's own number, and only the ICCID suffix when the number is unknown.
	cases := []struct {
		name, ownNumber, want string
	}{
		{"own number", "+8613800000001", "+1234 → +8613800000001\n\nhello"},
		{"unknown number", "", "+1234 → ICCID 尾号 0001\n\nhello"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := routeFixture(t, 10, "")
			message := simbox.Notice{Kind: simbox.KindSMS, ID: "source", ICCID: testSIM, OwnNumber: tc.ownNumber, Sender: "+1234",
				Text: "hello"}
			if err := w.Notice(context.Background(), message); err != nil {
				t.Fatal(err)
			}
			ready := w.queue.Due(time.Now(), 1, nil)
			if len(ready) != 1 || ready[0].Text != tc.want {
				t.Fatalf("unexpected notification: %+v", ready)
			}
		})
	}
}

func TestMMSNoticeIsMadeOfItsMetadata(t *testing.T) {
	w, _ := fixture(t, 10)
	message := simbox.Notice{Kind: simbox.KindMMS, ID: "mms-1", ICCID: testSIM, Sender: "10690000000",
		Time: noticeTime, MMS: simbox.MMS{Size: 675840, Expiry: "2026-01-10T12:00:00+08:00"}}
	if err := w.Notice(context.Background(), message); err != nil {
		t.Fatal(err)
	}
	ready := w.queue.Due(time.Now(), 1, nil)
	want := "彩信 10690000000 → 测试 SIM\n\n" +
		"大小: 660 KB\n有效期至: 2026-01-10T12:00:00+08:00\n彩信的内容没有下载。下载要用这张卡的蜂窝数据，但是程序不使用蜂窝数据。如果你需要内容，请让对方用别的方式发送。"
	if len(ready) != 1 || ready[0].Text != want {
		t.Fatalf("unexpected MMS notification: %+v", ready)
	}
}

func TestIncompleteSMSIsReportedToTheRecipients(t *testing.T) {
	w, _ := fixture(t, 10)
	if err := w.Notice(context.Background(), simbox.Notice{Kind: simbox.KindIncomplete, ID: "sms/incomplete",
		ICCID: testSIM, Sender: "10086", Time: noticeTime}); err != nil {
		t.Fatal(err)
	}
	ready := w.queue.Due(time.Now(), 1, nil)
	if len(ready) != 1 || ready[0].Text != telegram.FormatIncomplete(telegram.Message{Label: "测试 SIM", Sender: "10086"}, false) {
		t.Fatalf("notice %+v", ready)
	}
}

func TestUnknownSIMAndCapacityPreserveModemCopies(t *testing.T) {
	// Unknown identities have no fallback recipient and retain the original on the modem.
	w, box := fixture(t, 1)
	if err := w.Notice(context.Background(), simbox.Notice{Kind: simbox.KindSMS, ID: "unknown", Text: "private"}); err != nil {
		t.Fatal(err)
	}
	stats := w.queue.Stats()
	if len(box.released) != 0 || stats.Quarantined != 1 || stats.Pending != 0 {
		t.Fatalf("unsafe unknown-SIM handling: %+v", stats)
	}

	// A full queue must fail before the known SIM's source copy can be released.
	err := w.Notice(context.Background(), simbox.Notice{Kind: simbox.KindSMS, ID: "known", ICCID: testSIM, Text: "retained"})
	if !errors.Is(err, queue.ErrCapacity) || len(box.released) != 0 {
		t.Fatal("capacity failure released a modem copy")
	}
}

func TestCallNoticesGoToTheRecipientsOfTheSIM(t *testing.T) {
	w, _ := fixture(t, 10)
	message := simbox.Notice{Kind: simbox.KindCall, ID: "call-1", ICCID: testSIM, Sender: "+1234", Time: noticeTime}
	if err := w.Notice(context.Background(), message); err != nil {
		t.Fatal(err)
	}
	ready := w.queue.Due(time.Now(), 10, nil)
	if len(ready) != 1 || ready[0].ChatID != "123" || ready[0].Text != "来电 +1234 → 测试 SIM" {
		t.Fatalf("call notice was misrouted or formatted incorrectly: %+v", ready)
	}

	// An unknown SIM cannot fall back to another recipient, even for incoming calls.
	message.ICCID, message.ID = "", "unknown-call"
	if err := w.Notice(context.Background(), message); err != nil {
		t.Fatal(err)
	}
	if stats := w.queue.Stats(); stats.Quarantined != 1 || stats.Pending != 1 {
		t.Fatalf("unknown call leaked to a recipient: %+v", stats)
	}
}

func TestFailureForOneRecipientDoesNotBlockOthers(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"temporary", &telegram.Error{Code: 500}},
		{"permanent", &telegram.Error{Code: 403, Permanent: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Queue independent recipients and inject only the Telegram boundary.
			w, _ := fixture(t, 10)
			w.sender = chatSender{"123": tc.err}
			_, _, err := w.queue.Accept(queue.Message{SourceKey: "one"},
				[]queue.Recipient{{ChatID: "123"}, {ChatID: "456"}}, []string{"text"})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- w.deliver(ctx) }()
			t.Cleanup(func() { cancel(); <-done })

			// Acknowledged progress for another recipient continues while the original stays on the modem.
			deadline := time.Now().Add(3 * time.Second)
			for {
				stats := w.queue.Stats()
				if stats.Delivered == 1 {
					if tc.name == "temporary" && stats.Pending != 1 {
						t.Fatalf("temporary failure discarded: %+v", stats)
					}
					if tc.name == "permanent" && stats.Failed != 1 {
						t.Fatalf("permanent failure not retained: %+v", stats)
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("other recipient's delivery blocked")
				}
				time.Sleep(5 * time.Millisecond)
			}
			ready := w.queue.Due(time.Now().Add(time.Second), 10, nil)
			if len(ready) != 0 {
				t.Fatal("failed or rate-limited delivery became ready too early")
			}
		})
	}
}

// chatSender fails sends to the listed chats and accepts the rest.
type chatSender map[string]error

func (s chatSender) Send(_ context.Context, chat, _ string, _ telegram.Keyboard) (int64, error) {
	if err := s[chat]; err != nil {
		return 0, err
	}
	return 1, nil
}

// recordingGateway keeps what it is told.
type recordingGateway struct {
	states  []simbox.State
	reports []simbox.Report
}

func (g *recordingGateway) State(s simbox.State)      { g.states = append(g.states, s) }
func (g *recordingGateway) Report(r simbox.Report)    { g.reports = append(g.reports, r) }
func (g *recordingGateway) Run(context.Context) error { return nil }

func TestStatesAndReportsGoToTheGateway(t *testing.T) {
	// A report is for whoever sent the SMS, so nobody gets a notice, and the box can forget it at once.
	w, box := fixture(t, 10)
	calls := &recordingGateway{}
	w.gateway = calls
	w.State(simbox.State{Problem: simbox.ProblemLink})
	report := simbox.Report{SMS: "sms-1", Outcome: simbox.Delivered, After: time.Second}
	if err := w.Notice(context.Background(), simbox.Notice{Kind: simbox.KindReport, ID: "report-1", ICCID: testSIM, Report: report}); err != nil {
		t.Fatal(err)
	}
	if len(calls.states) != 1 || len(calls.reports) != 1 || calls.reports[0] != report || len(box.released) != 1 || w.queue.Stats().Messages != 0 {
		t.Fatalf("told %+v, released %q, queued %+v", calls, box.released, w.queue.Stats())
	}
}

// keyboardSender keeps the buttons of each message.
type keyboardSender chan telegram.Keyboard

func (s keyboardSender) Send(_ context.Context, _, _ string, keyboard telegram.Keyboard) (int64, error) {
	s <- keyboard
	return 1, nil
}

func TestSIMKeptOutOfPhoneCallsGetsOnlyTheNotice(t *testing.T) {
	for _, off := range []bool{false, true} {
		w, _ := fixture(t, 10)
		sender := make(keyboardSender, 1)
		w.sender = sender
		on := !off
		w.config.Routes[0].Calls = &on
		if err := w.Notice(context.Background(), simbox.Notice{Kind: simbox.KindCall, ID: "call-1", ICCID: testSIM,
			Sender: "+6591234567", Time: noticeTime}); err != nil {
			t.Fatal(err)
		}

		// The notice offers to call back only when the SIM can, and always to reply by SMS.
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- w.deliver(ctx) }()
		keyboard := <-sender
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		row := keyboard[0]
		if off && (len(row) != 1 || row[0].Data != telegram.ActionSMS) || !off && (len(row) != 2 || row[0].Data != telegram.ActionCall) {
			t.Fatalf("calls off %t: buttons %+v", off, row)
		}
	}
}

// noticeSender keeps the text of each message and how many buttons it has.
type noticeSender chan notice

type notice struct {
	text    string
	buttons int
}

func (s noticeSender) Send(_ context.Context, _, text string, keyboard telegram.Keyboard) (int64, error) {
	sent := notice{text: text}
	for _, row := range keyboard {
		sent.buttons += len(row)
	}
	s <- sent
	return 1, nil
}

func TestOnlyTheFirstPartActsAsANotice(t *testing.T) {
	const header, more = "+1234 → 测试 SIM\n", "+6599999999 → 测试 SIM\nmore"
	for _, test := range []struct {
		name string
		at   time.Time
		want string
	}{
		{"just received", time.Now(), header + "\nbody"},
		{"late", noticeTime, header + "时间: 2026-10-22 12:00 +08:00\n\nbody"},
	} {
		t.Run(test.name, func(t *testing.T) {
			// The rest of a long SMS may look like a notice of its own.
			w, _ := fixture(t, 10)
			sender := make(noticeSender, 2)
			w.sender = sender
			if _, _, err := w.queue.Accept(queue.Message{SourceKey: "source", SIMID: testSIM, Timestamp: test.at},
				[]queue.Recipient{{ChatID: "123"}}, []string{header + "\nbody", more}); err != nil {
				t.Fatal(err)
			}

			// Both parts are sent, the second as it is and without buttons.
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- w.deliver(ctx) }()
			first, second := <-sender, <-sender
			cancel()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if first != (notice{test.want, 2}) || second != (notice{more, 0}) {
				t.Fatalf("sent %+v, then %+v", first, second)
			}
		})
	}
}

func TestNotificationTimeReachesTheQueue(t *testing.T) {
	w, _ := fixture(t, 10)
	if err := w.Notice(context.Background(), simbox.Notice{Kind: simbox.KindSMS, ID: "source", ICCID: testSIM, Sender: "+1234",
		Time: noticeTime, Text: strings.Repeat("a", 5000)}); err != nil {
		t.Fatal(err)
	}
	if ready := w.queue.Due(time.Now(), 1, nil); len(ready) != 1 || !ready[0].Timestamp.Equal(noticeTime) || ready[0].Part != 0 {
		t.Fatalf("delivery %+v", ready)
	}
}
