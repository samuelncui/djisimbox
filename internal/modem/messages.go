package modem

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/godbus/dbus/v5"
)

func (c *Client) reconcileMessages(ctx context.Context, device Device,
	handle func(context.Context, Message) error) error {
	// An unavailable snapshot leaves originals and uncertain deletions intact.
	callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	props, err := c.properties(callCtx, device.owner, device.Path, messagingIF)
	cancel()
	if err != nil {
		return err
	}
	value, ok := props["Messages"]
	if !ok {
		return errors.New("SMS path snapshot unavailable")
	}
	var paths []dbus.ObjectPath
	if err := value.Store(&paths); err != nil {
		return errors.New("invalid SMS path properties")
	}
	c.retryDeletions(ctx, device, paths, handle)
	c.forgetGone(device, paths)

	// Incomplete multipart SMS wait on the modem for their missing parts; only complete incoming text or MMS
	// notifications enter the queue.
	for _, path := range paths {
		callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		values, err := c.properties(callCtx, device.owner, path, smsIF)
		cancel()
		if err != nil {
			c.log.Warn("SMS read deferred", "modem", device.Path, "error", err)
			continue
		}
		if isReport(values) {
			c.takeReport(ctx, device, path, values)
			continue
		}
		waited := c.waited(device, path, values, time.Now())
		if waited > incompleteTTL {
			c.removeStale(ctx, device, path)
			continue
		}
		if waited > incompleteAfter {
			c.reportIncomplete(ctx, device, path, values, handle)
			continue
		}
		message, ready := incoming(c.bootID, device, path, values)
		if !ready {
			continue
		}
		if err := handle(ctx, message); err != nil {
			c.log.Error("SMS retained for later intake", "modem", device.Path, "error", err)
		}
	}
	return nil
}

// incompleteTTL bounds how long a multipart SMS may wait for missing parts. Networks retry for hours, but parts
// still missing after a day are not coming, and ModemManager never exposes the partial text.
const incompleteTTL = 24 * time.Hour

// incompleteAfter is when the recipients are told that a multipart SMS is still incomplete. Parts normally come
// within seconds. telegram.FormatIncomplete words both times.
const incompleteAfter = time.Hour

// incompleteKey names one incomplete SMS object of a modem within one ModemManager lifetime.
type incompleteKey struct {
	owner       string
	modem, path dbus.ObjectPath
}

// incompleteSMS is what is known about an incomplete SMS object.
type incompleteSMS struct {
	since time.Time
	// reported is set once the notice about it is queued.
	reported bool
}

// waited tells how long an SMS has been seen incomplete, zero for a complete one. The wait starts when this
// process first sees it, not at the SMS timestamp: a late delivery may still be receiving its parts.
func (c *Client) waited(device Device, path dbus.ObjectPath, values map[string]dbus.Variant,
	now time.Time) time.Duration {
	key := incompleteKey{owner: device.owner, modem: device.Path, path: path}
	if !isIncomplete(values) {
		delete(c.incomplete, key)
		return 0
	}
	sms, seen := c.incomplete[key]
	if !seen {
		if c.incomplete == nil {
			c.incomplete = make(map[incompleteKey]incompleteSMS)
		}
		c.incomplete[key] = incompleteSMS{since: now}
		return 0
	}
	return now.Sub(sms.since)
}

// reportIncomplete hands over one notice about an incomplete SMS. The SMS itself follows when it is complete.
func (c *Client) reportIncomplete(ctx context.Context, device Device, path dbus.ObjectPath,
	values map[string]dbus.Variant, handle func(context.Context, Message) error) {
	key := incompleteKey{owner: device.owner, modem: device.Path, path: path}
	sms := c.incomplete[key]
	if sms.reported {
		return
	}

	// The notice is a source of its own, kept apart from the SMS and until it is delivered.
	message := describe(c.bootID, device, path, values)
	message.Kind, message.SourceKey = IncompleteSMS, message.SourceKey+"/incomplete"
	c.mu.Lock()
	c.keepNotice(message)
	c.mu.Unlock()
	if err := handle(ctx, message); err != nil {
		c.mu.Lock()
		delete(c.notices, message.SourceKey)
		c.mu.Unlock()
		c.log.Warn("notice about an incomplete SMS deferred", "modem", device.Path, "error", err)
		return
	}
	sms.reported = true
	c.incomplete[key] = sms
}

// forgetGone drops the first-seen times of a modem's SMS objects that no longer exist.
func (c *Client) forgetGone(device Device, paths []dbus.ObjectPath) {
	for key := range c.incomplete {
		if key.owner == device.owner && key.modem == device.Path && !slices.Contains(paths, key.path) {
			delete(c.incomplete, key)
		}
	}
}

// isIncomplete reports an incoming multipart SMS still missing parts.
func isIncomplete(values map[string]dbus.Variant) bool {
	state, ok := values["State"].Value().(uint32)
	if !ok || state != smsReceiving {
		return false
	}
	kind, ok := values["PduType"].Value().(uint32)
	return ok && kind == pduDeliver
}

// removeStale frees the storage held by an incomplete multipart SMS; a failed delete is retried next snapshot.
func (c *Client) removeStale(ctx context.Context, device Device, path dbus.ObjectPath) {
	callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	err := c.conn.Object(device.owner, device.Path).CallWithContext(callCtx, messagingIF+".Delete", 0, path).Err
	if err != nil {
		c.log.Warn("incomplete SMS removal deferred", "modem", device.Path, "error", safeError("remove incomplete SMS", err))
		return
	}
	c.log.Info("removed incomplete multipart SMS whose missing parts never arrived", "modem", device.Path)
}
