// Package telegram talks to Telegram as one user account over MTProto: it sends
// plain-text notifications and lists the account's contacts for setup.
package telegram

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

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
	cause      error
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
	return errors.As(err, &failure) && failure.Code == 401
}

// Chat is a person the account can send to.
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

// Account is the gateway account's saved session. Run keeps one connection for Send,
// calls and incoming updates; Me, Contacts and Login each open a short connection of
// their own and must not overlap Run. A gotd client serves a single Run, so every
// connection gets a fresh one.
type Account struct {
	creds       Credentials
	sessionFile string
	log         *slog.Logger

	// The update manager converts short updates (how private messages usually arrive)
	// and recovers gaps after reconnects before handing updates to the dispatcher.
	dispatcher tg.UpdateDispatcher
	updates    *updates.Manager

	ready chan struct{}
	once  sync.Once

	mu       sync.Mutex
	live     *gotd.Client
	calls    *tgcalls.Client
	incoming func(*tgcalls.IncomingCall)
	peers    map[int64]*tg.InputPeerUser
}

// NewAccount prepares the session saved in sessionFile; logger may be nil.
func NewAccount(creds Credentials, sessionFile string, logger *slog.Logger) *Account {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	dispatcher := tg.NewUpdateDispatcher()
	return &Account{creds: creds, sessionFile: sessionFile, log: logger, dispatcher: dispatcher,
		updates: updates.New(updates.Config{Handler: dispatcher}),
		ready:   make(chan struct{}), peers: map[int64]*tg.InputPeerUser{}}
}

// newClient builds a client; handler receives updates and is nil for short connections.
func (a *Account) newClient(handler gotd.UpdateHandler) *gotd.Client {
	return gotd.NewClient(a.creds.APIID, a.creds.APIHash, gotd.Options{
		SessionStorage: &session.FileStorage{Path: a.sessionFile},
		UpdateHandler:  handler,
		Device: gotd.DeviceConfig{
			DeviceModel:   "djisimbox",
			SystemVersion: "Linux",
			AppVersion:    "1",
		},
	})
}

// Run connects with the saved session and serves Send, calls and incoming updates
// until ctx ends. It fails at once when the session is not logged in.
func (a *Account) Run(ctx context.Context) error {
	client := a.newClient(a.updates)
	err := client.Run(ctx, func(ctx context.Context) error {
		if err := requireLogin(ctx, client); err != nil {
			return err
		}
		self, err := client.Self(ctx)
		if err != nil {
			return classify(err)
		}
		calls := tgcalls.NewClient(client.API(), tgcalls.Options{Logger: logslog.New(a.log)})
		calls.Register(a.dispatcher)
		a.mu.Lock()
		a.live, a.calls = client, calls
		if a.incoming != nil {
			calls.OnIncoming(a.incoming)
		}
		a.mu.Unlock()
		a.once.Do(func() { close(a.ready) })

		// Track the update state: private messages and call signaling arrive as updates.
		err = a.updates.Run(ctx, client.API(), self.ID, updates.AuthOptions{Forget: true})
		if ctx.Err() != nil {
			return nil
		}
		return err
	})
	return wrapRun(err)
}

// Incoming is a message a user sent to the account in a private chat.
type Incoming struct {
	From int64
	Text string
	// Contact is the phone number of a shared contact card; empty for other messages.
	Contact string
	// ReplyTo is the ID of the message this one replies to; 0 when it replies to none.
	ReplyTo int
}

// OnMessage registers fn for messages that users send to the account in private chats.
// fn runs on the update loop and must return quickly. Register before Run.
func (a *Account) OnMessage(fn func(ctx context.Context, m Incoming)) {
	a.dispatcher.OnNewMessage(func(ctx context.Context, _ tg.Entities, u *tg.UpdateNewMessage) error {
		if m, ok := incomingMessage(u.Message); ok {
			fn(ctx, m)
		}
		return nil
	})
}

// Replied reads the notice or call record that the account sent as message id, so a
// reply to it can act on its number. Any other message gives an empty Header.
func (a *Account) Replied(ctx context.Context, id int) (Header, error) {
	if err := a.waitReady(ctx); err != nil {
		return Header{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	result, err := a.api().MessagesGetMessages(ctx, []tg.InputMessageClass{&tg.InputMessageID{ID: id}})
	if err != nil {
		return Header{}, classify(err)
	}
	if messages, ok := result.AsModified(); ok {
		for _, message := range messages.GetMessages() {
			if msg, ok := message.(*tg.Message); ok && msg.ID == id && msg.Out {
				return ParseHeader(msg.Message), nil
			}
		}
	}
	return Header{}, nil
}

// OnIncomingCall registers fn for Telegram calls to the account. fn must accept or
// reject the call and return quickly. Register before Run.
func (a *Account) OnIncomingCall(fn func(*tgcalls.IncomingCall)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.incoming = fn
	if a.calls != nil {
		a.calls.OnIncoming(fn)
	}
}

// Call places a Telegram call to a contact and returns once the call is answered.
// Canceling ctx while it rings withdraws the call.
func (a *Account) Call(ctx context.Context, userID int64) (*tgcalls.Conn, error) {
	if err := a.waitReady(ctx); err != nil {
		return nil, err
	}
	api := a.api()
	peer, err := a.peer(ctx, api, userID)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	calls := a.calls
	a.mu.Unlock()
	conn, err := calls.Request(ctx, &tg.InputUser{UserID: peer.UserID, AccessHash: peer.AccessHash})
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
	calls := a.calls
	a.mu.Unlock()
	if calls == nil {
		return nil
	}
	return classifyOrNil(calls.Discard(ctx, reason))
}

// waitReady waits for Run to connect; a send that cannot start soon is retried by the caller.
func (a *Account) waitReady(ctx context.Context) error {
	timer := time.NewTimer(connectTimeout)
	defer timer.Stop()
	select {
	case <-a.ready:
		return nil
	case <-timer.C:
		return &Error{kind: "not connected"}
	case <-ctx.Done():
		return classify(ctx.Err())
	}
}

// incomingMessage extracts a message another user sent in a private chat.
func incomingMessage(message tg.MessageClass) (Incoming, bool) {
	msg, isMessage := message.(*tg.Message)
	if !isMessage || msg.Out {
		return Incoming{}, false
	}
	peer, isUser := msg.PeerID.(*tg.PeerUser)
	if !isUser {
		return Incoming{}, false
	}
	m := Incoming{From: peer.UserID, Text: msg.Message}
	if contact, ok := msg.Media.(*tg.MessageMediaContact); ok {
		m.Contact = contact.PhoneNumber
	}
	if reply, ok := msg.ReplyTo.(*tg.MessageReplyHeader); ok {
		m.ReplyTo, _ = reply.GetReplyToMsgID()
	}
	return m, true
}

func classifyOrNil(err error) error {
	if err == nil {
		return nil
	}
	return classify(err)
}

func (a *Account) api() *tg.Client {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.live.API()
}

// Send sends validated UTF-8 text to a contact, without link previews.
// Its error never contains the recipient, the message or a server description.
func (a *Account) Send(ctx context.Context, chatID string, text string) (int64, error) {
	// Reject local mistakes before touching the connection or consuming rate limits.
	id, err := strconv.ParseInt(chatID, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != chatID {
		return 0, &Error{Permanent: true, kind: "invalid recipient ID"}
	}
	if text == "" || !utf8.ValidString(text) || textUnits(text) > MaxTextUnits {
		return 0, &Error{Permanent: true, kind: "invalid message text"}
	}

	if err := a.waitReady(ctx); err != nil {
		return 0, err
	}

	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	api := a.api()
	peer, err := a.peer(ctx, api, id)
	if err != nil {
		return 0, err
	}
	result, err := api.MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{
		Peer:      peer,
		Message:   text,
		RandomID:  randomID(),
		NoWebpage: true,
	})
	if err != nil {
		return 0, classify(err)
	}
	// The message is sent once the server answers; a missing ID must not cause a resend.
	return sentMessageID(result), nil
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

// Contacts lists the account's contacts, the people notifications can go to.
func (a *Account) Contacts(ctx context.Context) ([]Chat, error) {
	var chats []Chat
	client := a.newClient(nil)
	err := client.Run(ctx, func(ctx context.Context) error {
		if err := requireLogin(ctx, client); err != nil {
			return err
		}
		users, err := a.loadContacts(ctx, client.API())
		if err != nil {
			return err
		}
		for _, user := range users {
			chats = append(chats, Chat{ID: user.ID, Name: displayName(user)})
		}
		return nil
	})
	return chats, wrapRun(err)
}

func requireLogin(ctx context.Context, client *gotd.Client) error {
	status, err := client.Auth().Status(ctx)
	if err != nil {
		return classify(err)
	}
	if !status.Authorized {
		return &Error{Code: 401, Permanent: true, kind: "account is not logged in"}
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
		return nil, &Error{Permanent: true, kind: "recipient is not a contact of the account"}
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
func classify(err error) error {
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
	case rpc.Code == 401:
		// The session was revoked or logged out; nothing succeeds until setup logs in again.
		return &Error{Code: 401, Permanent: true, kind: kind}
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

func sentMessageID(result tg.UpdatesClass) int64 {
	switch updates := result.(type) {
	case *tg.UpdateShortSentMessage:
		return int64(updates.ID)
	case *tg.Updates:
		for _, update := range updates.Updates {
			if sent, ok := update.(*tg.UpdateMessageID); ok {
				return int64(sent.ID)
			}
		}
	}
	return 0
}

func randomID() int64 {
	var buf [8]byte
	_, _ = rand.Read(buf[:])
	return int64(binary.LittleEndian.Uint64(buf[:]) & (1<<63 - 1))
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

// PrepareSessionDir creates the directory of sessionFile with owner-only access.
func PrepareSessionDir(sessionFile string) error {
	return os.MkdirAll(filepath.Dir(sessionFile), 0o700)
}
