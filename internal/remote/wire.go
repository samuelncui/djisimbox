// Package remote lets the program run in two parts: a machine with the modems, and a server that does everything else,
// with a link between them. Server is the simbox.Box that the rest of the program uses there, and ModemSide puts the
// Box of the other machine behind it. The methods on the link are those of the interface.
//
// The modem side decides nothing. What must not get lost stays with it until the server has dealt with it.
package remote

import (
	"errors"
	"time"

	"github.com/samuelncui/djisimbox/internal/link"
	"github.com/samuelncui/djisimbox/internal/simbox"
)

// Methods of the server, which the modem side calls.
const (
	methodState  = "state"
	methodNotice = "notice"
)

// Methods of the modem side, which the server calls.
const (
	methodRelease = "release"
	methodSend    = "send"
	methodDial    = "dial"
	methodAnswer  = "answer"
	methodHangUp  = "hangup"
	methodTones   = "tones"
)

const (
	// controlTimeout bounds what the server asks of the modem side, which bounds the same things itself.
	controlTimeout = 25 * time.Second
	// offerTimeout bounds how long either side waits for the other to take something; it is offered again later.
	offerTimeout = 10 * time.Second
	// defaultPatience is how long the link may be down before both sides take the calls for over.
	defaultPatience = 5 * time.Second
	// bitrate suits 8 kHz telephone audio.
	bitrate = 24000
)

// numbered is a state with its place among those of the same run of the modem side: each is sent at once, so they can
// overtake each other, and only the latest counts.
type numbered struct {
	Number uint64 `json:"number"`
	simbox.State
}

type tonesParams struct {
	Call   string `json:"call"`
	Digits string `json:"digits"`
}

// codes are the errors that the server tells apart, by the code they travel under.
var codes = map[string]error{
	"no-sim":          simbox.ErrNoSIM,
	"no-sound":        simbox.ErrNoSound,
	"no-call":         simbox.ErrNoCall,
	"modems":          simbox.ErrModems,
	"outcome-unknown": simbox.ErrOutcomeUnknown,
}

// failed prepares an error for the way to the server.
func failed(err error) error {
	for code, target := range codes {
		if errors.Is(err, target) {
			return &link.Error{Code: code, Text: err.Error()}
		}
	}
	return err
}

// arrived restores at the server what failed prepared.
func arrived(err error) error {
	var failure *link.Error
	switch {
	case errors.Is(err, link.ErrDown):
		return simbox.ErrUnreachable
	case errors.As(err, &failure) && codes[failure.Code] != nil:
		return knownError{text: failure.Text, is: codes[failure.Code]}
	}
	return err
}

type knownError struct {
	text string
	is   error
}

func (e knownError) Error() string { return e.text }
func (e knownError) Unwrap() error { return e.is }
