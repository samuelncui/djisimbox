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
	"github.com/samuelncui/djisimbox/internal/gateway"
	"github.com/samuelncui/djisimbox/internal/modem"
	"github.com/samuelncui/djisimbox/internal/queue"
	"github.com/samuelncui/djisimbox/internal/telegram"
	"go.yaml.in/yaml/v3"
)

const testSIM = "8901000000000000001"

var noticeTime = time.Date(2026, 10, 22, 12, 0, 0, 0, time.FixedZone("", 8*3600))

type testInbox struct {
	queue   *queue.Queue
	deletes int
	fail    bool
}

func (i *testInbox) Run(ctx context.Context, _ func(context.Context, modem.Message) error) error {
	<-ctx.Done()
	return nil
}

func (i *testInbox) Delete(ctx context.Context, _ modem.Message) error {
	// The source can be released only after every destination has acknowledged it.
	if !i.queue.Complete(1) {
		return errors.New("delete before all acknowledgments")
	}
	i.deletes++
	if i.fail {
		return errors.New("synthetic release failure")
	}
	return nil
}

func (i *testInbox) Wake() {}

func fixture(t *testing.T, maxPending int) (*worker, *testInbox) {
	t.Helper()
	return routeFixture(t, maxPending, "测试 SIM")
}

func routeFixture(t *testing.T, maxPending int, name string) (*worker, *testInbox) {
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
	inbox := &testInbox{queue: pending}
	return &worker{config: cfg, queue: pending, inbox: inbox, wake: make(chan struct{}, 1),
		log: slog.New(slog.NewJSONHandler(io.Discard, nil))}, inbox
}

func TestSourceStaysUntilAllAcknowledgmentsAndReleaseCanRetry(t *testing.T) {
	// Receiving a complete SMS queues it in RAM without touching its modem original.
	w, inbox := fixture(t, 10)
	message := modem.Message{SourceKey: "source-1", SIMID: testSIM, Sender: "+1234", Text: "中文 😀"}
	if err := w.accept(context.Background(), message); err != nil {
		t.Fatal(err)
	}
	if err := w.accept(context.Background(), message); err != nil {
		t.Fatal(err)
	}
	stats := w.queue.Stats()
	if inbox.deletes != 0 || stats.Messages != 1 || stats.Pending != 1 {
		t.Fatalf("premature release or duplicate intake: deletes=%d, stats=%+v", inbox.deletes, stats)
	}
	ready := w.queue.Due(time.Now(), 1, nil)
	if len(ready) != 1 {
		t.Fatal("delivery missing")
	}
	if ready[0].Text != "+1234 → 测试 SIM\n\n中文 😀" {
		t.Fatal("Unicode delivery changed")
	}

	// A successful Telegram acknowledgment still retains the queue until source deletion succeeds.
	if err := w.queue.Delivered(ready[0].ID); err != nil {
		t.Fatal(err)
	}
	inbox.fail = true
	if err := w.accept(context.Background(), message); err == nil {
		t.Fatal("source release failure not reported")
	}
	if !w.queue.Complete(1) || w.queue.Stats().Messages != 1 {
		t.Fatal("failed deletion discarded completed source state")
	}
	inbox.fail = false
	if err := w.accept(context.Background(), message); err != nil {
		t.Fatal(err)
	}
	stats = w.queue.Stats()
	if inbox.deletes != 2 || stats.Messages != 0 || stats.Forwarded != 1 || stats.Bytes != 0 {
		t.Fatalf("source cleanup failed: deletes=%d stats=%+v", inbox.deletes, stats)
	}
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
			message := modem.Message{SourceKey: "source", SIMID: testSIM, OwnNumber: tc.ownNumber, Sender: "+1234",
				Text: "hello"}
			if err := w.accept(context.Background(), message); err != nil {
				t.Fatal(err)
			}
			ready := w.queue.Due(time.Now(), 1, nil)
			if len(ready) != 1 || ready[0].Text != tc.want {
				t.Fatalf("unexpected notification: %+v", ready)
			}
		})
	}
}

func TestMMSNotificationUsesSMSLifecycle(t *testing.T) {
	// An MMS notice is formatted from its metadata and released from the modem only after delivery.
	w, inbox := fixture(t, 10)
	message := modem.Message{Kind: modem.MMS, SourceKey: "mms-1", SIMID: testSIM, Sender: "10690000000",
		Timestamp: noticeTime, MMS: modem.MMSNotice{Size: 675840, Expiry: "2026-01-10T12:00:00+08:00"}}
	if err := w.accept(context.Background(), message); err != nil {
		t.Fatal(err)
	}
	ready := w.queue.Due(time.Now(), 1, nil)
	want := "彩信 10690000000 → 测试 SIM\n\n" +
		"大小: 660 KB\n有效期至: 2026-01-10T12:00:00+08:00\n彩信的内容没有下载。下载要用这张卡的蜂窝数据，但是程序不使用蜂窝数据。如果你需要内容，请让对方用别的方式发送。"
	if len(ready) != 1 || ready[0].Text != want || inbox.deletes != 0 {
		t.Fatalf("unexpected MMS notification: %+v deletes=%d", ready, inbox.deletes)
	}

	// Delivery acknowledgment lets the next intake release the modem copy.
	if err := w.queue.Delivered(ready[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := w.accept(context.Background(), message); err != nil {
		t.Fatal(err)
	}
	if inbox.deletes != 1 || w.queue.Stats().Messages != 0 {
		t.Fatalf("MMS source not released: deletes=%d stats=%+v", inbox.deletes, w.queue.Stats())
	}
}

func TestIncompleteSMSIsReportedToTheRecipients(t *testing.T) {
	w, _ := fixture(t, 10)
	if err := w.accept(context.Background(), modem.Message{Kind: modem.IncompleteSMS, SourceKey: "sms/incomplete",
		SIMID: testSIM, Sender: "10086", Timestamp: noticeTime}); err != nil {
		t.Fatal(err)
	}
	ready := w.queue.Due(time.Now(), 1, nil)
	if len(ready) != 1 || ready[0].Text != telegram.FormatIncomplete(telegram.Message{Label: "测试 SIM", Sender: "10086"}, false) {
		t.Fatalf("notice %+v", ready)
	}
}

func TestUnknownSIMAndCapacityPreserveModemCopies(t *testing.T) {
	// Unknown identities have no fallback recipient and retain the original on the modem.
	w, inbox := fixture(t, 1)
	if err := w.accept(context.Background(), modem.Message{SourceKey: "unknown", Text: "private"}); err != nil {
		t.Fatal(err)
	}
	stats := w.queue.Stats()
	if inbox.deletes != 0 || stats.Quarantined != 1 || stats.Pending != 0 {
		t.Fatalf("unsafe unknown-SIM handling: %+v", stats)
	}

	// A full queue must fail before the known SIM's source copy can be released.
	err := w.accept(context.Background(), modem.Message{SourceKey: "known", SIMID: testSIM, Text: "retained"})
	if !errors.Is(err, queue.ErrCapacity) || inbox.deletes != 0 {
		t.Fatal("capacity failure released a modem copy")
	}
}

func TestRestartRebuildsFromRetainedOriginal(t *testing.T) {
	// A full old queue still owns its modem copy and has not deleted anything.
	w, original := fixture(t, 1)
	message := modem.Message{SourceKey: "old-owner/source", SIMID: testSIM, Text: "retained across restart"}
	if err := w.accept(context.Background(), message); err != nil {
		t.Fatal(err)
	}
	if original.deletes != 0 || w.queue.Stats().Messages != 1 {
		t.Fatal("original was released before delivery")
	}

	// Restart discards old RAM entries and accepts the same retained SMS under its new owner.
	restarted, source := fixture(t, 1)
	message.SourceKey = "new-owner/source"
	if err := restarted.accept(context.Background(), message); err != nil {
		t.Fatal(err)
	}
	if source.deletes != 0 || restarted.queue.Stats().Pending != 1 {
		t.Fatal("replacement queue could not resume from modem storage")
	}
}

func TestIncomingCallUsesSIMRouteAndAcknowledgmentLifecycle(t *testing.T) {
	// Call notices share the SIM's explicit recipients while using their own plain-text format.
	w, inbox := fixture(t, 10)
	message := modem.Message{Kind: modem.IncomingCall, SourceKey: "call-1", SIMID: testSIM,
		Sender: "+1234", Timestamp: noticeTime}
	if err := w.accept(context.Background(), message); err != nil {
		t.Fatal(err)
	}
	ready := w.queue.Due(time.Now(), 10, nil)
	want := "来电 +1234 → 测试 SIM"
	if len(ready) != 1 || ready[0].ChatID != "123" || ready[0].Text != want {
		t.Fatalf("call notice was misrouted or formatted incorrectly: %+v", ready)
	}
	if inbox.deletes != 0 {
		t.Fatal("call notice released before delivery")
	}

	// The inbox owns acknowledgment semantics; the queue frees capacity only after it succeeds.
	if err := w.queue.Delivered(ready[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := w.accept(context.Background(), message); err != nil {
		t.Fatal(err)
	}
	if stats := w.queue.Stats(); stats.Messages != 0 || stats.Forwarded != 1 || stats.Bytes != 0 || inbox.deletes != 1 {
		t.Fatalf("acknowledged call notice retained capacity: %+v", stats)
	}

	// An unknown SIM cannot fall back to another recipient, even for incoming calls.
	message.SIMID, message.SourceKey = "", "unknown-call"
	if err := w.accept(context.Background(), message); err != nil {
		t.Fatal(err)
	}
	if stats := w.queue.Stats(); stats.Quarantined != 1 || stats.Pending != 0 || inbox.deletes != 1 {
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

type recordingCalls struct{ rings []gateway.Ring }

func (c *recordingCalls) Incoming(r gateway.Ring)   { c.rings = append(c.rings, r) }
func (c *recordingCalls) Run(context.Context) error { return nil }

func TestIncomingCallGoesToTheGatewayOnce(t *testing.T) {
	w, _ := fixture(t, 10)
	calls := &recordingCalls{}
	w.calls = calls
	message := modem.Message{Kind: modem.IncomingCall, SourceKey: "call-1", SIMID: testSIM,
		Sender: "+1234", Timestamp: noticeTime}
	for range 2 {
		if err := w.accept(context.Background(), message); err != nil {
			t.Fatal(err)
		}
	}
	if len(calls.rings) != 1 {
		t.Fatalf("rings = %+v", calls.rings)
	}
	ring := calls.rings[0]
	if ring.User != 123 || ring.Label != "测试 SIM" || ring.Call.Sender != "+1234" {
		t.Fatalf("ring = %+v", ring)
	}

	// SMS never ring.
	sms := modem.Message{Kind: modem.SMS, SourceKey: "sms-1", SIMID: testSIM, Sender: "+1", Text: "hi"}
	if err := w.accept(context.Background(), sms); err != nil {
		t.Fatal(err)
	}
	if len(calls.rings) != 1 {
		t.Fatal("an SMS rang")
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
		calls, sender := &recordingCalls{}, make(keyboardSender, 1)
		w.calls, w.sender = calls, sender
		on := !off
		w.config.Routes[0].Calls = &on
		if err := w.accept(context.Background(), modem.Message{Kind: modem.IncomingCall, SourceKey: "call-1", SIMID: testSIM,
			Sender: "+6591234567", Timestamp: noticeTime}); err != nil {
			t.Fatal(err)
		}
		if len(calls.rings) != 1 || calls.rings[0].NoticeOnly != off {
			t.Fatalf("calls off %t: rings = %+v", off, calls.rings)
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
			if first != (notice{test.want, 1}) || second != (notice{more, 0}) {
				t.Fatalf("sent %+v, then %+v", first, second)
			}
		})
	}
}

func TestNotificationTimeReachesTheQueue(t *testing.T) {
	w, _ := fixture(t, 10)
	if err := w.accept(context.Background(), modem.Message{SourceKey: "source", SIMID: testSIM, Sender: "+1234",
		Timestamp: noticeTime, Text: strings.Repeat("a", 5000)}); err != nil {
		t.Fatal(err)
	}
	if ready := w.queue.Due(time.Now(), 1, nil); len(ready) != 1 || !ready[0].Timestamp.Equal(noticeTime) || ready[0].Part != 0 {
		t.Fatalf("delivery %+v", ready)
	}
}
