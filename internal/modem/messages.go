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
	settled, stuck, all := true, false, true

	// Incomplete multipart SMS wait on the modem for their missing parts; only complete incoming text or MMS
	// notifications enter the queue.
	for _, path := range paths {
		callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		values, err := c.properties(callCtx, device.owner, path, smsIF)
		cancel()
		if err != nil {
			c.log.Warn("SMS read deferred", "modem", device.Path, "error", err)
			settled, all = false, false // It may be one to deliver.
			continue
		}
		if isReport(values) {
			c.takeReport(ctx, device, path, values)
			continue
		}
		waited := c.waited(device, path, values, time.Now())
		known := c.incomplete[incompleteKey{device.owner, device.Path, path}] // Nothing for a complete one.
		if waited > incompleteTTL || known.leftover != "" && !c.awaiting(known.leftover) {
			c.removeStale(ctx, device, path)
			continue
		}
		stuck = stuck || waited > rereadAfter && !known.reread
		if waited > incompleteAfter {
			c.reportIncomplete(ctx, device, path, values, handle)
			continue
		}
		message, ready := incoming(c.bootID, device, path, values)
		if !ready {
			continue
		}
		settled = false
		if err := handle(ctx, message); err != nil {
			c.log.Error("SMS retained for later intake", "modem", device.Path, "error", err)
		}
	}

	if all {
		delete(c.reread, modemKey{device.owner, device.Path}) // Every object has got its history by now.
	}

	// Reading again makes new objects of all SMS, so it waits until those that are complete have been delivered.
	if stuck && settled && c.idle(ctx, device) {
		return c.readAgain(ctx, device, handle)
	}
	return nil
}

// incompleteTTL bounds how long a multipart SMS may wait for missing parts. Networks retry for hours, but parts
// still missing after a day are not coming, and ModemManager never exposes the partial text.
const incompleteTTL = 24 * time.Hour

// incompleteAfter is when the recipients are told that a multipart SMS is still incomplete. Parts normally come
// within seconds.
const incompleteAfter = time.Hour

// rereadAfter is when the stored messages are read again to complete a multipart SMS. ModemManager 1.24.0 reads
// one part at a time and forgets a part that is announced meanwhile (indication_lock_storages_ready in
// mm-broadband-modem.c has a TODO to retry). The part stays on the
// modem, but ModemManager lists the messages there only when it enables a modem.
const rereadAfter = time.Minute

// incompleteKey names one incomplete SMS object of a modem within one ModemManager lifetime.
type incompleteKey struct {
	owner       string
	modem, path dbus.ObjectPath
}

// incompleteSMS is what is known about an incomplete SMS object.
type incompleteSMS struct {
	since time.Time
	// reported is set once the notice about it is queued, and reread once the modem's list was read again.
	reported, reread bool
	// leftover is the source key of the notice that called it a leftover, which is removed once that is delivered.
	leftover string
	// sender and sent recognize it when reading again gives it a new object.
	sender string
	sent   time.Time
}

// old reports whether the SMS was sent so long ago that its missing parts do not come any more. Such a part is mostly
// one that the network delivered twice: ModemManager completes the SMS without the second copy, which stays on the
// modem when the SMS is deleted, and looks like a new SMS once the stored messages are read again.
func (s incompleteSMS) old(now time.Time) bool {
	return !s.sent.IsZero() && now.Sub(s.sent) > incompleteTTL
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
		message := describe(c.bootID, device, path, values)
		sms = c.history(device, incompleteSMS{since: now, sender: message.Sender, sent: message.Timestamp})
		c.incomplete[key] = sms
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
	message.Kind, message.SourceKey, message.Leftover = IncompleteSMS, message.SourceKey+"/incomplete", sms.old(time.Now())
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
	if message.Leftover {
		sms.leftover = message.SourceKey
	}
	c.incomplete[key] = sms
}

// awaiting reports whether a local notice still waits for its delivery.
func (c *Client) awaiting(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, found := c.notices[key]
	return found
}

// idle reports whether nothing on a modem would suffer from disabling it for a moment.
func (c *Client) idle(ctx context.Context, device Device) bool {
	c.mu.Lock()
	busy := c.sending[device.Path] > 0
	c.mu.Unlock()
	if busy || !device.Voice {
		return !busy
	}
	callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	props, err := c.properties(callCtx, device.owner, device.Path, voiceIF)
	calls, ok := props["Calls"].Value().([]dbus.ObjectPath)
	return err == nil && ok && len(calls) == 0
}

// modemKey names a modem within one ModemManager lifetime.
type modemKey struct {
	owner string
	modem dbus.ObjectPath
}

// readAgain disables and enables a modem, which makes ModemManager list the messages stored on it again, and
// reads them. The modem stays on the network, but a call or an SMS that arrives in these seconds is noticed
// late, or a call not at all.
func (c *Client) readAgain(ctx context.Context, device Device, handle func(context.Context, Message) error) error {
	// The objects will be new ones. Keep what is known about the incomplete SMS until they have been read, also
	// when that takes until a later reconciliation; an SMS that has waited in vain is not read again a third time.
	var before []incompleteSMS
	for key, sms := range c.incomplete {
		if key.owner != device.owner || key.modem != device.Path {
			continue
		}
		sms.reread = sms.reread || time.Since(sms.since) > rereadAfter
		c.incomplete[key] = sms
		before = append(before, sms)
	}
	if c.reread == nil {
		c.reread = make(map[modemKey][]incompleteSMS)
	}
	c.reread[modemKey{device.owner, device.Path}] = before

	// A modem that is left disabled is enabled by the next reconciliation.
	c.log.Info("reading the stored SMS again to complete one", "modem", device.Path)
	for _, enable := range []bool{false, true} {
		callCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		err := c.conn.Object(device.owner, device.Path).CallWithContext(callCtx, modemIF+".Enable", 0, enable).Err
		cancel()
		if err != nil {
			return safeError("read stored SMS again", err)
		}
	}
	return c.reconcileMessages(ctx, device, handle)
}

// history returns what was known about an SMS before its modem's messages were read again, or fresh as it is.
func (c *Client) history(device Device, fresh incompleteSMS) incompleteSMS {
	for _, old := range c.reread[modemKey{device.owner, device.Path}] {
		// The time is that of the part that was read first, so it may differ a little.
		if old.sender == fresh.sender && old.sent.Sub(fresh.sent).Abs() < 10*time.Minute {
			return old
		}
	}
	return fresh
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
