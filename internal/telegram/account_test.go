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
