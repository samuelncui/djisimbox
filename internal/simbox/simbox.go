// Package simbox is what the program can do with SIM cards, whatever their modems are and wherever they are plugged
// in: here or on another machine.
//
// A Box tells what is, and is told what to do. It tells of SIMs, calls and messages only: which modem has a SIM, how
// the sound of a call gets out of it and what has to be tidied up afterwards is the box's own affair.
package simbox

import (
	"context"
	"crypto/rand"
	"errors"
	"time"
)

// Box has the SIMs.
type Box interface {
	// Run serves until ctx ends, and tells w what happens. The other methods work while it runs.
	Run(ctx context.Context, w Watcher) error
	// Release says that a notice has been dealt with, so its original may be deleted. The box sees to it.
	Release(notice string)
	// Send sends an SMS, and returns once the network has taken it. What becomes of it is told by a notice.
	Send(ctx context.Context, sms SMS) error

	// Dial, Answer and HangUp only begin something; the state tells what comes of it. Dial places a call under the
	// ID that it was given, so that it can be hung up whether or not the result of Dial arrives.
	Dial(ctx context.Context, call Call) error
	Answer(ctx context.Context, call string) error
	// HangUp ends a call in any state. One that is over or was never placed is no error.
	HangUp(ctx context.Context, call string) error
	// Tones sends DTMF on an active call.
	Tones(ctx context.Context, call, digits string) error
	// Sound is that of an active call. It ends with the call.
	Sound(call string) (Sound, error)
}

// Watcher is told what happens in a Box. Neither method may block for long, or call the Box before it returns, except
// for Release.
type Watcher interface {
	// State is called with the whole state at the start and whenever something in it has changed. Changes that
	// follow each other quickly may come as one.
	State(State)
	// Notice hands over something that must not get lost. After an error it comes again later; otherwise it is up to
	// the watcher, until Release. The same notice can come again when a program was started again, mostly under the
	// same ID.
	Notice(context.Context, Notice) error
}

// Sound is the sound of a call: 8 kHz mono PCM in frames of voice.FrameSamples. It fails once the call is over, which
// the state tells first; when it fails without that, only the sound is lost.
type Sound interface {
	// Read waits for the next frame of the far end.
	Read(frame []int16) error
	// Write plays a frame to the far end.
	Write(frame []int16) error
}

// State is all that is known about the SIMs and calls at one moment.
type State struct {
	// Problem says why nothing is known; empty when all is well.
	Problem Problem `json:"problem,omitempty"`
	SIMs    []SIM   `json:"sims"`
	// Calls are those going on, and for a while those that are over.
	Calls []Call `json:"calls"`
}

// Problem is why a box cannot tell its state.
type Problem string

const (
	// ProblemModems means that the modems cannot be read; the log of their machine has the details.
	ProblemModems Problem = "modems"
	// ProblemLink means that the machine with the modems cannot be reached.
	ProblemLink Problem = "link"
)

// SIM is a SIM card that is in a modem.
type SIM struct {
	ICCID string `json:"iccid"`
	// Number is its phone number, if it knows that.
	Number string `json:"number,omitempty"`
	// Online is set while it is on a network and can receive.
	Online bool `json:"online"`
	// Calls is set while calls with sound are possible.
	Calls bool `json:"calls"`
}

// Call is a phone call of a SIM.
type Call struct {
	ID        string    `json:"id"`
	ICCID     string    `json:"iccid"`
	Direction Direction `json:"direction"`
	// Number is the far end; empty when it is withheld.
	Number string `json:"number,omitempty"`
	State  Phase  `json:"state"`
	// Failure is why a call ended that neither side hung up.
	Failure string `json:"failure,omitempty"`
}

// Direction tells who called.
type Direction string

const (
	In  Direction = "in"
	Out Direction = "out"
)

// Phase is how far a call is.
type Phase string

const (
	// Ringing is an incoming call that nobody has answered, and Dialing an outgoing one.
	Ringing Phase = "ringing"
	Dialing Phase = "dialing"
	// Connecting calls were answered by Answer, and Active ones are connected, and their sound is there.
	Connecting Phase = "connecting"
	Active     Phase = "active"
	Ended      Phase = "ended"
)

// Notice is something that came in and must not get lost.
type Notice struct {
	ID    string `json:"id"`
	Kind  Kind   `json:"kind"`
	ICCID string `json:"iccid"`
	// OwnNumber is the SIM's phone number, if it knows that, and Sender who the notice is from.
	OwnNumber string `json:"own_number,omitempty"`
	Sender    string `json:"sender,omitempty"`
	Text      string `json:"text,omitempty"`
	// Time is when the network took an SMS, or when a call was first seen; zero when unknown.
	Time time.Time `json:"time,omitzero"`
	// MMS belongs to KindMMS and Report to KindReport.
	MMS    MMS    `json:"mms,omitzero"`
	Report Report `json:"report,omitzero"`
	// Leftover says of a KindIncomplete that it is too old for its missing parts to come.
	Leftover bool `json:"leftover,omitempty"`
}

// Kind is what a notice is about.
type Kind string

const (
	KindSMS Kind = "sms"
	KindMMS Kind = "mms"
	// KindIncomplete is a long SMS that has been missing parts for a while; it has no text.
	KindIncomplete Kind = "incomplete-sms"
	// KindCall is an incoming call, which may be over by now.
	KindCall Kind = "call"
	// KindReport is what the network says about an SMS that was sent.
	KindReport Kind = "sms-report"
)

// MMS is what is known about a multimedia message without downloading it.
type MMS struct {
	Subject string `json:"subject,omitempty"`
	// SubjectUndisplayable is set when there is a subject that cannot be shown.
	SubjectUndisplayable bool  `json:"subject_undisplayable,omitempty"`
	Size                 int64 `json:"size,omitempty"`
	// Expiry is until when it can be downloaded, in words.
	Expiry string `json:"expiry,omitempty"`
}

// SMS is a text to send. The sender chooses the ID, which must not be used again.
type SMS struct {
	ID     string `json:"id"`
	ICCID  string `json:"iccid"`
	Number string `json:"number"`
	Text   string `json:"text"`
}

// Report tells how an SMS fared, and how long after it was sent.
type Report struct {
	SMS     string        `json:"sms"`
	Outcome Outcome       `json:"outcome"`
	After   time.Duration `json:"after_ns"`
}

// Outcome is what became of an SMS.
type Outcome string

const (
	// Unconfirmed says that the network passed the SMS on and knows no more.
	Unconfirmed Outcome = "unconfirmed"
	Delivered   Outcome = "delivered"
	// Retrying is not final: the network could not deliver the SMS yet and keeps trying.
	Retrying    Outcome = "retrying"
	Undelivered Outcome = "undelivered"
)

// Why something could not be done, where that makes a difference.
var (
	ErrNoSIM   = errors.New("the SIM is not in a connected modem")
	ErrNoSound = errors.New("call audio is not ready")
	ErrNoCall  = errors.New("there is no such call")
	// ErrModems means that the modems cannot be read; the log of their machine has the details.
	ErrModems = errors.New("the modems cannot be read")
	// ErrUnreachable means that the machine with the modems cannot be reached, and that nothing was done.
	ErrUnreachable = errors.New("the machine with the modems cannot be reached")
	// ErrOutcomeUnknown means that an SMS may or may not have been sent.
	ErrOutcomeUnknown = errors.New("nobody can tell whether the SMS was sent")
)

// NewID makes an ID for a call or an SMS.
func NewID() string { return rand.Text() }
