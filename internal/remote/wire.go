// Package remote lets the program run in two parts: a modem side with the modems, and a server that does everything
// else, with a link between them. The server sees the modems of the modem side through the same interfaces as its own.
//
// The modem side decides nothing. What must not get lost stays with it until the server has confirmed it: an SMS on its
// modem, and the notice of a call in memory.
package remote

import (
	"errors"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/samuelncui/djisimbox/internal/link"
	"github.com/samuelncui/djisimbox/internal/modem"
	"github.com/samuelncui/djisimbox/internal/voice"
)

// Methods of the server, which the modem side calls.
const (
	methodMessage = "message"
	methodReport  = "report"
	methodEnded   = "sound-ended"
)

// Methods of the modem side, which the server calls.
const (
	methodDelete     = "delete"
	methodWake       = "wake"
	methodDevices    = "devices"
	methodDial       = "dial"
	methodAccept     = "accept"
	methodHangup     = "hangup"
	methodTones      = "tones"
	methodState      = "state"
	methodDeleteCall = "delete-call"
	methodSMS        = "sms"
	methodPrepare    = "prepare"
	methodPair       = "pair"
	methodOpen       = "open"
	methodClose      = "close"
)

const (
	// controlTimeout bounds what the server asks of the modem side; the modem side bounds the same things itself.
	controlTimeout = 25 * time.Second
	// offerTimeout bounds how long the modem side waits for the server to take a notice; it is offered again later.
	offerTimeout = 10 * time.Second
	// patience is how long a call goes on without any sound from the other end.
	patience = 5 * time.Second
	// bitrate suits 8 kHz telephone audio.
	bitrate = 24000
)

// device is modem.Device with what that leaves out of JSON.
type device struct {
	modem.Device
	ICCID  string `json:"iccid"`
	Number string `json:"number"`
}

type callParams struct {
	Modem  dbus.ObjectPath `json:"modem,omitempty"`
	Call   dbus.ObjectPath `json:"call,omitempty"`
	Number string          `json:"number,omitempty"`
	Digits string          `json:"digits,omitempty"`
}

type smsParams struct {
	Modem  dbus.ObjectPath `json:"modem"`
	Number string          `json:"number"`
	Text   string          `json:"text"`
	// Report names the SMS in reports about its delivery.
	Report uint64 `json:"report"`
}

type reportParams struct {
	Report  uint64               `json:"report"`
	Outcome modem.DeliveryReport `json:"outcome"`
}

type soundParams struct {
	Sound uint32 `json:"sound"`
	Error string `json:"error,omitempty"`
}

// known are the errors that the server tells apart, by the code they travel under.
var known = map[string]error{
	"no-runtime":      voice.ErrNoRuntime,
	"no-adb":          voice.ErrNoADB,
	"outcome-unknown": modem.ErrOutcomeUnknown,
}

// failed prepares an error for the way to the server.
func failed(err error) error {
	if err == nil {
		return nil
	}
	for code, target := range known {
		if errors.Is(err, target) {
			return &link.Error{Code: code, Text: err.Error()}
		}
	}
	return err
}

// arrived restores at the server what failed prepared.
func arrived(err error) error {
	var failure *link.Error
	if errors.As(err, &failure) && known[failure.Code] != nil {
		return knownError{text: failure.Text, is: known[failure.Code]}
	}
	return err
}

type knownError struct {
	text string
	is   error
}

func (e knownError) Error() string { return e.text }
func (e knownError) Unwrap() error { return e.is }
