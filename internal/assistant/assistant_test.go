package assistant

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/samuelncui/djisimbox/internal/agent"
)

var rules = Brief{Rules: "rules", Voice: "voice", Language: "zh-CN"}

// server plays Gemini: it accepts the setup and then does as script says.
func server(t *testing.T, script func(send func(string), receive func() map[string]any)) (Client, chan map[string]any) {
	t.Helper()
	setups := make(chan map[string]any, 1)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		receive := func() map[string]any {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return nil
			}
			var m map[string]any
			if err := json.Unmarshal(data, &m); err != nil {
				t.Error(err)
			}
			return m
		}
		setup := receive()
		setup["key"] = r.Header.Get("X-Goog-Api-Key")
		setups <- setup
		// Gemini sends JSON in binary messages.
		script(func(m string) { _ = conn.Write(r.Context(), websocket.MessageBinary, []byte(m)) }, receive)
	}))
	t.Cleanup(s.Close)
	return Client{Key: "test-key", url: "ws" + strings.TrimPrefix(s.URL, "http")}, setups
}

func collect(t *testing.T, talk *Talk) []any {
	t.Helper()
	var events []any
	for {
		select {
		case e, ok := <-talk.Events():
			if !ok {
				return events
			}
			events = append(events, e)
		case <-time.After(5 * time.Second):
			t.Fatalf("no end after %v", events)
		}
	}
}

func TestSetup(t *testing.T) {
	client, setups := server(t, func(send func(string), receive func() map[string]any) {
		send(`{"setupComplete":{}}`)
		receive()
	})
	talk, err := client.Start(context.Background(), Brief{Rules: "THE OWNER'S RULES", Voice: "voice", Language: "zh-CN"})
	if err != nil {
		t.Fatal(err)
	}
	defer talk.Close()

	// The rules follow the program's own, which hold for any of them, and the voice has its language.
	got := <-setups
	setup := got["setup"].(map[string]any)
	system := setup["systemInstruction"].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.HasPrefix(system, "你在电话里替机主接听来电") || !strings.HasSuffix(system, "\nTHE OWNER'S RULES") {
		t.Errorf("instructions %q", system)
	}
	speech, _ := json.Marshal(setup["generationConfig"])
	if want := `{"responseModalities":["AUDIO"],"speechConfig":{"languageCode":"zh-CN","voiceConfig":{"voice":"voice"}}}`; string(speech) != want {
		t.Errorf("speech %s", speech)
	}
	if got["key"] != "test-key" {
		t.Errorf("key %q", got["key"])
	}

	// Two signals are all the model can use.
	tools := setup["tools"].([]any)
	declared := tools[0].(map[string]any)
	functions := declared["functionDeclarations"].([]any)
	if len(tools) != 1 || len(declared) != 1 || len(functions) != 2 {
		t.Errorf("tools %v", tools)
	}
}

func TestEvents(t *testing.T) {
	loud := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("\x00\x20", 2400)))
	answers := make(chan map[string]any, 3)
	client, _ := server(t, func(send func(string), receive func() map[string]any) {
		send(`{"setupComplete":{}}`)
		send(`{"voiceActivity":{"type":"ACTIVITY_START","audioOffset":"0.3s"}}`)
		send(`{"voiceActivity":{"type":"ACTIVITY_END"},"serverContent":{"inputTranscription":{"text":"找他"}}}`)
		send(`{"toolCall":{"functionCalls":[{"id":"1","name":"transfer_to_owner","args":{"caller":"司机","stated":"只说要找他或让他接电话，还没问","purpose":"没说"}}]}}`)
		answers <- receive()
		send(`{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"data":"` + loud + `","mimeType":"audio/pcm;rate=24000"}}]},"outputTranscription":{"text":"什么事？"}}}`)
		send(`{"serverContent":{"turnComplete":true},"usageMetadata":{"promptTokensDetails":[{"modality":"TEXT","tokenCount":90},{"modality":"AUDIO","tokenCount":70}],"responseTokensDetails":[{"modality":"AUDIO","tokenCount":19}],"thoughtsTokenCount":5}}`)
		send(`{"toolCall":{"functionCalls":[{"id":"2","name":"transfer_to_owner","args":{"caller":"司机","stated":"说了具体的事","purpose":"落了包"}}]}}`)
		answers <- receive()
		send(`{"serverContent":{"interrupted":true}}`)
		send(`{"toolCall":{"functionCalls":[{"id":"3","name":"end_call","args":{"summary":"推销"}}]}}`)
		answers <- receive()
	})
	talk, err := client.Start(context.Background(), rules)
	if err != nil {
		t.Fatal(err)
	}
	events := collect(t, talk)

	// A transfer without a purpose is answered with the question to ask, and goes no further.
	speech := Speech(nil)
	for i, e := range events {
		if s, ok := e.(Speech); ok {
			speech, events[i] = s, Speech(nil)
		}
	}
	want := []any{Talking(true), Talking(false), Heard("找他"), Said("什么事？"), Speech(nil), TurnEnd{},
		Transfer{Caller: "司机", Purpose: "落了包"}, Interrupted{}, Goodbye{Summary: "推销"}}
	if !reflect.DeepEqual(events, want) {
		t.Errorf("events %#v", events)
	}
	for i, text := range []string{chinese.askFirst, chinese.connecting, chinese.hangingUp} {
		answer, _ := json.Marshal((<-answers)["toolResponse"])
		if !strings.Contains(string(answer), text) || !strings.Contains(string(answer), `"id":"`+string(rune('1'+i))+`"`) {
			t.Errorf("answer %d is %s", i+1, answer)
		}
	}
	if len(speech) < 700 || speech[len(speech)/2] != 0x2000 {
		t.Errorf("%d samples of speech", len(speech))
	}

	// The connection ended without being closed here, which is a failure.
	usage, err := talk.Result()
	if usage != (Usage{TextIn: 90, AudioIn: 70, AudioOut: 19, TextOut: 5}) || err == nil {
		t.Errorf("usage %+v, error %v", usage, err)
	}
	talk.Close()
}

func TestGoodbyeWithoutTheSignal(t *testing.T) {
	client, _ := server(t, func(send func(string), receive func() map[string]any) {
		send(`{"setupComplete":{}}`)
		send(`{"serverContent":{"outputTranscription":{"text":"不需要，"}}}`)
		send(`{"serverContent":{"turnComplete":true}}`)
		send(`{"serverContent":{"outputTranscription":{"text":"谢谢，再"}}}`)
		send(`{"serverContent":{"outputTranscription":{"text":"见。"},"turnComplete":true}}`)
		send(`{"toolCall":{"functionCalls":[{"id":"1","name":"end_call","args":{"summary":"sum"}}]}}`)
		receive()
		send(`{"serverContent":{"outputTranscription":{"text":"Goodbye."},"turnComplete":true}}`)
		send(`{"serverContent":{"outputTranscription":{"text":"Goodbye."},"turnComplete":true}}`)
	})
	talk, err := client.Start(context.Background(), rules)
	if err != nil {
		t.Fatal(err)
	}
	defer talk.Close()

	// It counts before the end of its turn, once with the signal, and again later on.
	want := []any{Said("不需要，"), TurnEnd{}, Said("谢谢，再"), Said("见。"), Goodbye{}, TurnEnd{},
		Goodbye{Summary: "sum"}, Said("Goodbye."), TurnEnd{}, Said("Goodbye."), Goodbye{}, TurnEnd{}}
	if events := collect(t, talk); !reflect.DeepEqual(events, want) {
		t.Errorf("events %#v", events)
	}
}

func TestWhatGoesToTheModel(t *testing.T) {
	got := make(chan map[string]any, 3)
	client, _ := server(t, func(send func(string), receive func() map[string]any) {
		send(`{"setupComplete":{}}`)
		for range 3 {
			got <- receive()
		}
		receive()
	})
	talk, err := client.Start(context.Background(), rules)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(talk.Hear([]int16{1, -2}), talk.Pause(), talk.Tell(OwnerMissed)); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`{"realtimeInput":{"audio":{"data":"AQD+/w==","mimeType":"audio/pcm;rate=8000"}}}`,
		`{"realtimeInput":{"audioStreamEnd":true}}`, `{"realtimeInput":{"text":"` + chinese.notices[OwnerMissed] + `"}}`} {
		if m, _ := json.Marshal(<-got); string(m) != want {
			t.Errorf("sent %s, want %s", m, want)
		}
	}

	// Closing is not a failure, and nothing is left running.
	talk.Close()
	if _, err := talk.Result(); err != nil {
		t.Error(err)
	}
}

func TestStartFails(t *testing.T) {
	// A refused key closes the connection, and the error does not carry the key.
	client, _ := server(t, func(func(string), func() map[string]any) {})
	if _, err := client.Start(context.Background(), rules); err == nil || strings.Contains(err.Error(), "test-key") {
		t.Errorf("error %v", err)
	}

	// Without an answer it gives up with the caller.
	client, _ = server(t, func(_ func(string), receive func() map[string]any) { receive() })
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := client.Start(ctx, rules); err == nil {
		t.Error("started without an answer")
	}
}

func TestPhrasesAreComplete(t *testing.T) {
	for _, language := range []string{"zh-CN", "ZH-Hant", "en-US", "de-DE"} {
		for _, out := range []bool{false, true} {
			v := reflect.ValueOf(phrasesFor(language, out))
			for i := range v.NumField() {
				// Who is called does not have to say what it is about, and nobody who calls is a menu.
				name := v.Type().Field(i).Name
				unused := !out && (name == "pressKeys" || name == "keys" || name == "pressed" || name == "callee")
				if field := v.Field(i); field.Kind() == reflect.String && field.String() == "" && !unused {
					t.Errorf("%s, outgoing %v, has no %s", language, out, name)
				}
			}
			for n, text := range phrasesFor(language, out).guide {
				if out && text == "" {
					t.Errorf("%s has no heading %d", language, n)
				}
			}
			for n, text := range phrasesFor(language, out).notices {
				if text == "" {
					t.Errorf("%s, outgoing %v, has no notice %d", language, out, n)
				}
			}
		}
	}
}

func TestAnOutgoingCallHasATask(t *testing.T) {
	answers := make(chan map[string]any, 2)
	client, setups := server(t, func(send func(string), receive func() map[string]any) {
		send(`{"setupComplete":{}}`)
		send(`{"toolCall":{"functionCalls":[{"id":"1","name":"press_keys","args":{"keys":"1#"}}]}}`)
		answers <- receive()
		send(`{"toolCall":{"functionCalls":[{"id":"2","name":"transfer_to_owner","args":{"purpose":"要本人确认"}}]}}`)
		answers <- receive()
	})
	talk, err := client.Start(context.Background(), Brief{Callee: "诊所", Guide: &agent.Guide{ForWhom: "李女士", Goal: "洗牙",
		MaySay: "老病人", MayAgree: "周三", Branches: []agent.Branch{{If: "满了", Then: "改天"}, {If: "要押金", Then: "不付"}}}, Voice: "voice", Language: "zh-CN", Owner: "en"})
	if err != nil {
		t.Fatal(err)
	}
	defer talk.Close()

	// The model hears that it calls someone, and has keys to press.
	setup := (<-setups)["setup"].(map[string]any)
	system := setup["systemInstruction"].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.HasPrefix(system, "你替机主打一通电话") || !strings.HasSuffix(system, "\n打给谁：诊所\n替谁打：李女士\n要办的事：洗牙\n可以告诉对方的：老病人\n可以答应和不能答应的：周三\n遇到这些情况就这样做：\n- 满了 → 改天\n- 要押金 → 不付") {
		t.Errorf("instructions %q", system)
	}
	if functions := setup["tools"].([]any)[0].(map[string]any)["functionDeclarations"].([]any); len(functions) != 3 {
		t.Errorf("functions %v", functions)
	} else {
		for _, function := range functions[:2] {
			if data, _ := json.Marshal(function); !strings.Contains(string(data), "Write this in English") {
				t.Errorf("the owner may not be able to read what the AI writes for them: %s", data)
			}
		}
	}

	// Who is called need not say who they are or what they want for a transfer.
	if events, want := collect(t, talk), []any{Keys("1#"), Transfer{Purpose: "要本人确认"}}; !reflect.DeepEqual(events, want) {
		t.Errorf("events %#v", events)
	}
	for _, text := range []string{chineseOutgoing.pressed, chineseOutgoing.connecting} {
		if answer, _ := json.Marshal(<-answers); !strings.Contains(string(answer), text) {
			t.Errorf("answered %s", answer)
		}
	}
}

func TestResampler(t *testing.T) {
	level := func(hertz float64) float64 {
		// Pieces of any size sound the same as one.
		var pcm, out []int16
		for i := range speechRate {
			pcm = append(pcm, int16(10000*math.Sin(2*math.Pi*hertz*float64(i)/speechRate)))
		}
		var r resampler
		for i := 0; i < len(pcm); i += 1001 {
			out = append(out, r.convert(pcm[i:min(i+1001, len(pcm))])...)
		}
		var whole resampler
		if !reflect.DeepEqual(out, whole.convert(pcm)) {
			t.Errorf("%v Hz: pieces differ from the whole", hertz)
		}
		if len(out) < 7950 || len(out) > 8000 {
			t.Errorf("%d samples for one second", len(out))
		}
		sum := 0.0
		for _, s := range out {
			sum += float64(s) * float64(s)
		}
		return math.Sqrt(2*sum/float64(len(out))) / 10000
	}
	if got := level(1000); got < 0.98 || got > 1.02 {
		t.Errorf("1000 Hz at %v", got)
	}
	if got := level(5000); got > 0.01 {
		t.Errorf("5000 Hz, which would turn into 3000 Hz, at %v", got)
	}
}
