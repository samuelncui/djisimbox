// Package telegram talks to Telegram: a bot carries notifications, commands and
// buttons (Bot API), and an optional user account places phone calls (MTProto).
package telegram

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	gotd "github.com/gotd/td/telegram"

	"github.com/gotd/log/logslog"
	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/samuelncui/djisimbox/internal/tgcalls"
)

const (
	requestTimeout = 30 * time.Second
	// connectTimeout bounds how long a send waits for the connection before it is retried later.
	connectTimeout = 30 * time.Second
	// reconnectFirst and reconnectMax bound the wait between connections: a short fault is over within
	// seconds, and a long one must not keep knocking on Telegram's door.
	reconnectFirst = 5 * time.Second
	reconnectMax   = 15 * time.Minute
)

// Credentials identify the API application the account signs in through (my.telegram.org).
type Credentials struct {
	APIID   int
	APIHash string
}

// Error exposes retry policy without retaining message text, recipients or credentials.
// Code is the MTProto error code; zero means a local, transport or cancellation failure.
type Error struct {
	Code       int
	RetryAfter time.Duration
	Permanent  bool
	kind       string
	reason     Reason
	cause      error
}

// Reason is why a Telegram call could not be placed, as far as the user can act on it.
type Reason uint8

const (
	// ReasonOther is a failure the user cannot act on; the log has the details.
	ReasonOther Reason = iota
	// ReasonNotContact means the account and the user have not added each other as contacts.
	ReasonNotContact
	// ReasonPrivacy means the user's privacy settings or block list refuse the account's calls.
	ReasonPrivacy
	// ReasonLoggedOut means the account must be signed in again.
	ReasonLoggedOut
	// ReasonOffline means the account has no connection to Telegram at the moment.
	ReasonOffline
)

// ReasonOf classifies an error of Account.Call.
func ReasonOf(err error) Reason {
	var failure *Error
	if !errors.As(err, &failure) {
		return ReasonOther
	}
	return failure.reason
}

// Error returns a fixed classification safe for application logs.
func (e *Error) Error() string {
	if e.Code != 0 {
		return fmt.Sprintf("telegram: %s (code %d)", e.kind, e.Code)
	}
	return "telegram: " + e.kind
}

// Unwrap preserves context cancellation checks while excluding raw transport errors.
func (e *Error) Unwrap() error {
	return e.cause
}

// NotLoggedIn reports whether err says the saved session cannot be used.
func NotLoggedIn(err error) bool {
	var failure *Error
	return errors.As(err, &failure) && (failure.Code == 401 || failure.reason == ReasonLoggedOut)
}

// Chat is a chat the bot can send to.
type Chat struct {
	ID   int64
	Name string
}

// Prompts ask the person at the terminal during login; answers never leave this process.
type Prompts struct {
	Phone func() (string, error)
	// Code receives where Telegram sent the login code.
	Code     func(sentTo string) (string, error)
	Password func() (string, error)
}

// Account is the saved session of the user account that places phone calls. Run
// keeps a connection for calls and their updates; Me and Login each open a short
// connection of their own and must not overlap Run. A gotd client and its update
// manager serve a single Run, so every connection gets fresh ones.
type Account struct {
	creds       Credentials
	sessionFile string
	log         *slog.Logger

	// connect serves one connection until it ends, handing it to ready once it can place
	// calls. Tests replace it, and the waits, to run without a network.
	connect     func(ctx context.Context, ready func(connection)) error
	after       func(time.Duration) <-chan time.Time
	connectWait time.Duration

	mu sync.Mutex
	// live is the connection calls go through; nil while there is none. refused is the
	// permanent failure that ended Run. changed is closed whenever either changes.
	live     *connection
	refused  error
	changed  chan struct{}
	incoming func(*tgcalls.IncomingCall)
	peers    map[int64]*tg.InputPeerUser
}

// connection is what a connected client places calls with.
type connection struct {
	api   *tg.Client
	calls *tgcalls.Client
}

// NewAccount prepares the session saved in sessionFile; logger may be nil.
func NewAccount(creds Credentials, sessionFile string, logger *slog.Logger) *Account {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	a := &Account{creds: creds, sessionFile: sessionFile, log: logger, after: time.After,
		connectWait: connectTimeout, changed: make(chan struct{}), peers: map[int64]*tg.InputPeerUser{}}
	a.connect = a.serve
	return a
}

// newClient builds a client; handler receives updates and is nil for short connections.
func (a *Account) newClient(handler gotd.UpdateHandler) *gotd.Client {
	return gotd.NewClient(a.creds.APIID, a.creds.APIHash, gotd.Options{
		SessionStorage: &session.FileStorage{Path: a.sessionFile},
		UpdateHandler:  handler,
		// Stop as soon as any request shows that the login is gone, so that Run can say so.
		OnAuthLost: func(_ context.Context, err error) error { return err },
		Device: gotd.DeviceConfig{
			DeviceModel:   "djisimbox",
			SystemVersion: "Linux",
			AppVersion:    "1",
		},
	})
}

// Run connects with the saved session and serves calls and their updates until ctx
// ends. It connects again by itself after a temporary failure. It returns early only
// when Telegram refuses the account, as when the session is not logged in; Call then
// fails with that error.
func (a *Account) Run(ctx context.Context) error {
	wait, failing := reconnectFirst, false
	for {
		// Serve one connection; nothing may use it once it has ended.
		ready := false
		err := a.connect(ctx, func(live connection) {
			ready, failing = true, false
			a.publish(live)
			a.log.Info("phone-call account connected")
		})
		a.end(nil)
		if ctx.Err() != nil {
			return nil
		}

		// A refusal stays until someone signs in again, so it ends Run.
		failure := classify(err)
		if failure.Permanent {
			a.end(failure)
			return failure
		}

		// Wait longer after each attempt that never became ready, and log only the first.
		if ready {
			wait = reconnectFirst
		}
		if !failing {
			a.log.Warn("phone-call account not connected; trying again", "error", failure)
			failing = true
		}
		select {
		case <-ctx.Done():
			return nil
		case <-a.after(max(wait, failure.RetryAfter)):
		}
		wait = min(2*wait, reconnectMax)
	}
}

// serve is one connection: it ends with the connection or its update loop.
func (a *Account) serve(ctx context.Context, ready func(connection)) error {
	// The update manager recovers gaps after reconnects before handing updates, call
	// signaling among them, to the dispatcher.
	dispatcher := tg.NewUpdateDispatcher()
	manager := updates.New(updates.Config{Handler: dispatcher})
	client := a.newClient(manager)
	return client.Run(ctx, func(ctx context.Context) error {
		if err := requireLogin(ctx, client); err != nil {
			return err
		}
		self, err := client.Self(ctx)
		if err != nil {
			return classify(err)
		}
		calls := tgcalls.NewClient(client.API(), tgcalls.Options{Logger: logslog.New(a.log)})
		calls.Register(dispatcher)
		// A call cannot outlive the connection that carries its signaling.
		defer func() { _ = calls.Discard(ctx, tgcalls.DiscardDisconnect) }()
		ready(connection{api: client.API(), calls: calls})

		// Track the update state: call signaling arrives as updates.
		err = manager.Run(ctx, client.API(), self.ID, updates.AuthOptions{Forget: true})
		if ctx.Err() != nil {
			return nil
		}
		return err
	})
}

// publish makes live the connection calls go through.
func (a *Account) publish(live connection) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.incoming != nil {
		live.calls.OnIncoming(a.incoming)
	}
	a.live = &live
	a.notify()
}

// end drops the connection and records the refusal that ended Run, if any.
func (a *Account) end(refused error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.live, a.refused = nil, refused
	a.notify()
}

// notify wakes those waiting for a connection; a.mu is held.
func (a *Account) notify() {
	close(a.changed)
	a.changed = make(chan struct{})
}

// OnIncomingCall registers fn for Telegram calls to the account. fn must accept or
// reject the call and return quickly. Register before Run.
func (a *Account) OnIncomingCall(fn func(*tgcalls.IncomingCall)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.incoming = fn
	if a.live != nil {
		a.live.calls.OnIncoming(fn)
	}
}

// Call places a Telegram call to a contact and returns once the call is answered.
// Canceling ctx while it rings withdraws the call.
func (a *Account) Call(ctx context.Context, userID int64) (*tgcalls.Conn, error) {
	// Keep one connection for the whole call: resolve the contact, then ring.
	live, err := a.session(ctx)
	if err != nil {
		return nil, err
	}
	peer, err := a.peer(ctx, live.api, userID)
	if err != nil {
		return nil, err
	}

	// Ring until answered, declined or canceled.
	conn, err := live.calls.Request(ctx, &tg.InputUser{UserID: peer.UserID, AccessHash: peer.AccessHash})
	var discarded *tgcalls.DiscardedError
	if errors.As(err, &discarded) {
		return nil, discarded // The callee's answer, such as declining, is kept for the caller.
	}
	if err != nil {
		return nil, classify(err)
	}
	return conn, nil
}

// Hangup ends the current Telegram call, if any.
func (a *Account) Hangup(ctx context.Context, reason tgcalls.DiscardReason) error {
	a.mu.Lock()
	live := a.live
	a.mu.Unlock()
	if live == nil {
		return nil
	}
	return classifyOrNil(live.calls.Discard(ctx, reason))
}

// session returns the current connection, waiting for one; a call that cannot start
// soon is retried by the caller.
func (a *Account) session(ctx context.Context) (*connection, error) {
	timer := time.NewTimer(a.connectWait)
	defer timer.Stop()
	for {
		a.mu.Lock()
		live, refused, changed := a.live, a.refused, a.changed
		a.mu.Unlock()
		switch {
		case refused != nil:
			return nil, refused
		case live != nil:
			return live, nil
		}
		select {
		case <-changed:
		case <-timer.C:
			return nil, &Error{kind: "not connected", reason: ReasonOffline}
		case <-ctx.Done():
			return nil, classify(ctx.Err())
		}
	}
}

func classifyOrNil(err error) error {
	if err == nil {
		return nil
	}
	return classify(err)
}

// Me returns the account's display name, or an error for which NotLoggedIn is true.
func (a *Account) Me(ctx context.Context) (string, error) {
	var name string
	client := a.newClient(nil)
	err := client.Run(ctx, func(ctx context.Context) error {
		if err := requireLogin(ctx, client); err != nil {
			return err
		}
		self, err := client.Self(ctx)
		if err != nil {
			return classify(err)
		}
		name = displayName(self)
		return nil
	})
	return name, wrapRun(err)
}

// Login signs the account in through prompts and returns its display name.
// The session file is written only after a successful login.
func (a *Account) Login(ctx context.Context, prompts Prompts) (string, error) {
	return signIn(func() (string, error) { return a.login(ctx, prompts) },
		func() error { return os.Remove(a.sessionFile) })
}

// signIn runs login, and once more without the saved session when Telegram has
// destroyed its key (406): no login can use that file again.
func signIn(login func() (string, error), forget func() error) (string, error) {
	name, err := login()
	var failure *Error
	if !errors.As(err, &failure) || failure.reason != ReasonLoggedOut || failure.Code != 406 {
		return name, err
	}
	if err := forget(); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("remove the unusable session failed, %w", err)
	}
	return login()
}

// login is one sign-in over its own connection.
func (a *Account) login(ctx context.Context, prompts Prompts) (string, error) {
	var name string
	client := a.newClient(nil)
	err := client.Run(ctx, func(ctx context.Context) error {
		flow := auth.NewFlow(terminal{prompts}, auth.SendCodeOptions{})
		if err := client.Auth().IfNecessary(ctx, flow); err != nil {
			return err
		}
		self, err := client.Self(ctx)
		if err != nil {
			return classify(err)
		}
		name = displayName(self)
		return nil
	})
	return name, wrapRun(err)
}

func requireLogin(ctx context.Context, client *gotd.Client) error {
	status, err := client.Auth().Status(ctx)
	if err != nil {
		return classify(err)
	}
	if !status.Authorized {
		return &Error{Code: 401, Permanent: true, kind: "account is not logged in", reason: ReasonLoggedOut}
	}
	return nil
}

// peer resolves a user ID to an addressable peer. Telegram needs the access hash,
// which the account learns from its contact list.
func (a *Account) peer(ctx context.Context, api *tg.Client, id int64) (*tg.InputPeerUser, error) {
	a.mu.Lock()
	peer, ok := a.peers[id]
	a.mu.Unlock()
	if ok {
		return peer, nil
	}
	if _, err := a.loadContacts(ctx, api); err != nil {
		return nil, err
	}
	a.mu.Lock()
	peer, ok = a.peers[id]
	a.mu.Unlock()
	if !ok {
		return nil, &Error{Permanent: true, kind: "recipient is not a contact of the account",
			reason: ReasonNotContact}
	}
	return peer, nil
}

func (a *Account) loadContacts(ctx context.Context, api *tg.Client) ([]*tg.User, error) {
	result, err := api.ContactsGetContacts(ctx, 0)
	if err != nil {
		return nil, classify(err)
	}
	contacts, ok := result.(*tg.ContactsContacts)
	if !ok {
		return nil, &Error{kind: "unexpected contacts result"}
	}
	var users []*tg.User
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, item := range contacts.Users {
		user, ok := item.(*tg.User)
		if !ok || user.Self || user.Deleted {
			continue
		}
		a.peers[user.ID] = &tg.InputPeerUser{UserID: user.ID, AccessHash: user.AccessHash}
		users = append(users, user)
	}
	return users, nil
}

// classify maps an MTProto or transport error onto the caller's retry policy.
func classify(err error) *Error {
	var failure *Error
	if errors.As(err, &failure) {
		return failure
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		cause := context.Canceled
		if errors.Is(err, context.DeadlineExceeded) {
			cause = context.DeadlineExceeded
		}
		return &Error{kind: "request canceled", cause: cause}
	}
	if wait, ok := tgerr.AsFloodWait(err); ok {
		return &Error{Code: 420, RetryAfter: wait, kind: "rate limited"}
	}
	rpc, ok := tgerr.As(err)
	if !ok {
		return &Error{kind: "request failed"}
	}
	kind := "request rejected: " + rpc.Type
	switch {
	case rpc.Code == 401 || rpc.Type == "AUTH_KEY_DUPLICATED":
		// The session was revoked or logged out, or Telegram destroyed its key after seeing it used
		// from two places; nothing succeeds until setup logs in again.
		return &Error{Code: rpc.Code, Permanent: true, kind: kind, reason: ReasonLoggedOut}
	case rpc.Type == "USER_PRIVACY_RESTRICTED" || rpc.Type == "USER_IS_BLOCKED":
		return &Error{Code: rpc.Code, Permanent: true, kind: kind, reason: ReasonPrivacy}
	case rpc.Code == 400 || rpc.Code == 403:
		return &Error{Code: rpc.Code, Permanent: true, kind: kind}
	default:
		return &Error{Code: rpc.Code, kind: kind}
	}
}

// wrapRun keeps classified errors and hides raw connection errors, which can carry addresses.
func wrapRun(err error) error {
	if err == nil {
		return nil
	}
	return classify(err)
}

func displayName(user *tg.User) string {
	name := strings.TrimSpace(user.FirstName + " " + user.LastName)
	if name == "" && user.Username != "" {
		name = "@" + user.Username
	}
	if name == "" {
		name = strconv.FormatInt(user.ID, 10)
	}
	return name
}

// terminal adapts Prompts to gotd's login flow; it never signs up a new account.
type terminal struct{ prompts Prompts }

func (t terminal) Phone(context.Context) (string, error) { return t.prompts.Phone() }

func (t terminal) Password(context.Context) (string, error) { return t.prompts.Password() }

func (t terminal) Code(_ context.Context, sent *tg.AuthSentCode) (string, error) {
	sentTo := "other"
	switch sent.Type.(type) {
	case *tg.AuthSentCodeTypeApp:
		sentTo = "app"
	case *tg.AuthSentCodeTypeSMS:
		sentTo = "sms"
	}
	return t.prompts.Code(sentTo)
}

func (terminal) AcceptTermsOfService(_ context.Context, tos tg.HelpTermsOfService) error {
	return &auth.SignUpRequired{TermsOfService: tos}
}

func (terminal) SignUp(context.Context) (auth.UserInfo, error) {
	return auth.UserInfo{}, errors.New("this phone number has no Telegram account; sign up in the official app first")
}
