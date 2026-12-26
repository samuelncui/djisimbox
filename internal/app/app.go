// Package app coordinates in-memory SMS/call intake and independent Telegram delivery.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/samuelncui/djisimbox/internal/config"
	"github.com/samuelncui/djisimbox/internal/gateway"
	"github.com/samuelncui/djisimbox/internal/modem"
	"github.com/samuelncui/djisimbox/internal/queue"
	"github.com/samuelncui/djisimbox/internal/telegram"
)

// Inbox owns discovery and source acknowledgment: SMS deletion or local call-notice completion.
type Inbox interface {
	Run(context.Context, func(context.Context, modem.Message) error) error
	Delete(context.Context, modem.Message) error
	Wake()
}

// Sender delivers one message to a chat with buttons under it (telegram.Bot).
type Sender interface {
	Send(ctx context.Context, chatID, text string, keyboard telegram.Keyboard) (int64, error)
}

// Calls is the phone gateway: it takes ringing SIM calls and runs until ctx ends.
type Calls interface {
	Incoming(gateway.Ring)
	Run(context.Context) error
}

type worker struct {
	config *config.Config
	queue  *queue.Queue
	inbox  Inbox
	sender Sender
	calls  Calls
	log    *slog.Logger
	wake   chan struct{}
}

// Run keeps receiving notifications while the single delivery loop waits on Internet
// requests, and runs jobs alongside, such as the bot and the phone gateway; the
// first to end stops the rest, so a job returns early only when the service cannot
// go on. calls is nil without phone calls, leaving incoming calls to their text
// notices.
func Run(ctx context.Context, cfg *config.Config, pending *queue.Queue, inbox Inbox, sender Sender,
	calls Calls, logger *slog.Logger, jobs ...func(context.Context) error) error {
	w := &worker{config: cfg, queue: pending, inbox: inbox, sender: sender, calls: calls, log: logger,
		wake: make(chan struct{}, 1)}

	// Every background operation has one cancellation owner, an error result, and a joined lifetime.
	parent := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs = append([]func(context.Context) error{
		func(ctx context.Context) error { return inbox.Run(ctx, w.accept) },
		w.deliver,
	}, jobs...)
	results := make(chan error, len(jobs))
	var tasks sync.WaitGroup
	for _, job := range jobs {
		tasks.Go(func() { results <- job(ctx) })
	}
	errs := []error{<-results}
	cancel()
	for range len(jobs) - 1 {
		errs = append(errs, <-results)
	}
	tasks.Wait()
	if parent.Err() != nil {
		return nil
	}
	return errors.Join(errs...)
}

func (w *worker) accept(ctx context.Context, message modem.Message) error {
	// Resolve routing once; an unknown SIM is retained privately without a default recipient.
	route, known := w.config.Route(message.SIMID)
	var recipients []queue.Recipient
	var parts []string
	var label string
	if known {
		// Copy the route's recipients into queue-owned delivery targets.
		recipients = make([]queue.Recipient, 0, len(route.Recipients))
		for _, recipient := range route.Recipients {
			recipients = append(recipients, queue.Recipient{ChatID: recipient})
		}

		// Label with the configured name, else the SIM's own number, else the routed ICCID's last digits.
		label = route.Label(w.config.Language, message.OwnNumber)
		language := w.config.Language
		switch message.Kind {
		case modem.SMS:
			parts = telegram.Format(telegram.Message{Language: language, Label: label, Sender: message.Sender,
				Text: message.Text})
		case modem.IncomingCall:
			parts = []string{telegram.FormatCall(telegram.Call{Language: language, Label: label, Number: message.Sender})}
		case modem.MMS:
			parts = []string{telegram.FormatMMS(telegram.MMS{Language: language, Label: label,
				Sender: message.Sender, Subject: message.MMS.Subject,
				SubjectUndisplayable: message.MMS.SubjectUndisplayable,
				Size:                 message.MMS.Size, Expiry: message.MMS.Expiry})}
		case modem.IncompleteSMS:
			parts = []string{telegram.FormatIncomplete(telegram.Message{Language: language, Label: label, Sender: message.Sender})}
		default:
			return errors.New("unsupported notification kind")
		}
	}

	// Retain the notification in RAM; an unknown SIM stays quarantined until a restart adds its route.
	id, created, err := w.queue.Accept(queue.Message{SourceKey: message.SourceKey, SIMID: message.SIMID,
		Sender: message.Sender, Text: message.Text, Timestamp: message.Timestamp}, recipients, parts)
	if err != nil {
		return fmt.Errorf("queue incoming notification: %w", err)
	}
	if !known {
		if created {
			w.log.Warn("notification quarantined; SIM has no configured recipients", "message_id", id, "modem", message.Modem)
		}
		return nil
	}

	// Acknowledge sources only after every recipient confirms delivery; call acknowledgment is local RAM only.
	if created {
		w.log.Info("notification queued in memory", "message_id", id, "sim_suffix", simSuffix(message.SIMID),
			"kind", message.Kind, "destinations", len(recipients))
		w.forwardCall(message, route, label, id)
	}
	select {
	case w.wake <- struct{}{}:
	default:
	}
	if !w.queue.Complete(id) {
		return nil
	}
	if err := w.inbox.Delete(ctx, message); err != nil {
		return fmt.Errorf("notification delivered; source retained for release retry: %w", err)
	}
	if err := w.queue.Release(id); err != nil {
		return err
	}
	w.log.Info("notification delivered to all recipients; source released", "message_id", id)
	return nil
}

func (w *worker) deliver(ctx context.Context) error {
	// One worker owns sends; idle and retry waits stay in RAM and wake on fresh intake.
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	// Telegram rate-limits a bot as a whole, and each chat separately.
	var accountNext time.Time
	chatNext := make(map[string]time.Time)
	for {
		if err := ctx.Err(); err != nil {
			return nil
		}

		// Exclude throttled chats before the batch limit so other recipients can still progress.
		now := time.Now()
		due := w.queue.Due(now, 64, func(delivery queue.Delivery) bool {
			return !now.Before(accountNext) && !now.Before(chatNext[canonicalChat(delivery.ChatID)])
		})

		// Recheck pacing because an earlier request in this batch can throttle the account.
		for _, delivery := range due {
			now := time.Now()
			chat := canonicalChat(delivery.ChatID)
			if now.Before(accountNext) || now.Before(chatNext[chat]) {
				continue
			}

			// The first part names the other party, so it alone gets buttons, to call back only from a
			// SIM that phone calls go through. Only now is it known whether it is late enough to state its time.
			text, keyboard := delivery.Text, telegram.Keyboard(nil)
			if delivery.Part == 0 {
				route, _ := w.config.Route(delivery.SIMID)
				keyboard = telegram.NoticeKeyboard(w.config.Language, text, w.calls != nil && !route.CallsOff())
				text = telegram.AddTime(w.config.Language, text, delivery.Timestamp, now)
			}

			// Pace subsequent requests from the completed attempt, including failed sends.
			_, sendErr := w.sender.Send(ctx, delivery.ChatID, text, keyboard)
			if ctx.Err() != nil {
				return nil
			}
			finished := time.Now()
			accountNext = finished.Add(100 * time.Millisecond)
			chatNext[chat] = finished.Add(1100 * time.Millisecond)

			// Confirmed chunks advance independently; permanent errors retain the source for attention.
			if sendErr == nil {
				if err := w.queue.Delivered(delivery.ID); err != nil {
					return err
				}
				w.log.Info("Telegram delivery confirmed", "delivery_id", delivery.ID)
				w.inbox.Wake()
				continue
			}
			var failure *telegram.Error
			if errors.As(sendErr, &failure) && failure.Permanent {
				if err := w.queue.Fail(delivery.ID); err != nil {
					return err
				}
				w.log.Error("Telegram destination requires attention", "delivery_id", delivery.ID, "code", failure.Code)
				continue
			}

			// Transient failures honor Telegram's bot-wide wait after a flood limit.
			delay := retryDelay(delivery.Attempts)
			if failure != nil && failure.RetryAfter > delay {
				delay = failure.RetryAfter
			}
			when := finished.Add(delay)

			// Without any answer nothing else would get through either, so everything waits, and the
			// oldest goes first once Telegram is back.
			if failure == nil || failure.Code == 0 || failure.RetryAfter > 0 {
				accountNext = when
			}
			if err := w.queue.Retry(delivery.ID, when); err != nil {
				return err
			}
			w.log.Warn("Telegram delivery deferred", "delivery_id", delivery.ID, "retry_seconds", int64(delay/time.Second))
		}

		// Idle waits are canceled immediately during service shutdown.
		delay := time.Minute
		if next := w.queue.NextDue(); !next.IsZero() {
			delay = max(time.Until(next), time.Until(accountNext), 250*time.Millisecond)
		}
		timer.Reset(delay)
		select {
		case <-ctx.Done():
			return nil
		case <-w.wake:
		case <-timer.C:
		}
	}
}

// forwardCall hands a new incoming call to the gateway, which rings the route's first
// recipient unless the SIM is kept out of phone calls.
func (w *worker) forwardCall(message modem.Message, route config.Route, label string, notice int64) {
	if w.calls == nil || message.Kind != modem.IncomingCall {
		return
	}
	user, err := strconv.ParseInt(route.Recipients[0], 10, 64)
	if err != nil {
		return
	}
	w.calls.Incoming(gateway.Ring{Call: message, User: user, Label: label, Notice: notice, NoticeOnly: route.CallsOff()})
}

// NoticeSent reports whether a queued notice was delivered: complete, or already released.
func NoticeSent(pending *queue.Queue) func(int64) bool {
	return func(id int64) bool { return pending.Complete(id) || !pending.Active(id) }
}

// retryDelay grows from 5 to 15 seconds. New notifications wait for it as well when Telegram does not
// answer, so it bounds how much longer than an outage they take.
func retryDelay(attempts int) time.Duration {
	return min(5*time.Second*time.Duration(1+max(attempts, 0)), 15*time.Second)
}

func canonicalChat(value string) string {
	id, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return value
	}
	return strconv.FormatInt(id, 10)
}

// simSuffix returns a routed ICCID's last four digits, which identify a SIM without exposing it.
func simSuffix(iccid string) string {
	return iccid[len(iccid)-4:]
}
