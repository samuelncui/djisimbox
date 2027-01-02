package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	apiURL           = "https://api.telegram.org/bot"
	maxResponseBytes = 64 * 1024
	// getUpdates carries message bodies, so it needs a larger bound than a send result. An update
	// takes up to about 70 KB: a message of full length and the one it replies to, both escaped.
	// A batch beyond the bound could never be confirmed, and would come back until Telegram
	// drops it after a day.
	maxUpdatesBytes = 1 << 20
	updatesLimit    = 10
	// maxRecentBytes is the same bound for the 100 updates the setup guide reads at once.
	maxRecentBytes = 8 << 20
	updatesTimeout = 10 * time.Second
	// pollSeconds is how long Telegram holds a getUpdates request open; the HTTP
	// timeout (requestTimeout) must exceed it.
	pollSeconds = 25
	// pollRetry is the wait after a failed poll.
	pollRetry = 5 * time.Second
	// staleMessage is the age past which a message is not acted on: a command sent
	// while the service was down must not run long afterwards.
	staleMessage = time.Minute
	// pingAfter is how long a connection may be silent before it is checked, and how long the
	// check may take. Requests share one HTTP/2 connection; when the network drops it without
	// a word, as a restarted router does, they would fail on it for about 15 minutes.
	pingAfter = 15 * time.Second
)

var tokenPattern = regexp.MustCompile(`^[0-9]+:[A-Za-z0-9_-]+$`)

// Bot is the Telegram bot that carries notifications, commands and buttons. Each
// method sends one request; the caller owns retry and queue policy.
type Bot struct {
	base string
	http *http.Client
	now  func() time.Time
	// retry is the wait after a failed poll.
	retry time.Duration
}

// Button is one inline button; Data comes back in the Press when it is tapped.
type Button struct {
	Text string `json:"text"`
	Data string `json:"callback_data"`
}

// Keyboard is rows of inline buttons under a message; nil shows none.
type Keyboard [][]Button

// Command is an entry of the bot's command menu, without the leading slash.
type Command struct {
	Name        string `json:"command"`
	Description string `json:"description"`
}

// Incoming is a message a user sent to the bot in a private chat.
type Incoming struct {
	From int64
	Text string
	// Contact is the phone number of a shared contact card; empty for other messages.
	Contact string
	// Replied is the text of the bot's own message this one replies to; empty when
	// it replies to none.
	Replied string
}

// Press is a tap on an inline button in a private chat with the bot.
type Press struct {
	From int64
	// ID answers the press; Data is the button's data.
	ID   string
	Data string
	// MessageID and Message are the ID and text of the message carrying the button.
	MessageID int64
	Message   string
}

// NewBot uses the official HTTPS endpoint and bounds each request to 30 seconds.
// A supplied HTTP client is copied, so redirect and timeout policy are private to Bot.
func NewBot(token string, client *http.Client) (*Bot, error) {
	// Reject malformed path components before a credential-bearing URL is built.
	if len(token) > 512 || !tokenPattern.MatchString(token) {
		return nil, &Error{Permanent: true, kind: "invalid bot token"}
	}

	// Keep a token-bearing request from following redirects to any destination.
	httpClient := http.Client{}
	if client != nil {
		httpClient = *client
	}
	if httpClient.Transport == nil {
		httpClient.Transport = newTransport(pingAfter)
	}
	if httpClient.Timeout <= 0 || httpClient.Timeout > requestTimeout {
		httpClient.Timeout = requestTimeout
	}
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &Bot{base: apiURL + token + "/", http: &httpClient, now: time.Now, retry: pollRetry}, nil
}

// newTransport is the default transport, which also gives up a connection that stays silent.
func newTransport(ping time.Duration) *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.HTTP2 = &http.HTTP2Config{SendPingTimeout: ping, PingTimeout: ping}
	return transport
}

// Send sends validated UTF-8 text without markup interpretation or link previews,
// with keyboard under it when given. Its error never contains the bot token, chat
// ID, message, or Telegram description.
func (b *Bot) Send(ctx context.Context, chatID string, text string, keyboard Keyboard) (int64, error) {
	var markup any
	if len(keyboard) > 0 {
		markup = inlineMarkup{Keyboard: keyboard}
	}
	return b.send(ctx, chatID, text, markup)
}

// Prompt sends text and opens a reply to it in the user's app, so the answer comes
// back as a reply to this message.
func (b *Bot) Prompt(ctx context.Context, chatID string, text string) (int64, error) {
	return b.send(ctx, chatID, text, struct {
		ForceReply bool `json:"force_reply"`
	}{ForceReply: true})
}

type inlineMarkup struct {
	Keyboard Keyboard `json:"inline_keyboard"`
}

func (b *Bot) send(ctx context.Context, chatID string, text string, markup any) (int64, error) {
	// Reject local mistakes before opening a connection or consuming rate limits.
	if !validChatID(chatID) {
		return 0, &Error{Permanent: true, kind: "invalid chat ID"}
	}
	if text == "" || !utf8.ValidString(text) || textUnits(text) > MaxTextUnits {
		return 0, &Error{Permanent: true, kind: "invalid message text"}
	}

	// Send JSON so arbitrary SMS punctuation is never interpreted as formatting.
	type linkPreview struct {
		IsDisabled bool `json:"is_disabled"`
	}
	request := struct {
		ChatID      string      `json:"chat_id"`
		Text        string      `json:"text"`
		LinkPreview linkPreview `json:"link_preview_options"`
		ReplyMarkup any         `json:"reply_markup,omitempty"`
	}{ChatID: chatID, Text: text, LinkPreview: linkPreview{IsDisabled: true}, ReplyMarkup: markup}
	var result struct {
		MessageID int64 `json:"message_id"`
	}
	if err := b.call(ctx, "sendMessage", request, maxResponseBytes, &result); err != nil {
		return 0, err
	}
	if result.MessageID <= 0 {
		return 0, statusError(http.StatusOK, "invalid message result")
	}
	return result.MessageID, nil
}

// Edit replaces the text of a message the bot sent, and the buttons under it, which go away without keyboard.
func (b *Bot) Edit(ctx context.Context, chatID string, messageID int64, text string, keyboard Keyboard) error {
	if !validChatID(chatID) {
		return &Error{Permanent: true, kind: "invalid chat ID"}
	}
	var markup *inlineMarkup
	if len(keyboard) > 0 {
		markup = &inlineMarkup{Keyboard: keyboard}
	}
	var result json.RawMessage
	return b.call(ctx, "editMessageText", struct {
		ChatID      string        `json:"chat_id"`
		MessageID   int64         `json:"message_id"`
		Text        string        `json:"text"`
		ReplyMarkup *inlineMarkup `json:"reply_markup,omitempty"`
	}{ChatID: chatID, MessageID: messageID, Text: text, ReplyMarkup: markup}, maxResponseBytes, &result)
}

// ClearKeyboard removes the buttons under a message the bot sent.
func (b *Bot) ClearKeyboard(ctx context.Context, chatID string, messageID int64) error {
	if !validChatID(chatID) {
		return &Error{Permanent: true, kind: "invalid chat ID"}
	}
	var result json.RawMessage
	return b.call(ctx, "editMessageReplyMarkup", struct {
		ChatID      string       `json:"chat_id"`
		MessageID   int64        `json:"message_id"`
		ReplyMarkup inlineMarkup `json:"reply_markup"`
	}{ChatID: chatID, MessageID: messageID, ReplyMarkup: inlineMarkup{Keyboard: Keyboard{}}}, maxResponseBytes, &result)
}

// Answer acknowledges a button press, showing text briefly when it is not empty.
func (b *Bot) Answer(ctx context.Context, pressID string, text string) error {
	var result json.RawMessage
	return b.call(ctx, "answerCallbackQuery", struct {
		ID   string `json:"callback_query_id"`
		Text string `json:"text,omitempty"`
	}{ID: pressID, Text: text}, maxResponseBytes, &result)
}

// SetCommands replaces the bot's command menu.
func (b *Bot) SetCommands(ctx context.Context, commands []Command) error {
	var result json.RawMessage
	return b.call(ctx, "setMyCommands", struct {
		Commands []Command `json:"commands"`
	}{Commands: commands}, maxResponseBytes, &result)
}

// Poll receives messages and button presses from private chats until ctx ends,
// handing each to onMessage or onPress in order. Messages older than a minute are
// skipped, and so are presses that waited from before Poll started or while requests
// failed for more than a minute, because a press does not say when it was made. Failed requests
// are retried, and logger hears of each change between working and failing; Poll
// returns an error only when Telegram rejects the token.
func (b *Bot) Poll(ctx context.Context, logger *slog.Logger, onMessage func(context.Context, Incoming),
	onPress func(context.Context, Press)) error {
	// The first request takes what waited without holding the connection open.
	offset, wait, waited, last := int64(0), 0, true, b.now()
	// The failure already reported, so that retries do not repeat it.
	failing, failingCode := false, 0
	for {
		updates, answered, err := b.updates(ctx, offset, wait)
		if ctx.Err() != nil {
			return nil
		}
		var failure *Error
		if errors.As(err, &failure) && (failure.Code == http.StatusUnauthorized || failure.Code == http.StatusNotFound) {
			return err
		}
		// Report a failure when it starts or changes; the retries in between stay silent.
		if err != nil {
			code := 0
			if failure != nil {
				code = failure.Code
			}
			if !failing || code != failingCode {
				reportPoll(logger, code, err)
				failing, failingCode = true, code
			}

			// Then ask first for what waited, apart from what comes after it.
			wait = 0
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(b.retry):
			}
			continue
		}
		if failing {
			logger.Info("bot updates working again")
			failing = false
		}

		// Ages count from Telegram's own time: a box without a clock battery starts with a slow
		// clock, for which everything sent while it was off would be new.
		now := b.now()
		waited = waited || now.Sub(last) > staleMessage
		last = now
		if answered.IsZero() {
			answered = now
		}
		for _, update := range updates {
			offset = max(offset, update.ID+1)
			switch {
			case update.Message != nil:
				if m, ok := update.Message.incoming(answered); ok {
					onMessage(ctx, m)
				}
			case update.Press != nil && !waited:
				if p, ok := update.Press.press(); ok {
					onPress(ctx, p)
				}
			}
		}
		// A full batch leaves more of what waited for the next one.
		if waited = waited && len(updates) == updatesLimit; waited {
			wait = 0
		} else {
			wait = pollSeconds
		}
	}
}

// reportPoll logs why updates are not arriving; code is 0 without an API answer.
func reportPoll(logger *slog.Logger, code int, err error) {
	message := "bot updates not received; commands and buttons wait until retrying succeeds"
	if code == http.StatusConflict {
		message = "bot updates not received: another program or a webhook receives this bot's messages"
	}
	logger.Warn(message, "code", code, "error", err)
}

type botUser struct {
	ID    int64 `json:"id"`
	IsBot bool  `json:"is_bot"`
}

type botChat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
}

type botMessage struct {
	ID      int64    `json:"message_id"`
	From    *botUser `json:"from"`
	Chat    botChat  `json:"chat"`
	Date    int64    `json:"date"`
	Text    string   `json:"text"`
	Contact *struct {
		PhoneNumber string `json:"phone_number"`
	} `json:"contact"`
	ReplyTo *botMessage `json:"reply_to_message"`
}

type botPress struct {
	ID      string      `json:"id"`
	From    botUser     `json:"from"`
	Message *botMessage `json:"message"`
	Data    string      `json:"data"`
}

type botUpdate struct {
	ID      int64       `json:"update_id"`
	Message *botMessage `json:"message"`
	Press   *botPress   `json:"callback_query"`
}

func (m *botMessage) incoming(now time.Time) (Incoming, bool) {
	if m.From == nil || m.From.IsBot || m.Chat.Type != "private" || m.Chat.ID != m.From.ID {
		return Incoming{}, false
	}
	if now.Sub(time.Unix(m.Date, 0)) > staleMessage {
		return Incoming{}, false
	}
	in := Incoming{From: m.From.ID, Text: m.Text}
	if m.Contact != nil {
		in.Contact = m.Contact.PhoneNumber
	}
	if m.ReplyTo != nil && m.ReplyTo.From != nil && m.ReplyTo.From.IsBot {
		in.Replied = m.ReplyTo.Text
	}
	return in, true
}

func (p *botPress) press() (Press, bool) {
	if p.Message == nil || p.Message.Chat.Type != "private" || p.Message.Chat.ID != p.From.ID {
		return Press{}, false
	}
	return Press{From: p.From.ID, ID: p.ID, Data: p.Data, MessageID: p.Message.ID, Message: p.Message.Text}, true
}

// updates confirms everything before offset and waits up to wait seconds for more. It also
// returns when Telegram answered, by its own clock.
func (b *Bot) updates(ctx context.Context, offset int64, wait int) ([]botUpdate, time.Time, error) {
	var updates []botUpdate
	answered, err := b.exchange(ctx, "getUpdates", struct {
		Offset  int64    `json:"offset,omitempty"`
		Limit   int      `json:"limit"`
		Timeout int      `json:"timeout"`
		Allowed []string `json:"allowed_updates"`
	}{Offset: offset, Limit: updatesLimit, Timeout: wait, Allowed: []string{"message", "callback_query"}},
		maxUpdatesBytes, &updates)
	return updates, answered, err
}

// validChatID accepts a person's chat: a positive 64-bit user ID.
func validChatID(value string) bool {
	id, err := strconv.ParseUint(value, 10, 63)
	return err == nil && id > 0
}

func statusError(code int, kind string) *Error {
	return &Error{
		Code:      code,
		Permanent: code >= 300 && code < 500 && code != http.StatusRequestTimeout && code != http.StatusTooManyRequests,
		kind:      kind,
	}
}

func transportError(kind string, err error) *Error {
	// Retain only known safe sentinels; url.Error can contain the complete bot token.
	failure := &Error{kind: kind}
	if errors.Is(err, context.Canceled) {
		failure.cause = context.Canceled
	} else if errors.Is(err, context.DeadlineExceeded) {
		failure.cause = context.DeadlineExceeded
	}
	return failure
}

// Me returns the bot's username without the leading @.
// Its error never contains the bot token or Telegram description.
func (b *Bot) Me(ctx context.Context) (string, error) {
	// Ask Telegram who owns the token.
	var result struct {
		Username string `json:"username"`
	}
	if err := b.call(ctx, "getMe", struct{}{}, maxResponseBytes, &result); err != nil {
		return "", err
	}
	if result.Username == "" {
		return "", statusError(http.StatusOK, "invalid bot result")
	}
	return result.Username, nil
}

// RecentChats lists unique private chats from pending updates, newest first.
// It sends no offset, so updates stay unconfirmed and other consumers still receive them.
func (b *Bot) RecentChats(ctx context.Context) ([]Chat, error) {
	// Poll without long-waiting; the request must stay short for an interactive guide.
	ctx, cancel := context.WithTimeout(ctx, updatesTimeout)
	defer cancel()
	type holder struct {
		Chat *struct {
			ID        int64  `json:"id"`
			Type      string `json:"type"`
			Username  string `json:"username"`
			FirstName string `json:"first_name"`
			LastName  string `json:"last_name"`
		} `json:"chat"`
	}
	var updates []struct {
		Message       *holder `json:"message"`
		EditedMessage *holder `json:"edited_message"`
	}
	params := struct {
		Timeout int `json:"timeout"`
		Limit   int `json:"limit"`
	}{Limit: 100}
	if err := b.call(ctx, "getUpdates", params, maxRecentBytes, &updates); err != nil {
		return nil, err
	}

	// Keep the newest name for each chat.
	var chats []Chat
	seen := make(map[int64]struct{})
	for i := len(updates) - 1; i >= 0; i-- {
		for _, item := range []*holder{updates[i].Message, updates[i].EditedMessage} {
			if item == nil || item.Chat == nil || item.Chat.Type != "private" || item.Chat.ID == 0 {
				continue
			}
			if _, ok := seen[item.Chat.ID]; ok {
				continue
			}
			seen[item.Chat.ID] = struct{}{}
			name := strings.TrimSpace(item.Chat.FirstName + " " + item.Chat.LastName)
			if name == "" && item.Chat.Username != "" {
				name = "@" + item.Chat.Username
			}
			chats = append(chats, Chat{ID: item.Chat.ID, Name: name})
		}
	}
	return chats, nil
}

// call posts one method and decodes its result. Its error never contains the bot
// token, the request or Telegram's description; a flood limit carries its wait.
func (b *Bot) call(ctx context.Context, method string, params any, limit int64, result any) error {
	_, err := b.exchange(ctx, method, params, limit, result)
	return err
}

// exchange is call that also returns the time of the answer by Telegram's clock, zero when
// the answer does not say.
func (b *Bot) exchange(ctx context.Context, method string, params any, limit int64, result any) (time.Time, error) {
	if err := ctx.Err(); err != nil {
		return time.Time{}, transportError("request canceled", err)
	}

	// Build and send the request.
	body, err := json.Marshal(params)
	if err != nil {
		return time.Time{}, &Error{Permanent: true, kind: "encode request failed"}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, b.base+method, bytes.NewReader(body))
	if err != nil {
		return time.Time{}, &Error{Permanent: true, kind: "create request failed"}
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := b.http.Do(request)
	if err != nil {
		return time.Time{}, transportError("request failed", err)
	}
	defer response.Body.Close()
	answered, _ := http.ParseTime(response.Header.Get("Date"))

	// Bound untrusted response data before decoding; never retain its description.
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return answered, transportError("read response failed", err)
	}
	if int64(len(data)) > limit {
		return answered, statusError(response.StatusCode, "response too large")
	}
	var envelope struct {
		OK         bool            `json:"ok"`
		ErrorCode  int             `json:"error_code"`
		Result     json.RawMessage `json:"result"`
		Parameters struct {
			RetryAfter int64 `json:"retry_after"`
		} `json:"parameters"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return answered, statusError(response.StatusCode, "invalid response")
	}

	// Treat both HTTP status and the API envelope as authoritative failure boundaries.
	if response.StatusCode < 200 || response.StatusCode >= 300 || !envelope.OK {
		code := response.StatusCode
		if code >= 200 && code < 300 && envelope.ErrorCode >= 400 && envelope.ErrorCode <= 599 {
			code = envelope.ErrorCode
		}
		failure := statusError(code, "request rejected")
		if code == http.StatusTooManyRequests && envelope.Parameters.RetryAfter > 0 {
			seconds := min(envelope.Parameters.RetryAfter, int64((1<<63-1)/time.Second))
			failure.RetryAfter = time.Duration(seconds) * time.Second
		}
		return answered, failure
	}
	if err := json.Unmarshal(envelope.Result, result); err != nil {
		return answered, statusError(response.StatusCode, "invalid result")
	}
	return answered, nil
}
