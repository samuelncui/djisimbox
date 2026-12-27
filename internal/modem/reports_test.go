package modem

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

// fakeReference exports the reference the network gave the sent SMS.
type fakeReference struct{ v *fakeVoice }

func (o fakeReference) Get(iface, name string) (dbus.Variant, *dbus.Error) {
	if iface != smsIF || name != "MessageReference" {
		return dbus.Variant{}, dbus.NewError("org.freedesktop.DBus.Error.UnknownProperty", nil)
	}
	o.v.record("Reference")
	return dbus.MakeVariant(uint32(7)), nil
}

func TestSendSMSAsksForAReport(t *testing.T) {
	modemPath := root + "/Modem/0"
	for _, refuse := range []bool{false, true} {
		v := &fakeVoice{}
		c := controlFixture(t, []fakeExport{
			{fakeMessaging{v}, modemPath, messagingIF},
			{fakeSMS{v: v, refuse: refuse}, root + "/SMS/5", smsIF},
			{fakeReference{v}, root + "/SMS/5", propertiesIF},
		})
		c.wake = make(chan struct{}, 1)
		if err := c.SendSMS(context.Background(), modemPath, "+6591234567", "hi", func(DeliveryReport) {}); (err != nil) != refuse {
			t.Fatal(err)
		}

		// The reference is read while the message still exists, and only when it was sent.
		want := []string{"Create:+6591234567:hi (report)", "Send", "Reference", "DeleteSMS:/org/freedesktop/ModemManager1/SMS/5"}
		if refuse {
			want = slices.Delete(want, 2, 3)
		}
		v.mu.Lock()
		if !slices.Equal(v.calls, want) {
			t.Errorf("methods = %v, want %v", v.calls, want)
		}
		v.mu.Unlock()

		// Only a sent SMS waits for its report. Reports are held back no longer, and are read again at once.
		if _, found := c.sent[reportKey{modemPath, 7}]; found == refuse || len(c.sending) != 0 || len(c.wake) != 1 {
			t.Errorf("refused %t: sent %v, sending %v, wake %d", refuse, c.sent, c.sending, len(c.wake))
		}
	}
}

func TestReportsReachTheSender(t *testing.T) {
	ctx, c, manager := smsFixture(t)
	manager.state.Store(smsReceived)
	modemPath := root + "/Modem/0"
	var got []DeliveryOutcome
	report := func(r DeliveryReport) {
		if r.After < time.Hour || r.After > 2*time.Hour {
			t.Errorf("reported %v after the SMS was sent", r.After)
		}
		got = append(got, r.Outcome)
	}
	read := func(status uint32) {
		t.Helper()
		manager.report.Store(&status)
		if err := c.reconcile(ctx, func(_ context.Context, message Message) error {
			t.Errorf("report handed over as a message: %+v", message)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(what string, deletes int64, want ...DeliveryOutcome) {
		t.Helper()
		if !slices.Equal(got, want) || manager.deletes.Load() != deletes {
			t.Fatalf("%s: outcomes %v, deletes %d; want %v, %d", what, got, manager.deletes.Load(), want, deletes)
		}
	}

	// A report can overtake the answer to the send; it then waits on the modem, and is not taken for that of
	// an older SMS with the same reference.
	c.sent = map[reportKey]sentSMS{{modemPath, 7}: {at: time.Now().Add(-time.Hour), report: report}}
	c.sendStarted(modemPath)
	read(0x30)
	expect("while sending", 0)
	c.sending = nil

	// That the network keeps trying is told once and leaves the SMS waiting; the final outcome ends that.
	read(0x30)
	read(0x31)
	expect("retrying", 2, DeliveryRetrying)
	read(0)
	expect("delivered", 3, DeliveryRetrying, Delivered)

	// A report nobody waits for, as after a restart, is only removed.
	read(0x41)
	expect("unknown SMS", 4, DeliveryRetrying, Delivered)
}

func TestOutcomeOf(t *testing.T) {
	for status, want := range map[uint32]DeliveryOutcome{0: Delivered, 1: DeliveryUnconfirmed, 2: DeliveryUnconfirmed,
		0x20: DeliveryRetrying, 0x3f: DeliveryRetrying, 0x40: Undelivered, 0x65: Undelivered, 0x100: DeliveryUnconfirmed} {
		if got := outcomeOf(status); got != want {
			t.Errorf("status %#x: %d, want %d", status, got, want)
		}
	}
}
