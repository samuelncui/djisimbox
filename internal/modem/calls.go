package modem

import (
	"context"
	"errors"
	"time"

	"github.com/godbus/dbus/v5"
)

const (
	voiceIF        = modemIF + ".Voice"
	callIF         = service + ".Call"
	callIncoming   = int32(1)
	callRingingIn  = int32(3)
	callWaiting    = int32(6)
	callTerminated = int32(7)
)

// localNotice is a notification whose delivery changes nothing on the modem.
type localNotice struct {
	message      Message
	acknowledged bool
}

func (c *Client) reconcileCalls(ctx context.Context, device Device,
	handle func(context.Context, Message) error) error {
	// Queued notices outlive what they are about and retain their first observed metadata until delivery succeeds.
	c.mu.Lock()
	var pending []Message
	for _, notice := range c.notices {
		if notice.acknowledged {
			continue
		}
		if notice.message.belongsTo(device) {
			pending = append(pending, notice.message)
		}
	}
	c.mu.Unlock()
	for _, message := range pending {
		if err := handle(ctx, message); err != nil {
			c.log.Warn("notification release deferred", "modem", device.Path, "error", err)
		}
	}
	if !device.Voice {
		return nil
	}

	// Reading properties is enough; no method is called on a live call.
	callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	props, err := c.properties(callCtx, device.owner, device.Path, voiceIF)
	cancel()
	if err != nil {
		return err
	}
	value, ok := props["Calls"]
	if !ok {
		return errors.New("call path snapshot unavailable")
	}
	var paths []dbus.ObjectPath
	if err := value.Store(&paths); err != nil {
		return errors.New("invalid call path properties")
	}
	present := make(map[dbus.ObjectPath]struct{}, len(paths))
	ended := make(map[dbus.ObjectPath]struct{})
	for _, path := range paths {
		present[path] = struct{}{}
		callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		values, err := c.properties(callCtx, device.owner, path, callIF)
		cancel()
		if err != nil {
			c.log.Warn("call read deferred", "modem", device.Path, "error", err)
			continue
		}
		if state, ok := values["State"].Value().(int32); ok && state == callTerminated {
			ended[path] = struct{}{}
			if direction, ok := values["Direction"].Value().(int32); ok && direction == callIncoming {
				c.removeEnded(ctx, device, path)
			}
			continue
		}
		message, ready := incomingCall(c.bootID, device, path, values, time.Now())
		if !ready {
			continue
		}

		// One live call creates one bounded queue entry, independent of repeated ring/property events.
		c.mu.Lock()
		_, seen := c.notices[message.SourceKey]
		if !seen {
			c.keepNotice(message)
		}
		c.mu.Unlock()
		if seen {
			continue
		}
		if err := handle(ctx, message); err != nil {
			c.mu.Lock()
			delete(c.notices, message.SourceKey)
			c.mu.Unlock()
			c.log.Warn("call notification intake deferred", "modem", device.Path, "error", err)
		}
	}

	// Acknowledged calls need deduplication only until termination or confirmed disappearance.
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, notice := range c.notices {
		if !notice.acknowledged {
			continue
		}
		if !notice.message.belongsTo(device) {
			continue
		}
		_, exists := present[notice.message.Path]
		_, terminated := ended[notice.message.Path]
		if !exists || terminated {
			delete(c.notices, key)
		}
	}
	return nil
}

// keepNotice remembers a local notice until it is delivered; c.mu is held.
func (c *Client) keepNotice(message Message) {
	if c.notices == nil {
		c.notices = make(map[string]localNotice)
	}
	c.notices[message.SourceKey] = localNotice{message: message}
}

// removeEnded takes an incoming call that is over off ModemManager's list, where it would stay, and be
// read again each time, until ModemManager restarts. internal/local does the same for the calls it follows.
func (c *Client) removeEnded(ctx context.Context, device Device, path dbus.ObjectPath) {
	callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	err := c.conn.Object(device.owner, device.Path).CallWithContext(callCtx, voiceIF+".DeleteCall", 0, path).Err
	if err != nil {
		c.log.Debug("ended call not removed", "modem", device.Path, "error", safeError("remove ended call", err))
	}
}

func incomingCall(boot string, device Device, path dbus.ObjectPath,
	values map[string]dbus.Variant, observed time.Time) (Message, bool) {
	// Direction and ringing/waiting state must be explicit; past or outgoing calls do not notify.
	direction, ok := values["Direction"].Value().(int32)
	if !ok || direction != callIncoming {
		return Message{}, false
	}
	state, ok := values["State"].Value().(int32)
	if !ok {
		return Message{}, false
	}
	if state != callRingingIn && state != callWaiting {
		return Message{}, false
	}

	// Carry the SIM identity from the device snapshot; an absent caller number stays absent.
	message := Message{Kind: IncomingCall, SourceKey: sourceKey(boot, device, path), SIMID: device.SIMID,
		OwnNumber: device.OwnNumber, Path: path, Modem: device.Path, owner: device.owner,
		Timestamp: observed}
	if number, ok := values["Number"]; ok {
		_ = number.Store(&message.Sender)
	}
	return message, true
}
