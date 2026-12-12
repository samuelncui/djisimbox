package app

import (
	"context"
	"testing"
	"time"

	"github.com/samuelncui/djisimbox/internal/queue"
	"github.com/samuelncui/djisimbox/internal/telegram"
)

type observedSender struct {
	calls chan string
	err   error
}

func (s observedSender) Send(_ context.Context, chat, _ string, _ telegram.Keyboard) (int64, error) {
	s.calls <- chat
	return 123, s.err
}

// TestFloodWaitPausesTheWholeAccount: Telegram limits a bot as a whole, so after
// FLOOD_WAIT no other chat may be tried until the wait ends.
func TestFloodWaitPausesTheWholeAccount(t *testing.T) {
	w, _ := fixture(t, 10)
	limited := observedSender{calls: make(chan string, 3),
		err: &telegram.Error{Code: 420, RetryAfter: time.Hour}}
	w.sender = limited
	recipients := []queue.Recipient{{ChatID: "1"}, {ChatID: "2"}, {ChatID: "3"}}
	if _, _, err := w.queue.Accept(queue.Message{SourceKey: "many-chats"}, recipients, []string{"text"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.deliver(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("delivery loop stopped: %v", err)
		}
	})

	select {
	case <-limited.calls:
	case <-time.After(2 * time.Second):
		t.Fatal("no delivery was attempted")
	}
	select {
	case chat := <-limited.calls:
		t.Fatalf("sent to chat %s during an account-wide flood wait", chat)
	case <-time.After(500 * time.Millisecond):
	}
	if stats := w.queue.Stats(); stats.Pending != 3 || stats.Failed != 0 {
		t.Fatalf("flood wait must keep every delivery pending: %+v", stats)
	}
}
