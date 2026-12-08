// Package telegram talks to Telegram as one user account over MTProto: it sends
// plain-text notifications and lists the account's contacts for setup.
package telegram

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	gotd "github.com/gotd/td/telegram"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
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

// Account is the gateway account's saved session. Run keeps one connection for Send;
// Me, Contacts and Login each open a short connection of their own and must not overlap Run.
// A gotd client serves a single Run, so every connection gets a fresh one.
type Account struct {
	creds       Credentials
	sessionFile string
	updates     gotd.UpdateHandler

	ready chan struct{}
	once  sync.Once

	mu    sync.Mutex
	live  *gotd.Client
	peers map[int64]*tg.InputPeerUser
}

// NewAccount prepares the session saved in sessionFile; updates may be nil.
func NewAccount(creds Credentials, sessionFile string, updates gotd.UpdateHandler) *Account {
	return &Account{creds: creds, sessionFile: sessionFile, updates: updates,
		ready: make(chan struct{}), peers: map[int64]*tg.InputPeerUser{}}
}

func (a *Account) newClient() *gotd.Client {
	return gotd.NewClient(a.creds.APIID, a.creds.APIHash, gotd.Options{
		SessionStorage: &session.FileStorage{Path: a.sessionFile},
		UpdateHandler:  a.updates,
		Device: gotd.DeviceConfig{
			DeviceModel:   "djisimbox",
			SystemVersion: "Linux",
			AppVersion:    "1",
		},
	})
}

// Run connects with the saved session and serves Send until ctx ends.
// It fails at once when the session is not logged in.
func (a *Account) Run(ctx context.Context) error {
	client := a.newClient()
	err := client.Run(ctx, func(ctx context.Context) error {
		if err := requireLogin(ctx, client); err != nil {
			return err
		}
		a.mu.Lock()
		a.live = client
		a.mu.Unlock()
		a.once.Do(func() { close(a.ready) })
		<-ctx.Done()
		return nil
	})
	return wrapRun(err)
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

	// A send that cannot start soon is retried by the caller rather than held here.
	timer := time.NewTimer(connectTimeout)
	defer timer.Stop()
	select {
	case <-a.ready:
	case <-timer.C:
		return 0, &Error{kind: "not connected"}
	case <-ctx.Done():
		return 0, classify(ctx.Err())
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
	client := a.newClient()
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
	client := a.newClient()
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
	client := a.newClient()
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
