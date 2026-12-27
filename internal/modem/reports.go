package modem

import (
	"context"
	"time"

	"github.com/godbus/dbus/v5"
)

// pduStatusReport is ModemManager's type for the network's report about an SMS sent earlier.
const pduStatusReport = uint32(3)

// DeliveryOutcome is what a delivery report says, by the ranges of TP-Status in 3GPP TS 23.040.
type DeliveryOutcome uint8

// Delivery outcomes.
const (
	// DeliveryUnconfirmed says that the network passed the SMS on and knows no more.
	DeliveryUnconfirmed DeliveryOutcome = iota
	Delivered
	// DeliveryRetrying is not final: the network could not deliver the SMS yet and keeps trying.
	DeliveryRetrying
	Undelivered
)

// DeliveryReport tells how an SMS fared, and how long after it was sent.
type DeliveryReport struct {
	Outcome DeliveryOutcome
	After   time.Duration
}

// reportKey is how a report names its SMS. The network counts from 0 to 255 and starts again, so a modem
// never has more than 256 SMS waiting, and a report that never came gives way to a later SMS.
type reportKey struct {
	modem     dbus.ObjectPath
	reference uint32
}

// sentSMS is an SMS whose report may still come.
type sentSMS struct {
	at     time.Time
	report func(DeliveryReport)
	// retrying is set once the network has said that it keeps trying.
	retrying bool
}

// sendStarted holds back the reports from a modem until the SMS being sent has told its reference: its report
// can be faster, and could be taken for that of an older SMS with the same reference.
func (c *Client) sendStarted(modem dbus.ObjectPath) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sending == nil {
		c.sending = make(map[dbus.ObjectPath]int)
	}
	c.sending[modem]++
}

// sendEnded ends sendStarted. report hears of the delivery when sms was sent and tells its reference.
func (c *Client) sendEnded(ctx context.Context, modem, sms dbus.ObjectPath, sent bool, report func(DeliveryReport)) {
	at := time.Now()
	reference, known := uint32(0), false
	if sent && report != nil {
		reference, known = c.messageReference(ctx, sms)
	}
	c.mu.Lock()
	if c.sending[modem]--; c.sending[modem] == 0 {
		delete(c.sending, modem)
	}
	if known {
		if c.sent == nil {
			c.sent = make(map[reportKey]sentSMS)
		}
		c.sent[reportKey{modem, reference}] = sentSMS{at: at, report: report}
	}
	c.mu.Unlock()
}

func (c *Client) messageReference(ctx context.Context, sms dbus.ObjectPath) (uint32, bool) {
	ctx, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()
	var value dbus.Variant
	err := c.conn.Object(service, sms).CallWithContext(ctx, propertiesIF+".Get", 0, smsIF, "MessageReference").Store(&value)
	if err != nil {
		c.log.Warn("SMS sent without a delivery report", "error", safeError("read SMS reference", err))
		return 0, false
	}
	reference, ok := value.Value().(uint32)
	return reference, ok
}

func isReport(values map[string]dbus.Variant) bool {
	kind, ok := values["PduType"].Value().(uint32)
	return ok && kind == pduStatusReport
}

// takeReport hands a delivery report to the sender of its SMS and removes it from the modem's list. One about an
// SMS sent before this process started, or by another program, has no taker and is only removed.
func (c *Client) takeReport(ctx context.Context, device Device, path dbus.ObjectPath, values map[string]dbus.Variant) {
	// Find the SMS; it stays until the outcome is final.
	reference, _ := values["MessageReference"].Value().(uint32)
	status, known := values["DeliveryState"].Value().(uint32)
	report := DeliveryReport{Outcome: outcomeOf(status)}
	key := reportKey{device.Path, reference}
	c.mu.Lock()
	if c.sending[device.Path] > 0 {
		c.mu.Unlock()
		return
	}
	sms, found := c.sent[key]
	repeated := found && report.Outcome == DeliveryRetrying && sms.retrying
	switch {
	case !found || !known:
	case report.Outcome == DeliveryRetrying:
		sms.retrying = true
		c.sent[key] = sms
	default:
		delete(c.sent, key)
	}
	c.mu.Unlock()

	// Tell the sender once, whatever becomes of the object on the modem.
	if found && known && !repeated {
		report.After = time.Since(sms.at)
		sms.report(report)
	}
	callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	err := c.conn.Object(device.owner, device.Path).CallWithContext(callCtx, messagingIF+".Delete", 0, path).Err
	if err != nil {
		c.log.Warn("delivery report not removed", "modem", device.Path, "error", safeError("remove delivery report", err))
	}
}

func outcomeOf(status uint32) DeliveryOutcome {
	switch {
	case status == 0:
		return Delivered
	case status >= 0x20 && status < 0x40:
		return DeliveryRetrying
	case status >= 0x40 && status < 0x80:
		return Undelivered
	}
	return DeliveryUnconfirmed
}
