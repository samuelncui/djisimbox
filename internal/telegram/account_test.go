package telegram

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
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
		{"key used twice", tgerr.New(406, "AUTH_KEY_DUPLICATED"), 406, true, 0},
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
	for _, err := range []error{tgerr.New(401, "AUTH_KEY_UNREGISTERED"), tgerr.New(406, "AUTH_KEY_DUPLICATED")} {
		if ReasonOf(classify(err)) != ReasonLoggedOut || !NotLoggedIn(classify(err)) {
			t.Fatalf("%v must read as logged out", err)
		}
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

// testAccount returns an account whose connections and waits the test drives.
func testAccount(logs io.Writer, connect func(context.Context, func(connection)) error) *Account {
	a := NewAccount(Credentials{}, "", slog.New(slog.NewTextHandler(logs, nil)))
	a.connect, a.connectWait = connect, 10*time.Millisecond
	return a
}

func TestAccountReconnects(t *testing.T) {
	// Fail nine times, become ready and drop, then fail twice more.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	attempt := 0
	var logs strings.Builder
	a := testAccount(&logs, func(_ context.Context, ready func(connection)) error {
		attempt++
		switch {
		case attempt == 10:
			ready(connection{})
		case attempt == 13:
			cancel()
		}
		return errors.New("connection lost")
	})
	var waits []time.Duration
	a.after = func(wait time.Duration) <-chan time.Time {
		waits = append(waits, wait)
		done := make(chan time.Time, 1)
		done <- time.Time{}
		return done
	}
	if err := a.Run(ctx); err != nil {
		t.Fatalf("Run = %v after ctx ended", err)
	}

	// The wait doubles from 5 s up to 15 minutes and starts over after a ready connection.
	s := time.Second
	want := []time.Duration{5 * s, 10 * s, 20 * s, 40 * s, 80 * s, 160 * s, 320 * s, 640 * s, 900 * s,
		5 * s, 10 * s, 20 * s}
	if !slices.Equal(waits, want) {
		t.Fatalf("waits = %v, want %v", waits, want)
	}

	// Each change of state is one line: lost, connected, lost again.
	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	if len(lines) != 3 || !strings.Contains(lines[0], "level=WARN") || !strings.Contains(lines[1], "level=INFO") ||
		!strings.Contains(lines[2], "level=WARN") {
		t.Fatalf("logs:\n%s", logs.String())
	}
}

func TestAccountRefused(t *testing.T) {
	// A refused login ends Run at once.
	a := testAccount(io.Discard, func(context.Context, func(connection)) error {
		return classify(tgerr.New(406, "AUTH_KEY_DUPLICATED"))
	})
	a.after = func(time.Duration) <-chan time.Time {
		t.Error("a refused account was retried")
		done := make(chan time.Time, 1)
		done <- time.Time{}
		return done
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := a.Run(ctx); ReasonOf(err) != ReasonLoggedOut {
		t.Fatalf("Run = %v", err)
	}

	// Later calls fail with the same reason.
	a.connectWait = time.Minute
	if _, err := a.Call(ctx, 700000001); ReasonOf(err) != ReasonLoggedOut {
		t.Fatalf("Call = %v", err)
	}
}

func TestAccountCallWaitsForAConnection(t *testing.T) {
	// The first connection becomes ready and drops; the next one stays.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	dropped, again := make(chan time.Time), make(chan struct{})
	attempt := 0
	a := testAccount(io.Discard, func(ctx context.Context, ready func(connection)) error {
		attempt++
		if attempt == 1 {
			ready(connection{})
			return errors.New("connection lost")
		}
		<-again
		ready(connection{})
		<-ctx.Done()
		return nil
	})
	waiting := make(chan struct{})
	a.after = func(time.Duration) <-chan time.Time {
		close(waiting)
		return dropped
	}
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	select {
	case <-waiting:
	case err := <-done:
		t.Fatalf("Run ended instead of connecting again: %v", err)
	}

	// Between connections a call does not use the ended one.
	if _, err := a.Call(ctx, 700000001); ReasonOf(err) != ReasonOffline {
		t.Fatalf("Call while disconnected = %v", err)
	}

	// A waiting call gets the next connection.
	a.connectWait = time.Minute
	got := make(chan error, 1)
	go func() {
		_, err := a.session(ctx)
		got <- err
	}()
	dropped <- time.Time{}
	close(again)
	if err := <-got; err != nil {
		t.Fatalf("session = %v", err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run = %v", err)
	}
}

func TestSignInForgetsADestroyedKey(t *testing.T) {
	// Telegram destroys a key used from two places: signing in again must start without it. Other
	// failures keep the saved session.
	for _, test := range []struct {
		name    string
		err     error
		forgets int
	}{
		{"destroyed key", classify(tgerr.New(406, "AUTH_KEY_DUPLICATED")), 1},
		{"logged out", classify(tgerr.New(401, "SESSION_REVOKED")), 0},
		{"network", classify(errors.New("dial failed")), 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			logins, forgets := 0, 0
			_, err := signIn(func() (string, error) {
				logins++
				if logins == 1 {
					return "", test.err
				}
				return "Bob", nil
			}, func() error { forgets++; return nil })
			if forgets != test.forgets || logins != 1+test.forgets || (err == nil) != (test.forgets == 1) {
				t.Fatalf("forgets=%d logins=%d err=%v", forgets, logins, err)
			}
		})
	}
}
