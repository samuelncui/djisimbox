package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestSendPlainText(t *testing.T) {
	// Inspect the actual request while replacing only the external HTTP transport.
	const text = "【测试】验证码 123456 <b>& _中文_ 😀\nhttps://example.org"
	client, err := NewBot("1234:FAKE_TOKEN", &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		// Verify the fixed credential destination and JSON request contract.
		if request.Method != http.MethodPost || request.URL.String() != "https://api.telegram.org/bot1234:FAKE_TOKEN/sendMessage" {
			t.Errorf("unexpected destination: %s %s", request.Method, request.URL)
		}
		if request.Header.Get("Content-Type") != "application/json" {
			t.Errorf("unexpected content type: %q", request.Header.Get("Content-Type"))
		}
		var body map[string]json.RawMessage
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			t.Fatalf("decode outgoing JSON: %v", err)
		}
		var gotText, gotChat string
		if err := json.Unmarshal(body["text"], &gotText); err != nil {
			t.Fatalf("decode outgoing text: %v", err)
		}
		if err := json.Unmarshal(body["chat_id"], &gotChat); err != nil {
			t.Fatalf("decode outgoing recipient: %v", err)
		}
		if gotText != text || gotChat != "1234567890" {
			t.Errorf("message changed: chat=%q, text=%q", gotChat, gotText)
		}
		if _, exists := body["parse_mode"]; exists {
			t.Error("arbitrary SMS text must not be parsed as markup")
		}
		var preview struct {
			IsDisabled bool `json:"is_disabled"`
		}
		if err := json.Unmarshal(body["link_preview_options"], &preview); err != nil || !preview.IsDisabled {
			t.Errorf("link previews were not disabled: %v", err)
		}

		// Simulate a successful API response with a stable delivery identifier.
		return response(http.StatusOK, `{"ok":true,"result":{"message_id":42}}`), nil
	})})
	if err != nil {
		t.Fatalf("create client: %v", err)
	}

	// Return the Telegram identifier to the delivery caller.
	messageID, err := client.Send(context.Background(), "1234567890", text, nil)
	if err != nil || messageID != 42 {
		t.Fatalf("Send() = (%d, %v), want (42, nil)", messageID, err)
	}
}

func TestSendFailurePolicy(t *testing.T) {
	// Cover API-envelope errors as well as HTTP failures, without real network calls.
	cases := []struct {
		name       string
		status     int
		body       string
		code       int
		permanent  bool
		retryAfter time.Duration
	}{
		{"API rate limit", 200, `{"ok":false,"error_code":429,"parameters":{"retry_after":19}}`, 429, false, 19 * time.Second},
		{"HTTP rate limit", 429, `{"ok":false,"parameters":{"retry_after":23}}`, 429, false, 23 * time.Second},
		{"bad request", 400, `{"ok":false,"error_code":400}`, 400, true, 0},
		{"invalid token", 401, `{"ok":false,"error_code":401}`, 401, true, 0},
		{"blocked bot", 403, `{"ok":false,"error_code":403}`, 403, true, 0},
		{"API forbidden", 200, `{"ok":false,"error_code":403}`, 403, true, 0},
		{"not found", 404, `not JSON`, 404, true, 0},
		{"timeout status", 408, `{"ok":false}`, 408, false, 0},
		{"unavailable", 503, `{"ok":false,"error_code":503}`, 503, false, 0},
		{"server HTML", 502, `<html>temporary upstream failure</html>`, 502, false, 0},
		{"status wins", 500, `{"ok":true,"result":{"message_id":1}}`, 500, false, 0},
		{"malformed success", 200, `{"ok":true,`, 200, false, 0},
		{"missing envelope", 200, `{}`, 200, false, 0},
		{"missing result", 200, `{"ok":true}`, 200, false, 0},
		{"trailing response", 200, `{"ok":true,"result":{"message_id":1}} {}`, 200, false, 0},
		{"negative retry", 429, `{"ok":false,"parameters":{"retry_after":-1}}`, 429, false, 0},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			// Isolate one response so classification cannot depend on a previous request.
			client, err := NewBot("1234:FAKE_TOKEN", &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return response(test.status, test.body), nil
			})})
			if err != nil {
				t.Fatalf("create client: %v", err)
			}

			// Expose only structured retry decisions to the queue.
			_, err = client.Send(context.Background(), "12345", "test", nil)
			var failure *Error
			if !errors.As(err, &failure) {
				t.Fatalf("expected Telegram Error, got %T: %v", err, err)
			}
			if failure.Code != test.code || failure.Permanent != test.permanent || failure.RetryAfter != test.retryAfter {
				t.Errorf("failure policy = code %d permanent %v retry %s; want %d %v %s",
					failure.Code, failure.Permanent, failure.RetryAfter, test.code, test.permanent, test.retryAfter)
			}
		})
	}
}

func TestSendValidation(t *testing.T) {
	// Count attempted calls so invalid local data cannot consume API requests.
	calls := 0
	client, err := NewBot("1234:FAKE_TOKEN", &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return response(200, `{"ok":true,"result":{"message_id":1}}`), nil
	})})
	if err != nil {
		t.Fatalf("create client: %v", err)
	}

	// Cover empty, malformed, and Unicode-sized inputs independently.
	for _, test := range []struct{ chat, text string }{
		{"", "body"}, {"0", "body"}, {"+123", "body"}, {"recipient@example.org", "body"}, {"@bad", "body"},
		{"@valid_channel", "body"}, {"-100123", "body"}, {"9223372036854775808", "body"},
		{"123", ""}, {"123", string([]byte{0xff})}, {"123", strings.Repeat("a", 4097)},
		{"123", strings.Repeat("😀", 2049)},
	} {
		_, err := client.Send(context.Background(), test.chat, test.text, nil)
		var failure *Error
		if !errors.As(err, &failure) || !failure.Permanent {
			t.Errorf("invalid input was not a permanent local failure: %v", err)
		}
	}
	if calls != 0 {
		t.Fatalf("invalid inputs caused %d API requests", calls)
	}

	// Allow exactly the advertised limit, including surrogate-pair characters.
	for _, test := range []struct{ chat, text string }{
		{"123", strings.Repeat("a", 4096)},
		{"700000001", strings.Repeat("😀", 2048)},
		{"9223372036854775807", "a"},
	} {
		if _, err := client.Send(context.Background(), test.chat, test.text, nil); err != nil {
			t.Errorf("valid boundary input rejected: %v", err)
		}
	}
	if calls != 3 {
		t.Errorf("valid inputs caused %d API requests, want 3", calls)
	}
}

func TestSendRedactsFailures(t *testing.T) {
	// Put every sensitive field into upstream failures to exercise log redaction.
	const token, chat, text = "1234:PRIVATE_TOKEN", "87654321", "PRIVATE SMS CONTENT"
	leak := token + " " + chat + " " + text
	cases := []struct {
		name      string
		transport roundTripFunc
	}{
		{"transport", func(request *http.Request) (*http.Response, error) {
			return nil, &url.Error{Op: "Post", URL: request.URL.String(), Err: errors.New(leak)}
		}},
		{"API description", func(*http.Request) (*http.Response, error) {
			body, err := json.Marshal(map[string]any{"ok": false, "error_code": 400, "description": leak})
			if err != nil {
				t.Fatalf("encode fixture: %v", err)
			}
			return response(400, string(body)), nil
		}},
		{"malformed response", func(*http.Request) (*http.Response, error) {
			return response(200, leak), nil
		}},
		{"body read", func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(failingReader{err: errors.New(leak)})}, nil
		}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			// Obtain the production error through the same client entry point as delivery.
			client, err := NewBot(token, &http.Client{Transport: test.transport})
			if err != nil {
				t.Fatalf("create client: %v", err)
			}
			_, err = client.Send(context.Background(), chat, text, nil)
			var failure *Error
			if !errors.As(err, &failure) {
				t.Fatalf("expected classified error, got %v", err)
			}

			// Neither ordinary formatting nor traversing the error chain may reveal secrets.
			for current := err; current != nil; current = errors.Unwrap(current) {
				printed := fmt.Sprintf("%s %+v %#v", current, current, current)
				for _, secret := range []string{token, chat, text, "https://"} {
					if strings.Contains(printed, secret) {
						t.Errorf("error exposed sensitive value %q", secret)
					}
				}
			}
		})
	}
}

func TestSendContextErrors(t *testing.T) {
	// Distinguish cancellation from generic network failure without leaking URLs.
	for _, test := range []struct {
		name   string
		cause  error
		before bool
	}{
		{"already canceled", context.Canceled, true},
		{"transport cancellation", context.Canceled, false},
		{"transport deadline", context.DeadlineExceeded, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Inject the sentinel inside the URL-bearing error normally returned by net/http.
			called := false
			client, err := NewBot("1234:FAKE_TOKEN", &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				called = true
				return nil, &url.Error{Op: "Post", URL: request.URL.String(), Err: test.cause}
			})})
			if err != nil {
				t.Fatalf("create client: %v", err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if test.before {
				cancel()
			}

			// Preserve errors.Is and errors.As for callers deciding whether to stop work.
			_, err = client.Send(ctx, "123", "body", nil)
			var failure *Error
			if !errors.As(err, &failure) || !errors.Is(err, test.cause) {
				t.Fatalf("context identity was lost: %v", err)
			}
			if failure.Permanent || failure.Code != 0 {
				t.Errorf("context failure policy = permanent %v, code %d", failure.Permanent, failure.Code)
			}
			if test.before && called {
				t.Error("already-canceled request reached the transport")
			}
		})
	}
}

func TestSendBoundsResponse(t *testing.T) {
	// Track bytes and closure on an oversized upstream payload.
	body := &countedBody{Reader: strings.NewReader(strings.Repeat("x", 2*maxResponseBytes))}
	client, err := NewBot("1234:FAKE_TOKEN", &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: body}, nil
	})})
	if err != nil {
		t.Fatalf("create client: %v", err)
	}

	// A bounded read must fail safely while releasing the response resource.
	_, err = client.Send(context.Background(), "123", "body", nil)
	var failure *Error
	if !errors.As(err, &failure) || failure.Permanent {
		t.Fatalf("expected transient oversized-response error, got %v", err)
	}
	if body.read > maxResponseBytes+1 || !body.closed {
		t.Errorf("response consumed %d bytes, closed=%v", body.read, body.closed)
	}
}

func TestSendTimeout(t *testing.T) {
	// Let net/http apply a short timeout to a transport waiting on the real request context.
	provided := &http.Client{Timeout: 10 * time.Millisecond, Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		<-request.Context().Done()
		return nil, request.Context().Err()
	})}
	client, err := NewBot("1234:FAKE_TOKEN", provided)
	if err != nil {
		t.Fatalf("create client: %v", err)
	}

	// A stalled HTTP exchange becomes a retryable deadline failure for the queue.
	_, err = client.Send(context.Background(), "123", "body", nil)
	var failure *Error
	if !errors.As(err, &failure) || !errors.Is(err, context.DeadlineExceeded) || failure.Permanent {
		t.Fatalf("timeout was not preserved as a transient deadline: %v", err)
	}
	if client.http.Timeout != provided.Timeout {
		t.Error("client's shorter timeout was not preserved")
	}
}

func TestSendRefusesRedirects(t *testing.T) {
	// Simulate a redirect containing the token and count destination requests.
	calls := 0
	provided := &http.Client{Timeout: time.Hour, Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		result := response(http.StatusTemporaryRedirect, `{}`)
		result.Header = http.Header{"Location": {"https://attacker.example/1234:FAKE_TOKEN"}}
		return result, nil
	})}
	client, err := NewBot("1234:FAKE_TOKEN", provided)
	if err != nil {
		t.Fatalf("create client: %v", err)
	}

	// Stop at the original response and leave the caller's HTTP policy untouched.
	_, err = client.Send(context.Background(), "123", "body", nil)
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != 307 || !failure.Permanent {
		t.Fatalf("redirect was not rejected: %v", err)
	}
	if calls != 1 || provided.CheckRedirect != nil || provided.Timeout != time.Hour {
		t.Errorf("redirect calls=%d; caller policy was changed=%v", calls, provided.CheckRedirect != nil)
	}
	if client.http.Timeout != requestTimeout {
		t.Errorf("request timeout is unbounded: %v", client.http.Timeout)
	}
}

func TestNewValidation(t *testing.T) {
	// Reject path injection and malformed credentials without reproducing their contents.
	for _, token := range []string{"", "PRIVATE", "123:PRIVATE/../bad", "123:PRIVATE\n", strings.Repeat("1", 513) + ":PRIVATE"} {
		_, err := NewBot(token, nil)
		var failure *Error
		if !errors.As(err, &failure) || !failure.Permanent || strings.Contains(err.Error(), "PRIVATE") {
			t.Errorf("unsafe token validation result: %v", err)
		}
	}

	// The default client still receives a timeout and redirect policy.
	client, err := NewBot("1234:FAKE_TOKEN", nil)
	if err != nil || client.http.Timeout != requestTimeout || client.http.CheckRedirect == nil {
		t.Fatalf("default HTTP policy missing: %v", err)
	}
}

func response(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) {
	return 0, r.err
}

type countedBody struct {
	io.Reader
	read   int
	closed bool
}

func (b *countedBody) Read(value []byte) (int, error) {
	n, err := b.Reader.Read(value)
	b.read += n
	return n, err
}

func (b *countedBody) Close() error {
	b.closed = true
	return nil
}

func TestMe(t *testing.T) {
	// Check the destination and that the bot username is returned without markup.
	client, err := NewBot("1234:FAKE_TOKEN", &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.String() != "https://api.telegram.org/bot1234:FAKE_TOKEN/getMe" {
			t.Errorf("unexpected destination: %s", request.URL)
		}
		return response(http.StatusOK, `{"ok":true,"result":{"id":1234,"username":"sim_bot"}}`), nil
	})})
	if err != nil {
		t.Fatalf("create client: %v", err)
	}
	username, err := client.Me(context.Background())
	if err != nil || username != "sim_bot" {
		t.Fatalf("Me() = (%q, %v), want (sim_bot, nil)", username, err)
	}
}

func TestRecentChats(t *testing.T) {
	// Only private chats are recipients: groups, channels and membership changes are not listed.
	const updates = `{"ok":true,"result":[
		{"update_id":1,"message":{"chat":{"id":7,"type":"private","first_name":"Old","last_name":"Name"}}},
		{"update_id":2,"edited_message":{"chat":{"id":9,"type":"private","username":"example_user"}}},
		{"update_id":3,"message":{"chat":{"id":-100,"type":"group","title":"Family"}}},
		{"update_id":4,"channel_post":{"chat":{"id":-200,"type":"channel","username":"news"}}},
		{"update_id":5,"my_chat_member":{"chat":{"id":11,"type":"private","first_name":"Carol"}}},
		{"update_id":6,"message":{"chat":{"id":7,"type":"private","first_name":"Alice","last_name":"Wu"}}},
		{"update_id":7,"callback_query":{}}
	]}`
	client, err := NewBot("1234:FAKE_TOKEN", &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		// The poll must not confirm updates, so it may not carry an offset.
		var body map[string]any
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			t.Fatalf("decode outgoing JSON: %v", err)
		}
		if _, ok := body["offset"]; ok || !strings.HasSuffix(request.URL.Path, "/getUpdates") {
			t.Errorf("unexpected request: %s %v", request.URL.Path, body)
		}
		return response(http.StatusOK, updates), nil
	})})
	if err != nil {
		t.Fatalf("create client: %v", err)
	}

	// Newest first, one entry per chat, with the newest name.
	chats, err := client.RecentChats(context.Background())
	if err != nil {
		t.Fatalf("RecentChats() error: %v", err)
	}
	want := []Chat{{7, "Alice Wu"}, {9, "@example_user"}}
	if fmt.Sprint(chats) != fmt.Sprint(want) {
		t.Errorf("RecentChats() = %v, want %v", chats, want)
	}
}

func TestReadOnlyCallsRedactFailures(t *testing.T) {
	// Transport errors carry the token-bearing URL; API conflicts must be classified without it.
	const token = "1234:SECRET_TOKEN"
	cases := map[string]func(*http.Request) (*http.Response, error){
		"transport": func(request *http.Request) (*http.Response, error) {
			return nil, &url.Error{Op: "Post", URL: request.URL.String(), Err: errors.New("dial failed")}
		},
		"conflict": func(*http.Request) (*http.Response, error) {
			return response(http.StatusConflict, `{"ok":false,"error_code":409,"description":"webhook 1234:SECRET_TOKEN"}`), nil
		},
	}
	for name, transport := range cases {
		t.Run(name, func(t *testing.T) {
			client, err := NewBot(token, &http.Client{Transport: roundTripFunc(transport)})
			if err != nil {
				t.Fatalf("create client: %v", err)
			}
			_, meErr := client.Me(context.Background())
			_, chatsErr := client.RecentChats(context.Background())
			for _, err := range []error{meErr, chatsErr} {
				if err == nil || strings.Contains(err.Error(), "SECRET_TOKEN") {
					t.Errorf("unsafe or missing error: %v", err)
				}
			}
			var failure *Error
			if name == "conflict" && (!errors.As(chatsErr, &failure) || failure.Code != http.StatusConflict) {
				t.Errorf("conflict code not preserved: %v", chatsErr)
			}
		})
	}
}

// fakeAPI answers Bot API methods from handlers and records the requests.
type fakeAPI struct {
	mu       sync.Mutex
	requests []string
	handlers map[string]func(body map[string]json.RawMessage) string
	// date is the Date header of every answer, unless it is zero.
	date time.Time
}

func (f *fakeAPI) bot(t *testing.T) *Bot {
	t.Helper()
	bot, err := NewBot("1234:FAKE_TOKEN", &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		method := request.URL.Path[strings.LastIndex(request.URL.Path, "/")+1:]
		data, _ := io.ReadAll(request.Body)
		var body map[string]json.RawMessage
		_ = json.Unmarshal(data, &body)
		f.mu.Lock()
		f.requests = append(f.requests, method+" "+string(data))
		handler := f.handlers[method]
		f.mu.Unlock()
		if handler == nil {
			return response(http.StatusOK, `{"ok":true,"result":true}`), nil
		}
		answer := response(http.StatusOK, handler(body))
		if !f.date.IsZero() {
			answer.Header = http.Header{"Date": {f.date.UTC().Format(http.TimeFormat)}}
		}
		return answer, nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	return bot
}

func (f *fakeAPI) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

func TestSendMarkup(t *testing.T) {
	api := &fakeAPI{handlers: map[string]func(map[string]json.RawMessage) string{
		"sendMessage": func(map[string]json.RawMessage) string { return `{"ok":true,"result":{"message_id":7}}` },
	}}
	bot := api.bot(t)
	keyboard := Keyboard{{{Text: "Call back", Data: ActionCall}}}
	if id, err := bot.Send(context.Background(), "700000001", "hi", keyboard); err != nil || id != 7 {
		t.Fatalf("Send = %d, %v", id, err)
	}
	if _, err := bot.Prompt(context.Background(), "700000001", "text?"); err != nil {
		t.Fatal(err)
	}
	if err := bot.Edit(context.Background(), "700000001", 7, "delivered", nil); err != nil {
		t.Fatal(err)
	}
	if err := bot.Edit(context.Background(), "700000001", 8, "settled", CancelButton("en", "1")); err != nil {
		t.Fatal(err)
	}
	if err := bot.ClearKeyboard(context.Background(), "700000001", 7); err != nil {
		t.Fatal(err)
	}
	if err := bot.Answer(context.Background(), "press-1", "Calling you"); err != nil {
		t.Fatal(err)
	}
	if err := bot.SetCommands(context.Background(), []Command{{Name: "call", Description: "Call a number"}}); err != nil {
		t.Fatal(err)
	}
	requests := strings.Join(api.sent(), "\n")
	for _, want := range []string{
		`"reply_markup":{"inline_keyboard":[[{"text":"Call back","callback_data":"call"}]]}`,
		`"reply_markup":{"force_reply":true}`,
		`editMessageText {"chat_id":"700000001","message_id":7,"text":"delivered"}`,
		`"text":"settled","reply_markup":{"inline_keyboard":[[{"text":"Cancel","callback_data":"decline:1"}]]}`,
		`editMessageReplyMarkup {"chat_id":"700000001","message_id":7,"reply_markup":{"inline_keyboard":[]}}`,
		`answerCallbackQuery {"callback_query_id":"press-1","text":"Calling you"}`,
		`setMyCommands {"commands":[{"command":"call","description":"Call a number"}]}`,
	} {
		if !strings.Contains(requests, want) {
			t.Errorf("requests lack %s:\n%s", want, requests)
		}
	}
	// A message without buttons sends no markup at all.
	if _, err := bot.Send(context.Background(), "700000001", "plain", nil); err != nil {
		t.Fatal(err)
	}
	if last := api.sent()[len(api.sent())-1]; strings.Contains(last, "reply_markup") {
		t.Fatalf("plain message has markup: %s", last)
	}
}

func TestPoll(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	fresh, stale := now.Unix()-5, now.Unix()-120
	const bob = `{"id":700000001,"is_bot":false}`
	const private = `{"id":700000001,"type":"private"}`
	message := func(id int64, date int64, extra string) string {
		return fmt.Sprintf(`{"update_id":%d,"message":{"message_id":%d,"from":%s,"chat":%s,"date":%d%s}}`,
			id, id, bob, private, date, extra)
	}
	press := func(id int64, data string) string {
		return fmt.Sprintf(`{"update_id":%d,"callback_query":{"id":"p%d","from":%s,"data":%q,`+
			`"message":{"message_id":9,"chat":%s,"date":%d,"text":"SMS\nFrom: +6591234567"}}}`, id, id, bob, data, private, fresh)
	}
	batches := []string{
		// What waited before Poll started: a stale command and a press are dropped.
		message(1, stale, `,"text":"/call 123"`) + "," + press(2, "call") + "," + message(3, fresh, `,"text":"/hangup"`),
		// Then everything new from private chats.
		press(4, "sms") + "," +
			message(5, fresh, `,"contact":{"phone_number":"+65 9123 4567"}`) + "," +
			message(6, fresh, `,"text":"On my way","reply_to_message":{"message_id":8,"from":{"id":1,"is_bot":true},"chat":`+private+`,"date":1,"text":"SMS\nFrom: +6591234567"}`) + "," +
			message(7, fresh, `,"text":"mine","reply_to_message":{"message_id":3,"from":`+bob+`,"chat":`+private+`,"date":1,"text":"From: 1"}`) + "," +
			`{"update_id":8,"message":{"message_id":8,"from":` + bob + `,"chat":{"id":-5,"type":"group"},"date":` + fmt.Sprint(fresh) + `,"text":"/call 1"}}`,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var offsets []string
	api := &fakeAPI{handlers: map[string]func(map[string]json.RawMessage) string{
		"getUpdates": func(body map[string]json.RawMessage) string {
			offsets = append(offsets, string(body["offset"])+"/"+string(body["timeout"]))
			if len(batches) == 0 {
				cancel()
				return `{"ok":true,"result":[]}`
			}
			batch := batches[0]
			batches = batches[1:]
			return `{"ok":true,"result":[` + batch + `]}`
		},
	}}
	bot := api.bot(t)
	bot.now = func() time.Time { return now }
	var got []string
	err := bot.Poll(ctx, slog.New(slog.DiscardHandler), func(_ context.Context, m Incoming) {
		got = append(got, fmt.Sprintf("message %d %q %q %q", m.From, m.Text, m.Contact, m.Replied))
	}, func(_ context.Context, p Press) {
		got = append(got, fmt.Sprintf("press %d %s %s %d %q", p.From, p.ID, p.Data, p.MessageID, p.Message))
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`message 700000001 "/hangup" "" ""`,
		`press 700000001 p4 sms 9 "SMS\nFrom: +6591234567"`,
		`message 700000001 "" "+65 9123 4567" ""`,
		`message 700000001 "On my way" "" "SMS\nFrom: +6591234567"`,
		`message 700000001 "mine" "" ""`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got:\n%s", strings.Join(got, "\n"))
	}
	// The first request does not wait; later ones confirm what came before.
	if strings.Join(offsets[:3], " ") != "/0 4/25 9/25" {
		t.Fatalf("offsets %v", offsets)
	}
}

// failedPoll is a batch that is an error instead.
const failedPoll = "error"

// pollBatches has a bot poll the batches, one per request, and returns the texts and press IDs
// it acted on. before, when set, runs as each request arrives.
func pollBatches(t *testing.T, api *fakeAPI, now func() time.Time, before func(), batches ...string) string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	api.handlers = map[string]func(map[string]json.RawMessage) string{
		"getUpdates": func(body map[string]json.RawMessage) string {
			if before != nil {
				before()
			}
			if string(body["limit"]) != "10" {
				t.Errorf("limit %s", body["limit"])
			}
			if len(batches) == 0 {
				cancel()
				return `{"ok":true,"result":[]}`
			}
			batch := batches[0]
			batches = batches[1:]
			if batch == failedPoll {
				return `{"ok":false,"error_code":500}`
			}
			return `{"ok":true,"result":[` + batch + `]}`
		},
	}
	bot := api.bot(t)
	bot.now, bot.retry = now, time.Millisecond
	var got []string
	if err := bot.Poll(ctx, slog.New(slog.DiscardHandler), func(_ context.Context, m Incoming) { got = append(got, m.Text) },
		func(_ context.Context, p Press) { got = append(got, p.ID) }); err != nil {
		t.Fatal(err)
	}
	return strings.Join(got, " ")
}

func testMessage(id int, date time.Time, text string) string {
	return fmt.Sprintf(`{"update_id":%d,"message":{"message_id":1,"from":{"id":5},"chat":{"id":5,"type":"private"},"date":%d,"text":%q}}`,
		id, date.Unix(), text)
}

func testPress(id int) string {
	return fmt.Sprintf(`{"update_id":%d,"callback_query":{"id":"p%d","from":{"id":5},"data":"call",`+
		`"message":{"message_id":1,"chat":{"id":5,"type":"private"},"date":1,"text":"x"}}}`, id, id)
}

func TestAgeCountsFromTelegramsClock(t *testing.T) {
	// The box was off for hours and its clock still shows when that began, before both messages.
	sent := time.Unix(1_800_000_000, 0)
	slow := func() time.Time { return sent.Add(-4 * time.Hour) }
	if got := pollBatches(t, &fakeAPI{date: sent}, slow, nil,
		testMessage(1, sent.Add(-3*time.Hour), "old")+","+testMessage(2, sent.Add(-5*time.Second), "new")); got != "new" {
		t.Fatalf("acted on %q", got)
	}
}

func TestPressesThatWaitedAreDropped(t *testing.T) {
	// What waited can fill several batches.
	at := time.Unix(1_800_000_000, 0)
	now := func() time.Time { return at }
	full := make([]string, updatesLimit)
	for i := range full {
		full[i] = testPress(i + 1)
	}
	api := &fakeAPI{}
	if got := pollBatches(t, api, now, nil, strings.Join(full, ","), testPress(20), testPress(21)); got != "p21" {
		t.Fatalf("after the start: acted on %q", got)
	}
	if holds := pollHolds(api); holds != "0 0 25 25" {
		t.Fatalf("after the start: held requests open for %s seconds", holds)
	}

	// Two minutes without an answer have the same effect, for one batch.
	requests := 0
	outage := func() {
		if requests++; requests == 3 {
			at = at.Add(2 * time.Minute)
		}
	}
	api = &fakeAPI{}
	if got := pollBatches(t, api, now, outage, "", failedPoll, testPress(2), testPress(3)); got != "p3" {
		t.Fatalf("after an outage: acted on %q", got)
	}

	// What waited is asked for by itself, so that a press made since is not taken for it.
	if holds := pollHolds(api); holds != "0 25 0 25 25" {
		t.Fatalf("after an outage: held requests open for %s seconds", holds)
	}
}

// pollHolds lists for how long each request asked Telegram to wait for updates.
func pollHolds(api *fakeAPI) string {
	var holds []string
	for _, request := range api.sent() {
		_, rest, _ := strings.Cut(request, `"timeout":`)
		hold, _, _ := strings.Cut(rest, ",")
		holds = append(holds, hold)
	}
	return strings.Join(holds, " ")
}

func TestASilentConnectionIsReplaced(t *testing.T) {
	// The API is behind a relay that can go silent on its open connections and still take new ones.
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("request over %s", r.Proto)
		}
		fmt.Fprint(w, `{"ok":true,"result":{"message_id":1}}`)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	var silent atomic.Pointer[chan struct{}]
	first := make(chan struct{})
	silent.Store(&first)
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
		return &relayedConn{Conn: conn, silent: *silent.Load()}, err
	}

	// Requests are tried again as the delivery loop and the poll do.
	transport := newTransport(100 * time.Millisecond)
	transport.DialContext, transport.TLSClientConfig = dial, server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	transport.TLSClientConfig.ServerName = "example.com"
	defer transport.CloseIdleConnections()
	bot, err := NewBot("1234:FAKE_TOKEN", &http.Client{Transport: transport, Timeout: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bot.Send(context.Background(), "5", "before", nil); err != nil {
		t.Fatal(err)
	}
	second := make(chan struct{})
	silent.Store(&second)
	close(first)
	for deadline := time.Now().Add(3 * time.Second); ; {
		_, err := bot.Send(context.Background(), "5", "after", nil)
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("still on the silent connection: %v", err)
		}
	}
}

// relayedConn passes nothing on in either direction once silent is closed, and reports no error.
type relayedConn struct {
	net.Conn
	silent chan struct{}
}

func (c *relayedConn) Write(data []byte) (int, error) {
	select {
	case <-c.silent:
		return len(data), nil
	default:
		return c.Conn.Write(data)
	}
}

func TestPollStopsOnRejectedToken(t *testing.T) {
	bot, err := NewBot("1234:FAKE_TOKEN", &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return response(http.StatusUnauthorized, `{"ok":false,"error_code":401,"description":"Unauthorized"}`), nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	err = bot.Poll(context.Background(), slog.New(slog.DiscardHandler), func(context.Context, Incoming) {}, func(context.Context, Press) {})
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != http.StatusUnauthorized {
		t.Fatalf("got %v", err)
	}
}

func TestPollReportsFailuresOncePerChange(t *testing.T) {
	// Another consumer of the bot's updates answers 409 until it goes away, then comes back.
	const conflict = `{"ok":false,"error_code":409,"description":"Conflict"}`
	const ok = `{"ok":true,"result":[]}`
	replies := []string{conflict, conflict, ok, ok, conflict}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	api := &fakeAPI{handlers: map[string]func(map[string]json.RawMessage) string{
		"getUpdates": func(map[string]json.RawMessage) string {
			if len(replies) == 0 {
				cancel()
				return ok
			}
			reply := replies[0]
			replies = replies[1:]
			return reply
		},
	}}
	bot := api.bot(t)
	bot.retry = time.Millisecond
	var logs strings.Builder
	err := bot.Poll(ctx, slog.New(slog.NewTextHandler(&logs, nil)), func(context.Context, Incoming) {},
		func(context.Context, Press) {})
	if err != nil {
		t.Fatal(err)
	}

	// Each change of state is one line: failing, working, failing again.
	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	if len(lines) != 3 || !strings.Contains(lines[0], "webhook") || !strings.Contains(lines[0], "code=409") ||
		!strings.Contains(lines[1], "working again") || !strings.Contains(lines[2], "webhook") {
		t.Fatalf("logs:\n%s", logs.String())
	}
}
