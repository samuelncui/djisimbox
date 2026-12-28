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
	"github.com/samuelncui/djisimbox/internal/queue"
	"github.com/samuelncui/djisimbox/internal/simbox"
	"github.com/samuelncui/djisimbox/internal/telegram"
)

// Sender delivers one message to a chat with buttons under it (telegram.Bot).
type Sender interface {
	Send(ctx context.Context, chatID, text string, keyboard telegram.Keyboard) (int64, error)
}

// Gateway handles calls and commands. It takes the state of the SIMs and what becomes of the SMS it has sent.
type Gateway interface {
	State(simbox.State)
	Report(simbox.Report)
	Run(context.Context) error
}

// worker is the simbox.Watcher of the service.
type worker struct {
	config  *config.Config
	queue   *queue.Queue
	box     simbox.Box
	sender  Sender
	gateway Gateway
	log     *slog.Logger
	wake    chan struct{}
}

// Run keeps receiving notifications while the single delivery loop waits on Internet
// requests, and runs jobs alongside, such as the bot and the phone gateway; the
// first to end stops the rest, so a job returns early only when the service cannot
// go on.
func Run(ctx context.Context, cfg *config.Config, pending *queue.Queue, box simbox.Box, sender Sender,
	calls Gateway, logger *slog.Logger, jobs ...func(context.Context) error) error {
	w := &worker{config: cfg, queue: pending, box: box, sender: sender, gateway: calls, log: logger,
		wake: make(chan struct{}, 1)}

	// Every background operation has one cancellation owner, an error result, and a joined lifetime.
	parent := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs = append([]func(context.Context) error{
		func(ctx context.Context) error { return box.Run(ctx, w) },
		calls.Run,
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

// State passes the state of the SIMs on.
func (w *worker) State(s simbox.State) { w.gateway.State(s) }

// Notice queues what came in for the recipients of its SIM. The box may forget it once all of them have it.
func (w *worker) Notice(_ context.Context, notice simbox.Notice) error {
	// Whoever sent an SMS waits for its report; nobody else gets one.
	if notice.Kind == simbox.KindReport {
		w.gateway.Report(notice.Report)
		w.box.Release(notice.ID)
		return nil
	}

	// Resolve routing once; an unknown SIM is retained privately without a default recipient.
	route, known := w.config.Route(notice.ICCID)
	var recipients []queue.Recipient
	var parts []string
	if known {
		// Copy the route's recipients into queue-owned delivery targets.
		recipients = make([]queue.Recipient, 0, len(route.Recipients))
		for _, recipient := range route.Recipients {
			recipients = append(recipients, queue.Recipient{ChatID: recipient})
		}

		// Label with the configured name, else the SIM's own number, else the routed ICCID's last digits.
		label := route.Label(w.config.Language, notice.OwnNumber)
		language := w.config.Language
		switch notice.Kind {
		case simbox.KindSMS:
			parts = telegram.Format(telegram.Message{Language: language, Label: label, Sender: notice.Sender,
				Text: notice.Text})
		case simbox.KindCall:
			parts = []string{telegram.FormatCall(telegram.Call{Language: language, Label: label, Number: notice.Sender})}
		case simbox.KindMMS:
			parts = []string{telegram.FormatMMS(telegram.MMS{Language: language, Label: label,
				Sender: notice.Sender, Subject: notice.MMS.Subject,
				SubjectUndisplayable: notice.MMS.SubjectUndisplayable,
				Size:                 notice.MMS.Size, Expiry: notice.MMS.Expiry})}
		case simbox.KindIncomplete:
			parts = []string{telegram.FormatIncomplete(telegram.Message{Language: language, Label: label, Sender: notice.Sender},
				notice.Leftover)}
		default:
			return errors.New("unsupported notification kind")
		}
	}

	// Retain the notification in RAM; an unknown SIM stays quarantined until a restart adds its route.
	id, created, err := w.queue.Accept(queue.Message{SourceKey: notice.ID, SIMID: notice.ICCID,
		Sender: notice.Sender, Text: notice.Text, Timestamp: notice.Time}, recipients, parts)
	if err != nil {
		return fmt.Errorf("queue incoming notification: %w", err)
	}
	if !created {
		return nil
	}
	if !known {
		w.log.Warn("notification quarantined; SIM has no configured recipients", "message_id", id, "sim_suffix", simSuffix(notice.ICCID))
		return nil
	}
	w.log.Info("notification queued in memory", "message_id", id, "sim_suffix", simSuffix(notice.ICCID),
		"kind", notice.Kind, "destinations", len(recipients))
	select {
	case w.wake <- struct{}{}:
	default:
	}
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
				keyboard = telegram.NoticeKeyboard(w.config.Language, text, w.config.Calls() && !route.CallsOff())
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
				source, err := w.queue.Delivered(delivery.ID)
				if err != nil {
					return err
				}
				w.log.Info("Telegram delivery confirmed", "delivery_id", delivery.ID)
				if source != "" {
					w.box.Release(source)
					w.log.Info("notification delivered to all recipients; source released", "message_id", delivery.MessageID)
				}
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

// simSuffix returns an ICCID's last four digits, which identify a SIM without exposing it.
func simSuffix(iccid string) string {
	return iccid[max(len(iccid)-4, 0):]
}
