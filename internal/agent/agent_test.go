package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// fakeCalls is a service with one SIM, whose call is over when asked with a wait.
type fakeCalls struct {
	task  Task
	waits []time.Duration
	ended string
}

func (f *fakeCalls) SIMs(context.Context) ([]SIM, error) {
	return []SIM{{SIM: "work", Number: "+6581234567", CanCall: true}}, nil
}

func (f *fakeCalls) Place(_ context.Context, task Task) (Call, error) {
	f.task = task
	if task.Number == "995" {
		return Call{}, errors.New("emergency numbers are refused")
	}
	return Call{ID: "A/1", State: Calling}, nil
}

func (f *fakeCalls) Call(_ context.Context, id string, wait time.Duration) (Call, error) {
	f.waits = append(f.waits, wait)
	if id != "A/1" {
		return Call{}, errors.New("there is no such call")
	}
	if wait == 0 {
		return Call{ID: id, State: Talking, Conversation: []Line{{Speaker: SpeakerCallee, Text: "喂"}}}, nil
	}
	return Call{ID: id, State: Ended, Outcome: Answered, Summary: "Booked", Seconds: 40}, nil
}

func (f *fakeCalls) End(_ context.Context, id string) (Call, error) {
	f.ended = id
	return Call{ID: id, State: Ended, Outcome: Withdrawn}, nil
}

var token = strings.Repeat("0123456789abcdef", 2)

// bearer adds a token to every request, as agents do.
type bearer string

func (b bearer) RoundTrip(request *http.Request) (*http.Response, error) {
	request = request.Clone(request.Context())
	request.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(request)
}

// dial connects an agent that has a token to an address.
func dial(address, token string) (*mcp.ClientSession, error) {
	return mcp.NewClient(&mcp.Implementation{Name: "agent", Version: "1"}, nil).Connect(context.Background(),
		&mcp.StreamableClientTransport{Endpoint: address, HTTPClient: &http.Client{Transport: bearer(token)}}, nil)
}

// connect has an agent use calls.
func connect(t *testing.T, calls Calls) *mcp.ClientSession {
	t.Helper()
	service := httptest.NewServer(Handler(calls, token, "test"))
	t.Cleanup(service.Close)
	session, err := dial(service.URL, token)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// use calls a tool and returns what the agent reads, and whether that is an error.
func use(t *testing.T, session *mcp.ClientSession, tool string, arguments map[string]any) (string, bool) {
	t.Helper()
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: arguments})
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	return result.Content[0].(*mcp.TextContent).Text, result.IsError
}

func TestAnAgentMakesACall(t *testing.T) {
	calls := &fakeCalls{}
	session := connect(t, calls)
	tools, err := session.ListTools(context.Background(), nil)
	if err != nil || len(tools.Tools) != 4 {
		t.Fatalf("tools %v, error %v", tools, err)
	}

	// Everything that the agent says arrives, and what the service answers comes back.
	if text, failed := use(t, session, "list_sims", nil); failed || !strings.Contains(text, `"sim":"work"`) {
		t.Errorf("SIMs %s", text)
	}
	task := Task{SIM: "work", Number: "+6591234567", Callee: "诊所", Language: "zh-CN", MaxMinutes: 7,
		Guide: Guide{"李女士", "约时间\n周三", "姓名", "三点以后", []Branch{{"周三满了", "问别的日子"}, {"要证件号", "到时候带去"}}},
		At:    time.Date(2027, 3, 1, 10, 0, 0, 0, time.FixedZone("", 8*3600))}
	arguments := map[string]any{}
	data, _ := json.Marshal(task)
	if err := json.Unmarshal(data, &arguments); err != nil {
		t.Fatal(err)
	}
	if text, failed := use(t, session, "place_call", arguments); failed || !calls.task.At.Equal(task.At) || !sameButTime(calls.task, task) || !strings.Contains(text, `"state":"calling"`) {
		t.Errorf("call %s for %+v", text, calls.task)
	}
	if text, _ := use(t, session, "get_call", map[string]any{"id": "A/1"}); !strings.Contains(text, "喂") {
		t.Errorf("call %s", text)
	}
	if text, _ := use(t, session, "get_call", map[string]any{"id": "A/1", "wait": true}); !strings.Contains(text, `"summary":"Booked"`) {
		t.Errorf("call %s", text)
	}
	if len(calls.waits) != 2 || calls.waits[0] != 0 || calls.waits[1] != toolWait {
		t.Errorf("waited %v", calls.waits)
	}
	if text, failed := use(t, session, "end_call", map[string]any{"id": "A/1"}); failed || calls.ended != "A/1" {
		t.Errorf("ended %q: %s", calls.ended, text)
	}
}

func TestAnAgentReadsWhyNot(t *testing.T) {
	session := connect(t, &fakeCalls{})
	if text, failed := use(t, session, "place_call", map[string]any{"number": "995", "callee": "x", "language": "en-US",
		"guide": map[string]any{"for_whom": "x", "goal": "x", "may_say": "x", "may_agree": "x", "branches": []any{map[string]any{"if": "x", "then": "x"}}}}); !failed || text != "emergency numbers are refused" {
		t.Errorf("refused with %q", text)
	}
	if text, failed := use(t, session, "get_call", map[string]any{"id": "../sims"}); !failed || text != "there is no such call" {
		t.Errorf("refused with %q", text)
	}
	if text, failed := use(t, session, "place_call", map[string]any{"number": "+6591234567", "callee": "x", "language": "en-US",
		"guide": map[string]any{"goal": "x"}}); !failed || !strings.Contains(text, "for_whom") {
		t.Errorf("a guide with one part was accepted: %q", text)
	}
}

// sameButTime compares tasks whose times may be written in different zones.
func sameButTime(a, b Task) bool {
	a.At, b.At = time.Time{}, time.Time{}
	return reflect.DeepEqual(a, b)
}

func TestOnlyWhoKnowsTheTokenIsServed(t *testing.T) {
	calls := &fakeCalls{}
	service := httptest.NewServer(Handler(calls, token, "test"))
	defer service.Close()
	for _, wrong := range []string{"", token[1:], token + "0"} {
		if session, err := dial(service.URL, wrong); err == nil {
			session.Close()
			t.Errorf("the token %q was accepted", wrong)
		}
	}

	// Without one, as from a web page that the owner has open, nothing happens.
	response, err := http.Post(service.URL, "application/json", strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"end_call","arguments":{"id":"A/1"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized || calls.ended != "" {
		t.Errorf("status %d, ended %q", response.StatusCode, calls.ended)
	}
}

func TestAnAgentGoesOnAfterARestart(t *testing.T) {
	// The program starts again at the same address while the agent is connected.
	var service http.Handler = Handler(&fakeCalls{}, token, "test")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { service.ServeHTTP(w, r) }))
	defer server.Close()
	session, err := dial(server.URL, token)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	use(t, session, "list_sims", nil)
	service = Handler(&fakeCalls{}, token, "test")
	if text, failed := use(t, session, "list_sims", nil); failed || !strings.Contains(text, "work") {
		t.Errorf("after the restart: %s", text)
	}
}

func TestTheExamplesAreCompleteCalls(t *testing.T) {
	// An agent copies their form, so they have to be right. Some agents read no more than 2000 characters of a description.
	session := connect(t, &fakeCalls{})
	tools, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if len([]rune(tool.Description)) > 2000 {
			t.Errorf("the description of %s has %d characters", tool.Name, len([]rune(tool.Description)))
		}
	}
	found := 0
	for line := range strings.Lines(Examples) {
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var call map[string]any
		if err := json.Unmarshal([]byte(line), &call); err != nil {
			t.Fatal(err)
		}
		if text, failed := use(t, session, "place_call", call); failed {
			t.Errorf("example refused: %s", text)
		}
		found++
	}
	if found != 2 {
		t.Errorf("%d examples", found)
	}
}
