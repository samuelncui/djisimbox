package modem

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
)

// Call states from ModemManager's MMCallState.
const (
	CallUnknown    = int32(0)
	CallDialing    = int32(1)
	CallRingingOut = int32(2)
	CallRingingIn  = callRingingIn
	CallActive     = int32(4)
	CallHeld       = int32(5)
	CallWaiting    = callWaiting
	CallTerminated = callTerminated
)

const controlTimeout = 20 * time.Second

// ErrOutcomeUnknown means an SMS was handed to the modem but its result never came
// back, so it may or may not have been sent.
var ErrOutcomeUnknown = errors.New("the modem has not reported whether the SMS was sent")

// Dial places an outgoing voice call on a modem and returns the call's object path.
func (c *Client) Dial(ctx context.Context, modem dbus.ObjectPath, number string) (dbus.ObjectPath, error) {
	if number == "" {
		return "", errors.New("dial: no number")
	}
	ctx, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()
	var call dbus.ObjectPath
	properties := map[string]dbus.Variant{"number": dbus.MakeVariant(number)}
	if err := c.conn.Object(service, modem).CallWithContext(ctx, voiceIF+".CreateCall", 0, properties).Store(&call); err != nil {
		return "", safeError("create call", err)
	}
	if err := c.callMethod(ctx, call, "Start"); err != nil {
		_ = c.DeleteCall(context.WithoutCancel(ctx), modem, call)
		return "", err
	}
	return call, nil
}

// Accept answers a ringing incoming call.
func (c *Client) Accept(ctx context.Context, call dbus.ObjectPath) error {
	ctx, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()
	return c.callMethod(ctx, call, "Accept")
}

// Hangup ends a call in any state; a call that already ended is not an error.
func (c *Client) Hangup(ctx context.Context, call dbus.ObjectPath) error {
	ctx, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()
	err := c.callMethod(ctx, call, "Hangup")
	if err != nil {
		if state, stateErr := c.CallState(ctx, call); stateErr == nil && state == CallTerminated {
			return nil
		}
	}
	return err
}

// SendDTMF sends tones on an active call; ModemManager accepts 0-9, A-D, * and #.
func (c *Client) SendDTMF(ctx context.Context, call dbus.ObjectPath, digits string) error {
	ctx, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()
	if err := c.conn.Object(service, call).CallWithContext(ctx, callIF+".SendDtmf", 0, digits).Err; err != nil {
		return safeError("send DTMF", err)
	}
	return nil
}

// CallState reads a call's current MMCallState; a call that no longer exists reads as terminated.
func (c *Client) CallState(ctx context.Context, call dbus.ObjectPath) (int32, error) {
	ctx, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()
	var value dbus.Variant
	err := c.conn.Object(service, call).CallWithContext(ctx, propertiesIF+".Get", 0, callIF, "State").Store(&value)
	if err != nil {
		// GDBus reports a vanished object as an unknown object, interface or method.
		var dbusErr dbus.Error
		if errors.As(err, &dbusErr) && (dbusErr.Name == "org.freedesktop.DBus.Error.UnknownObject" ||
			dbusErr.Name == "org.freedesktop.DBus.Error.UnknownInterface" ||
			dbusErr.Name == "org.freedesktop.DBus.Error.UnknownMethod") {
			return CallTerminated, nil
		}
		return CallUnknown, safeError("read call state", err)
	}
	state, ok := value.Value().(int32)
	if !ok {
		return CallUnknown, errors.New("read call state: unexpected type")
	}
	return state, nil
}

// DeleteCall removes a finished call from the modem's call list.
func (c *Client) DeleteCall(ctx context.Context, modem, call dbus.ObjectPath) error {
	ctx, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()
	if err := c.conn.Object(service, modem).CallWithContext(ctx, voiceIF+".DeleteCall", 0, call).Err; err != nil {
		return safeError("delete call", err)
	}
	return nil
}

func (c *Client) callMethod(ctx context.Context, call dbus.ObjectPath, method string) error {
	if err := c.conn.Object(service, call).CallWithContext(ctx, callIF+"."+method, 0).Err; err != nil {
		return safeError(method+" call", err)
	}
	return nil
}

// refusals are the errors that say an SMS was not taken: the bus could not deliver the request, or
// ModemManager did not start on it.
var refusals = map[string]bool{
	"org.freedesktop.DBus.Error.AccessDenied":     true,
	"org.freedesktop.DBus.Error.ServiceUnknown":   true,
	"org.freedesktop.DBus.Error.UnknownObject":    true,
	"org.freedesktop.DBus.Error.UnknownInterface": true,
	"org.freedesktop.DBus.Error.UnknownMethod":    true,
	service + ".Error.Core.Unsupported":           true,
	service + ".Error.Core.Unauthorized":          true,
	service + ".Error.Core.InvalidArgs":           true,
	service + ".Error.Core.WrongState":            true,
	service + ".Error.Core.WrongSimState":         true,
	service + ".Error.Core.NotFound":              true,
}

// refused reports an answer to Send that says the SMS was not sent. The modem and the network name
// their refusals in the Message and MobileEquipment errors; a timeout or an unspecific failure there,
// like every other error, leaves open whether the message is on its way.
func refused(err error) bool {
	var failure dbus.Error
	if !errors.As(err, &failure) {
		return false
	}
	kind, named := strings.CutPrefix(failure.Name, service+".Error.Message.")
	if !named {
		kind, named = strings.CutPrefix(failure.Name, service+".Error.MobileEquipment.")
	}
	if named {
		return !slices.Contains([]string{"NetworkTimeout", "Unknown", "MeFailure", "PhoneFailure"}, kind)
	}
	return refusals[failure.Name]
}

// SendSMS sends a text from a modem's SIM and removes the sent message from the
// modem's list afterwards; ModemManager splits long text into parts. When ctx ends
// before ModemManager answers, or its answer does not tell, the error matches ErrOutcomeUnknown.
// report hears later what the network says about the delivery, if it does; for a long text that is
// about its last part. It is called from the goroutine that reads the modems, so it must not block.
func (c *Client) SendSMS(ctx context.Context, modem dbus.ObjectPath, number, text string,
	report func(DeliveryReport)) error {
	if number == "" || text == "" {
		return errors.New("send SMS: number and text are required")
	}

	// Creating the message only stores it, so a short bound is enough.
	createCtx, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()
	var sms dbus.ObjectPath
	properties := map[string]dbus.Variant{"number": dbus.MakeVariant(number), "text": dbus.MakeVariant(text),
		"delivery-report-request": dbus.MakeVariant(report != nil)}
	err := c.conn.Object(service, modem).CallWithContext(createCtx, messagingIF+".Create", 0, properties).Store(&sms)
	if err != nil {
		return safeError("create SMS", err)
	}

	// ModemManager bounds the sending of every part itself and always answers, so the call outlives ctx.
	// The message is deleted only after that answer: one still being sent must stay on the modem.
	answer := make(chan error, 1)
	c.sendStarted(modem)
	go func() {
		background := context.WithoutCancel(ctx)
		err := c.conn.Object(service, sms).CallWithContext(background, smsIF+".Send", 0).Err
		c.sendEnded(background, modem, sms, err == nil, report)
		_ = c.conn.Object(service, modem).CallWithContext(background, messagingIF+".Delete", 0, sms).Err
		c.Wake() // For a delivery report that was held back meanwhile.
		answer <- err
	}()
	select {
	case err := <-answer:
		if err != nil && !refused(err) {
			return fmt.Errorf("%w: %w", ErrOutcomeUnknown, safeError("send SMS", err))
		}
		if err != nil {
			return safeError("send SMS", err)
		}
		return nil
	case <-ctx.Done():
		return fmt.Errorf("send SMS: %w: %w", ErrOutcomeUnknown, ctx.Err())
	}
}
