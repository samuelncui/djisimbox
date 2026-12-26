package telegram

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/transport"

	"github.com/samuelncui/djisimbox/internal/tgcalls"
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
		{tg.User{ID: 2, Username: "example_user"}, "@example_user"},
		{tg.User{ID: 3}, "3"},
	} {
		if got := displayName(&test.user); got != test.want {
			t.Fatalf("displayName = %q, want %q", got, test.want)
		}
	}
}

// testAccount returns an account whose connections and waits the test drives.
func testAccount(logs io.Writer, connect func(context.Context, func(connection), func()) error) *Account {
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
	a := testAccount(&logs, func(_ context.Context, ready func(connection), _ func()) error {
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

	// The wait doubles from 5 s up to a minute and starts over after a ready connection.
	s := time.Second
	want := []time.Duration{5 * s, 10 * s, 20 * s, 40 * s, 60 * s, 60 * s, 60 * s, 60 * s, 60 * s,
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
	a := testAccount(io.Discard, func(context.Context, func(connection), func()) error {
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
	a := testAccount(io.Discard, func(ctx context.Context, ready func(connection), _ func()) error {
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

// unreachable is a network that never connects.
type unreachable struct{ dcs.Resolver }

func (unreachable) Primary(context.Context, int, dcs.List) (transport.Conn, error) {
	return nil, errors.New("network is unreachable")
}

func TestAccountNoticesALostNetwork(t *testing.T) {
	// The real client keeps trying by itself and never returns, so its state has to be watched.
	var logs syncBuilder
	a := NewAccount(Credentials{APIID: 123456, APIHash: "0"}, filepath.Join(t.TempDir(), "session.json"),
		slog.New(slog.NewTextHandler(&logs, nil)))
	a.resolver, a.connectWait = unreachable{}, 10*time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	for !strings.Contains(logs.String(), "not connected") {
		select {
		case <-ctx.Done():
			t.Fatal("the lost network was not logged")
		case <-time.After(5 * time.Millisecond):
		}
	}
	if _, err := a.Call(ctx, 700000001); ReasonOf(err) != ReasonOffline {
		t.Fatalf("Call without a network = %v", err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run = %v", err)
	}
}

func TestAccountSurvivesAShortLoss(t *testing.T) {
	// The client loses the network and finds it again; the call in progress keeps its connection.
	a := testAccount(io.Discard, nil)
	calls := tgcalls.NewClient(nil, tgcalls.Options{})
	a.up(connection{calls: calls})
	a.down(nil)
	if a.live != nil || a.last == nil || a.last.calls != calls {
		t.Fatalf("live %v, last %v", a.live, a.last)
	}
	if _, err := a.session(context.Background()); ReasonOf(err) != ReasonOffline {
		t.Fatalf("session while down = %v", err)
	}
	a.up(connection{calls: calls})
	if live, err := a.session(context.Background()); err != nil || live.calls != calls {
		t.Fatalf("session after the loss = %v, %v", live, err)
	}
}

func TestUnreadableSessionReadsAsNone(t *testing.T) {
	// A write cut short by a power failure leaves half a document.
	path := filepath.Join(t.TempDir(), "session.json")
	storage := &sessionStorage{session.FileStorage{Path: path}}
	for content, want := range map[string]error{`{"Version":1,"Da`: session.ErrNotFound, `{"Version":1}`: nil} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := storage.LoadSession(context.Background()); !errors.Is(err, want) {
			t.Errorf("%q: error = %v, want %v", content, err, want)
		}
	}
}

func TestSessionIsReplacedInOneStep(t *testing.T) {
	// A second name for the first file shows that the next session did not go into it.
	dir := t.TempDir()
	path, first := filepath.Join(dir, "session.json"), filepath.Join(dir, "first")
	storage := &sessionStorage{session.FileStorage{Path: path}}
	if err := storage.StoreSession(context.Background(), []byte(`{"Version":1}`)); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(path, first); err != nil {
		t.Fatal(err)
	}
	if err := storage.StoreSession(context.Background(), []byte(`{"Version":2}`)); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{path: `{"Version":2}`, first: `{"Version":1}`} {
		if got, err := os.ReadFile(name); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want %q", filepath.Base(name), got, err, want)
		}
	}
}

func TestCallError(t *testing.T) {
	declined := &tgcalls.DiscardedError{Reason: tgcalls.DiscardBusy, Known: true}
	if !errors.Is(CallError(declined), declined) {
		t.Error("the callee's answer was lost")
	}
	for _, test := range []struct {
		err  error
		want Reason
	}{
		{tgcalls.ErrEnded, ReasonOffline},
		{fmt.Errorf("%w: %w", tgcalls.ErrNotPlaced, context.DeadlineExceeded), ReasonOffline},
		{fmt.Errorf("%w: %w", tgcalls.ErrNotPlaced, tgerr.New(403, "USER_PRIVACY_RESTRICTED")), ReasonPrivacy},
		{tgerr.New(400, "CALL_ALREADY_DECLINED"), ReasonWithdrawn},
		{tgerr.New(403, "USER_PRIVACY_RESTRICTED"), ReasonPrivacy},
		{errors.New("other"), ReasonOther},
	} {
		if got := ReasonOf(CallError(test.err)); got != test.want {
			t.Errorf("%v: reason %d, want %d", test.err, got, test.want)
		}
	}
}

// syncBuilder is a strings.Builder the client's goroutines can log to.
type syncBuilder struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuilder) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuilder) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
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
