package telegram

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func TestClassify(t *testing.T) {
	for _, test := range []struct {
		name      string
		err       error
		code      int
		permanent bool
		retry     time.Duration
	}{
		{"flood wait", tgerr.New(420, "FLOOD_WAIT_7"), 420, false, 7 * time.Second},
		{"not a contact anymore", tgerr.New(400, "PEER_ID_INVALID"), 400, true, 0},
		{"blocked", tgerr.New(403, "USER_IS_BLOCKED"), 403, true, 0},
		{"logged out", tgerr.New(401, "AUTH_KEY_UNREGISTERED"), 401, true, 0},
		{"server trouble", tgerr.New(500, "INTERNAL"), 500, false, 0},
		{"network", errors.New("dial tcp 149.154.167.50:443: connection refused"), 0, false, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			var failure *Error
			if !errors.As(classify(test.err), &failure) {
				t.Fatalf("not an *Error: %v", classify(test.err))
			}
			if failure.Code != test.code || failure.Permanent != test.permanent || failure.RetryAfter != test.retry {
				t.Fatalf("got code %d permanent %v retry %v", failure.Code, failure.Permanent, failure.RetryAfter)
			}
			// Logs must not echo raw transport text, which can carry addresses.
			if strings.Contains(failure.Error(), "149.154") {
				t.Fatalf("error leaks transport detail: %v", failure)
			}
		})
	}
	if !errors.Is(classify(context.Canceled), context.Canceled) {
		t.Fatal("cancellation must stay detectable")
	}
	if !NotLoggedIn(classify(tgerr.New(401, "SESSION_REVOKED"))) {
		t.Fatal("a revoked session must read as not logged in")
	}
}

func TestSentMessageID(t *testing.T) {
	if id := sentMessageID(&tg.UpdateShortSentMessage{ID: 42}); id != 42 {
		t.Fatalf("short result: %d", id)
	}
	full := &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateNewMessage{}, &tg.UpdateMessageID{ID: 7}}}
	if id := sentMessageID(full); id != 7 {
		t.Fatalf("full result: %d", id)
	}
	if id := sentMessageID(&tg.UpdatesTooLong{}); id != 0 {
		t.Fatalf("unknown result: %d", id)
	}
}

// TestSendRejectsLocally checks inputs are refused before any connection is needed.
func TestSendRejectsLocally(t *testing.T) {
	account := NewAccount(Credentials{APIID: 1, APIHash: "x"}, t.TempDir()+"/session.json", nil)
	for _, test := range []struct{ chat, text string }{
		{"-100123", "hi"},
		{"007", "hi"},
		{"abc", "hi"},
		{"123", ""},
		{"123", "\xff"},
		{"123", strings.Repeat("a", MaxTextUnits+1)},
	} {
		_, err := account.Send(context.Background(), test.chat, test.text)
		var failure *Error
		if !errors.As(err, &failure) || !failure.Permanent {
			t.Fatalf("Send(%q, %d bytes) = %v, want a permanent local error", test.chat, len(test.text), err)
		}
	}
}

// TestSendWaitsForConnection: without Run, a valid send gives up with a retryable error.
func TestSendWaitsForConnection(t *testing.T) {
	account := NewAccount(Credentials{APIID: 1, APIHash: "x"}, t.TempDir()+"/session.json", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := account.Send(ctx, "123", "hi")
	var failure *Error
	if !errors.As(err, &failure) || failure.Permanent || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
}

func TestDisplayName(t *testing.T) {
	for _, test := range []struct {
		user tg.User
		want string
	}{
		{tg.User{ID: 1, FirstName: "Bob", LastName: "Stone"}, "Bob Stone"},
		{tg.User{ID: 2, Username: "gaal"}, "@gaal"},
		{tg.User{ID: 3}, "3"},
	} {
		if got := displayName(&test.user); got != test.want {
			t.Fatalf("displayName = %q, want %q", got, test.want)
		}
	}
}

func TestIncomingMessage(t *testing.T) {
	bob := &tg.PeerUser{UserID: 700000001}
	reply := &tg.MessageReplyHeader{}
	reply.SetReplyToMsgID(42)
	for _, test := range []struct {
		name    string
		message tg.MessageClass
		want    Incoming
		ok      bool
	}{
		{"private message", &tg.Message{PeerID: bob, Message: "/call +6591234567"},
			Incoming{From: 700000001, Text: "/call +6591234567"}, true},
		{"shared contact", &tg.Message{PeerID: bob, Media: &tg.MessageMediaContact{PhoneNumber: "+65 9123 4567"}},
			Incoming{From: 700000001, Contact: "+65 9123 4567"}, true},
		{"reply", &tg.Message{PeerID: bob, Message: "ok", ReplyTo: reply},
			Incoming{From: 700000001, Text: "ok", ReplyTo: 42}, true},
		{"our own message", &tg.Message{Out: true, PeerID: bob, Message: "hi"}, Incoming{}, false},
		{"group message", &tg.Message{PeerID: &tg.PeerChat{ChatID: 5}, Message: "hi"}, Incoming{}, false},
		{"service message", &tg.MessageService{PeerID: bob}, Incoming{}, false},
	} {
		got, ok := incomingMessage(test.message)
		if got != test.want || ok != test.ok {
			t.Errorf("%s: got %+v %v", test.name, got, ok)
		}
	}
}
