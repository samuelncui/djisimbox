package local

import (
	"context"
	"maps"
	"time"

	"github.com/samuelncui/djisimbox/internal/modem"
	"github.com/samuelncui/djisimbox/internal/simbox"
)

// take receives what came in on a modem. It comes here again at every look at the modem, as long as it is there.
func (b *Box) take(ctx context.Context, m modem.Message) error {
	// The latest version counts: it tells when the original is known to be gone.
	b.mu.Lock()
	if _, gone := b.deleted[m.SourceKey]; gone {
		b.mu.Unlock()
		return nil // It was read before it was deleted.
	}
	_, known := b.originals[m.SourceKey]
	b.originals[m.SourceKey] = m
	b.mu.Unlock()
	if b.releases.Has(m.SourceKey) {
		return b.delete(ctx, m.SourceKey)
	}
	if known {
		return nil
	}

	// A call is also there to be answered, apart from its notice.
	if m.Kind == modem.IncomingCall {
		b.rings(m)
	}
	b.inbox.Put(m.SourceKey, notice(m))
	return nil
}

// Release deletes the original of a notice, now or when it comes up. The latter happens when the notice was given out
// before this program was started again.
func (b *Box) Release(id string) {
	b.mu.Lock()
	_, original := b.originals[id]
	b.mu.Unlock()
	if !original && b.inbox.Has(id) {
		b.inbox.Remove(id)
		return
	}
	b.releases.Put(id, id)
}

// delete removes the original of a notice from its modem.
func (b *Box) delete(ctx context.Context, id string) error {
	// Taking it out of the list keeps it from being deleted twice at the same time.
	b.mu.Lock()
	m, known := b.originals[id]
	delete(b.originals, id)
	b.mu.Unlock()
	if !known {
		return nil
	}
	err := b.modems.Delete(ctx, m)
	b.mu.Lock()
	if err != nil {
		if _, newer := b.originals[id]; !newer {
			b.originals[id] = m
		}
		b.mu.Unlock()
		b.log.Warn("original not deleted yet", "modem", m.Modem, "error", err)
		return err
	}
	b.deleted[id] = time.Now()
	maps.DeleteFunc(b.deleted, func(_ string, at time.Time) bool { return time.Since(at) > keepDeleted })
	b.mu.Unlock()
	b.inbox.Remove(id)
	b.releases.Remove(id)
	return nil
}

// keepDeleted is far longer than the modem client needs from reading something to handing it over.
const keepDeleted = 10 * time.Minute

var kinds = map[modem.Kind]simbox.Kind{modem.SMS: simbox.KindSMS, modem.MMS: simbox.KindMMS,
	modem.IncompleteSMS: simbox.KindIncomplete, modem.IncomingCall: simbox.KindCall}

func notice(m modem.Message) simbox.Notice {
	return simbox.Notice{ID: m.SourceKey, Kind: kinds[m.Kind], ICCID: m.SIMID, OwnNumber: m.OwnNumber, Sender: m.Sender, Text: m.Text,
		Time: m.Timestamp, Leftover: m.Leftover, MMS: simbox.MMS{Subject: m.MMS.Subject, SubjectUndisplayable: m.MMS.SubjectUndisplayable,
			Size: m.MMS.Size, Expiry: m.MMS.Expiry}}
}
