// Package assistant lets a Gemini Live model talk on a phone call: on an incoming one by rules its owner wrote, on an
// outgoing one to do a task. All the model can do besides talking is give a few signals, to transfer the call, to hang
// up and, on an outgoing call, to press keys; the caller of this package carries them out. Nothing else is within its
// reach, so nothing else can be talked out of it.
package assistant

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/samuelncui/djisimbox/internal/agent"
)

const (
	geminiURL = "wss://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent"
	model     = "models/gemini-live-1"

	// connectTimeout is far more than the usual second. The caller hears the call ring meanwhile, and nobody else
	// is told of it before.
	connectTimeout = 5 * time.Second
	// writeTimeout is far more than a write takes; one that lasts longer means that the connection is dead.
	writeTimeout = 5 * time.Second
	// maxMessage bounds a message from the model, which holds up to a few seconds of sound.
	maxMessage = 8 << 20
	// silenceMS is the pause after which the caller's turn is over. People pause for half a second and more within
	// a sentence, and the model then talks over them; at this length most of it is over before the answer comes.
	silenceMS = 800
)

// Events of a Talk.
type (
	// Speech is what the model says, as 8 kHz sound. It comes faster than it is spoken.
	Speech []int16
	// Said is the next piece of the model's words, and Heard the other party's words, once they have ended.
	Said  string
	Heard string
	// Talking tells when the other party starts and stops speaking.
	Talking bool
	// Interrupted means that the other party spoke over the model: the rest of its speech is not to be played.
	Interrupted struct{}
	// TurnEnd means that the model has said all it wanted to.
	TurnEnd struct{}
	// Transfer asks for the owner, once it is known what it is about and, on an incoming call, who the caller is.
	Transfer struct{ Caller, Purpose string }
	// Keys asks to press keys of the phone.
	Keys string
	// Goodbye asks to hang up after the current turn. It has no summary when the model only said it.
	Goodbye struct{ Summary string }
)

// Usage is how many tokens a call took, which is what Gemini charges for.
type Usage struct{ TextIn, AudioIn, TextOut, AudioOut int }

// Client starts conversations.
type Client struct {
	Key string
	// url is replaced by tests.
	url string
}

// Brief is what the model has to know for a call: the owner's Rules, in plain words, for one that comes in, and the Callee
// and a Guide for one that it makes.
type Brief struct {
	Rules  string
	Callee string
	Guide  *agent.Guide
	// Voice is a prebuilt voice of Gemini, and Language the BCP 47 tag it speaks natively. Without a language
	// the voices speak every language with an American accent, whatever the text says.
	Voice, Language string
	// Owner is the tag of the owner's language, for what they read of an outgoing call; empty for that of the call.
	Owner string
}

// Talk is one conversation. Its methods may be used from several goroutines.
type Talk struct {
	conn     *websocket.Conn
	words    phrases
	outgoing bool
	events   chan any
	closed   context.Context
	stop     context.CancelFunc
	reading  sync.WaitGroup

	// usage and err are set before events closes.
	usage Usage
	err   error
}

// Start connects a model for a call. ctx bounds only the connecting; Close ends the conversation.
func (c Client) Start(ctx context.Context, brief Brief) (*Talk, error) {
	// Connect; the key goes in a header, so that no error can quote it with the address.
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	url := geminiURL
	if c.url != "" {
		url = c.url
	}
	conn, response, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: http.Header{"X-Goog-Api-Key": {c.Key}}})
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		return nil, fmt.Errorf("connect to Gemini: %w", err)
	}
	conn.SetReadLimit(maxMessage)

	// Set the conversation up; Gemini refuses a bad key or setting by closing the connection.
	t := &Talk{conn: conn, words: phrasesFor(brief.Language, brief.Guide != nil), outgoing: brief.Guide != nil, events: make(chan any, 256)}
	t.closed, t.stop = context.WithCancel(context.Background())
	err = t.write(ctx, map[string]any{"setup": setup(t.words, brief)})
	var first message
	if err == nil {
		first, err = t.read(ctx)
	}
	if err == nil && first.SetupComplete == nil {
		err = errors.New("unexpected first message")
	}
	if err != nil {
		t.stop()
		_ = conn.CloseNow()
		return nil, fmt.Errorf("set up the Gemini conversation: %w", err)
	}
	t.reading.Go(t.receive)
	return t, nil
}

// object is a JSON object under construction.
type object = map[string]any

func setup(words phrases, brief Brief) object {
	// A signal is answered before the model goes on speaking, so it must be answered at once.
	signal := func(name, description string, required []string, properties object) object {
		return object{"name": name, "description": description, "behavior": "BLOCKING",
			"parameters": object{"type": "OBJECT", "properties": properties, "required": required}}
	}
	text := func(description string) object { return object{"type": "STRING", "description": description} }
	if brief.Guide != nil && brief.Owner != "" {
		words.summary += " " + writtenIn(brief.Owner)
		words.purpose += " " + writtenIn(brief.Owner)
	}

	// Whoever calls has to say what it is about; who is called knows less of it than the model.
	signals := []object{signal(hangUpSignal, words.hangUp, []string{"summary"}, object{"summary": text(words.summary)})}
	if brief.Guide != nil {
		signals = append(signals,
			signal(transferSignal, words.transfer, []string{"purpose"}, object{"purpose": text(words.purpose)}),
			signal(keysSignal, words.pressKeys, []string{"keys"}, object{"keys": text(words.keys)}))
	} else {
		signals = append(signals, signal(transferSignal, words.transfer, []string{"caller", "stated", "purpose"}, object{
			"caller": text(words.caller),
			"stated": object{"type": "STRING", "description": words.stated,
				"enum": []string{words.statedYes, words.statedExempt, words.statedRefused, words.unstated}},
			"purpose": text(words.purpose),
		}))
	}
	return object{
		"model": model,
		"generationConfig": object{"responseModalities": []string{"AUDIO"},
			"speechConfig": object{"languageCode": brief.Language, "voiceConfig": object{"voice": brief.Voice}}},
		"systemInstruction":        object{"parts": []object{{"text": words.frame + brief.text(words)}}},
		"inputAudioTranscription":  object{},
		"outputAudioTranscription": object{},
		"realtimeInputConfig":      object{"automaticActivityDetection": object{"silenceDurationMs": silenceMS, "prefixPaddingMs": 100}},
		"tools":                    []object{{"functionDeclarations": signals}},
	}
}

// text is what the model goes by, as it reads it.
func (b Brief) text(words phrases) string {
	if b.Guide == nil {
		return b.Rules
	}
	return words.callee + b.Callee + "\n" + b.Guide.Text(words.guide)
}

// The names of the signals.
const (
	transferSignal = "transfer_to_owner"
	hangUpSignal   = "end_call"
	keysSignal     = "press_keys"
)

// message is what this package reads of a message from Gemini.
type message struct {
	SetupComplete *struct{} `json:"setupComplete"`
	ServerContent struct {
		ModelTurn struct {
			Parts []struct {
				InlineData struct {
					Data string `json:"data"`
				} `json:"inlineData"`
			} `json:"parts"`
		} `json:"modelTurn"`
		InputTranscription  transcription `json:"inputTranscription"`
		OutputTranscription transcription `json:"outputTranscription"`
		Interrupted         bool          `json:"interrupted"`
		TurnComplete        bool          `json:"turnComplete"`
	} `json:"serverContent"`
	VoiceActivity struct {
		Type string `json:"type"`
	} `json:"voiceActivity"`
	ToolCall struct {
		FunctionCalls []struct {
			ID   string         `json:"id"`
			Name string         `json:"name"`
			Args map[string]any `json:"args"`
		} `json:"functionCalls"`
	} `json:"toolCall"`
	UsageMetadata struct {
		Prompt   []tokens `json:"promptTokensDetails"`
		Response []tokens `json:"responseTokensDetails"`
		Thoughts int      `json:"thoughtsTokenCount"`
	} `json:"usageMetadata"`
}

type transcription struct {
	Text string `json:"text"`
}

type tokens struct {
	Modality string `json:"modality"`
	Count    int    `json:"tokenCount"`
}

func (t *Talk) read(ctx context.Context) (message, error) {
	var m message
	_, data, err := t.conn.Read(ctx)
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return m, errors.New("a message from Gemini could not be read") // The error could quote the call.
	}
	return m, nil
}

func (t *Talk) write(ctx context.Context, m any) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	return t.conn.Write(ctx, websocket.MessageText, data)
}

// receive turns messages into events until the conversation ends.
func (t *Talk) receive() {
	defer close(t.events)
	var sound resampler
	var said strings.Builder
	signaled := false
	for {
		m, err := t.read(t.closed)
		if err != nil {
			t.fail(err)
			return
		}
		t.count(m)

		// What was said comes before the signals, and those before the end of the turn.
		content := m.ServerContent
		if m.VoiceActivity.Type != "" {
			t.emit(Talking(m.VoiceActivity.Type == "ACTIVITY_START"))
		}
		if content.InputTranscription.Text != "" {
			t.emit(Heard(content.InputTranscription.Text))
		}
		if content.OutputTranscription.Text != "" {
			said.WriteString(content.OutputTranscription.Text)
			t.emit(Said(content.OutputTranscription.Text))
		}
		for _, part := range content.ModelTurn.Parts {
			if speech := sound.convert(samples(part.InlineData.Data)); len(speech) > 0 {
				t.emit(Speech(speech))
			}
		}
		for _, call := range m.ToolCall.FunctionCalls {
			signaled = signaled || call.Name == hangUpSignal
			if err := t.signal(call.ID, call.Name, call.Args); err != nil {
				t.fail(err)
				return
			}
		}
		if content.Interrupted {
			sound = resampler{}
			said.Reset()
			t.emit(Interrupted{})
		}
		if content.TurnComplete {
			// The model now and then says goodbye without the signal, and would then wait for an answer.
			if !signaled && saysGoodbye(said.String()) {
				t.emit(Goodbye{})
			}
			signaled = false
			said.Reset()
			t.emit(TurnEnd{})
		}
	}
}

// fail keeps why the conversation ended, unless it was closed here.
func (t *Talk) fail(err error) {
	if t.closed.Err() == nil {
		t.err = fmt.Errorf("the Gemini conversation broke off: %w", err)
	}
}

// saysGoodbye knows the languages the program has phrases in; in others only the signal ends a call.
func saysGoodbye(text string) bool {
	text = strings.ToLower(text)
	return slices.ContainsFunc([]string{"再见", "再見", "拜拜", "goodbye", "bye-bye", "bye bye"}, func(word string) bool {
		return strings.Contains(text, word)
	})
}

// signal answers a signal of the model, which goes on speaking only then, and passes it on. A transfer of a caller
// whose purpose nobody has asked about yet is turned down here: the owner decides by it whether to take the call.
func (t *Talk) signal(id, name string, args map[string]any) error {
	text := func(name string) string {
		value, _ := args[name].(string)
		return value
	}
	var event any
	answer := t.words.connecting
	switch {
	case name == hangUpSignal:
		answer, event = t.words.hangingUp, Goodbye{Summary: text("summary")}
	case name == keysSignal:
		answer, event = t.words.pressed, Keys(text("keys"))
	case !t.outgoing && (text("stated") == t.words.unstated || text("caller") == ""):
		answer = t.words.askFirst
	default:
		event = Transfer{Caller: text("caller"), Purpose: text("purpose")}
	}
	if event != nil {
		t.emit(event)
	}
	return t.write(t.closed, object{"toolResponse": object{"functionResponses": []object{
		{"id": id, "name": name, "response": object{"result": answer}}}}})
}

func (t *Talk) emit(event any) {
	select {
	case t.events <- event:
	case <-t.closed.Done():
	}
}

func (t *Talk) count(m message) {
	for _, d := range m.UsageMetadata.Prompt {
		if d.Modality == "AUDIO" {
			t.usage.AudioIn += d.Count
		} else {
			t.usage.TextIn += d.Count
		}
	}
	for _, d := range m.UsageMetadata.Response {
		if d.Modality == "AUDIO" {
			t.usage.AudioOut += d.Count
		} else {
			t.usage.TextOut += d.Count
		}
	}
	t.usage.TextOut += m.UsageMetadata.Thoughts
}

// Events carries what happens, in order. It closes when the conversation has ended; Result then tells why.
func (t *Talk) Events() <-chan any { return t.events }

// Hear passes on the next 8 kHz sound of the other party.
func (t *Talk) Hear(pcm []int16) error {
	data := make([]byte, 0, 2*len(pcm))
	for _, s := range pcm {
		data = binary.LittleEndian.AppendUint16(data, uint16(s))
	}
	return t.realtime("audio", object{"data": base64.StdEncoding.EncodeToString(data), "mimeType": "audio/pcm;rate=8000"})
}

// Pause says that no sound follows for a while; the next Hear goes on.
func (t *Talk) Pause() error { return t.realtime("audioStreamEnd", true) }

// Tell passes a notice of the program to the model, which reacts to it at once.
func (t *Talk) Tell(n Notice) error { return t.realtime("text", t.words.notices[n]) }

func (t *Talk) realtime(kind string, value any) error {
	return t.write(t.closed, object{"realtimeInput": object{kind: value}})
}

// Close ends the conversation.
func (t *Talk) Close() {
	t.stop()
	_ = t.conn.CloseNow()
	t.reading.Wait()
}

// Result tells what the conversation took and, unless it was closed, why it ended. Call it after Events closed
// or after Close.
func (t *Talk) Result() (Usage, error) { return t.usage, t.err }

// samples reads base64 16-bit sound.
func samples(data string) []int16 {
	raw, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return nil
	}
	pcm := make([]int16, len(raw)/2)
	for i := range pcm {
		pcm[i] = int16(binary.LittleEndian.Uint16(raw[2*i:]))
	}
	return pcm
}
