package modem

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"os/exec"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

func TestIncompleteSMSWaits(t *testing.T) {
	// Only an incoming multipart SMS still receiving is waiting, from when it was first seen; its timestamp
	// does not matter.
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	device := Device{Path: root + "/Modem/0", owner: ":1.2"}
	path := root + "/SMS/0"
	for _, tc := range []struct {
		name  string
		state uint32
		kind  uint32
		want  time.Duration
	}{
		{"incomplete", smsReceiving, pduDeliver, 25 * time.Hour},
		{"complete", smsReceived, pduDeliver, 0},
		{"status report", smsReceiving, 3, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Client{}
			values := map[string]dbus.Variant{"State": dbus.MakeVariant(tc.state), "PduType": dbus.MakeVariant(tc.kind),
				"Timestamp": dbus.MakeVariant("2026-10-01T00:00:00+00")}
			if got := c.waited(device, path, values, now); got != 0 {
				t.Fatalf("waited %v when first seen", got)
			}
			if got := c.waited(device, path, values, now.Add(25*time.Hour)); got != tc.want {
				t.Fatalf("waited %v, want %v", got, tc.want)
			}
		})
	}

	// An object that is gone is forgotten, so a reused path starts a new wait.
	c := &Client{}
	values := map[string]dbus.Variant{"State": dbus.MakeVariant(smsReceiving), "PduType": dbus.MakeVariant(pduDeliver)}
	c.waited(device, path, values, now)
	c.forgetGone(device, nil)
	if len(c.incomplete) != 0 || c.waited(device, path, values, now.Add(25*time.Hour)) != 0 {
		t.Fatal("a gone object kept its first-seen time")
	}
}

func TestReconcileRemovesStaleIncompleteSMS(t *testing.T) {
	// An SMS that nobody was told about is deleted from the modem only after a day of being observed incomplete,
	// however old it is, and is never handed to the application.
	ctx, c, manager := smsFixture(t)
	manager.stamp.Store(time.Now().Add(-25 * time.Hour).Format(time.RFC3339))
	devices, err := c.Devices(ctx)
	if err != nil || len(devices) != 1 {
		t.Fatalf("devices=%v err=%v", devices, err)
	}
	reconcile := func(deletes int64) {
		t.Helper()
		handled := 0
		err := c.reconcileMessages(ctx, devices[0], func(context.Context, Message) error {
			handled++
			return nil
		})
		if err != nil || handled != 0 || manager.deletes.Load() != deletes {
			t.Fatalf("err=%v handled=%d deletes=%d, want deletes=%d", err, handled, manager.deletes.Load(), deletes)
		}
	}

	// A late delivery is kept when first seen.
	reconcile(0)
	if len(c.incomplete) != 1 {
		t.Fatalf("first-seen times = %v", c.incomplete)
	}

	// Age the observation past the limit.
	c.age(25 * time.Hour)
	reconcile(1)
}

// age makes every incomplete SMS first seen that much earlier.
func (c *Client) age(by time.Duration) {
	for key, sms := range c.incomplete {
		sms.since = sms.since.Add(-by)
		c.incomplete[key] = sms
	}
}

func TestIncompleteSMSIsReportedOnceAndStillFollows(t *testing.T) {
	ctx, c, manager := smsFixture(t)
	sent := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	manager.stamp.Store(sent.Format(time.RFC3339))
	var got []Message
	deliver := false
	reconcile := func(want ...Kind) {
		t.Helper()
		got = nil
		if err := c.reconcile(ctx, func(ctx context.Context, message Message) error {
			got = append(got, message)
			if deliver {
				return c.Delete(ctx, message)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		kinds := make([]Kind, 0, len(got))
		for _, message := range got {
			kinds = append(kinds, message.Kind)
		}
		if !slices.Equal(kinds, want) {
			t.Fatalf("handed over %v, want %v", kinds, want)
		}
	}

	// Parts may take a while; only after an hour is the SMS reported, with its time and without a text.
	reconcile()
	c.age(59 * time.Minute)
	reconcile()
	c.age(2 * time.Minute)
	reconcile(IncompleteSMS, IncompleteSMS) // When found, and with the notices that wait for delivery.
	report := got[0]
	if report.Text != "" || !report.Timestamp.Equal(sent) || report.SIMID == "" || report.Leftover {
		t.Fatalf("report %+v", report)
	}

	// It is offered until delivered, then not again, and leaves the SMS alone.
	deliver = true
	reconcile(IncompleteSMS)
	reconcile()
	if len(c.notices) != 0 || manager.deletes.Load() != 0 {
		t.Fatalf("notices %v, deletes %d", c.notices, manager.deletes.Load())
	}

	// The SMS itself follows as its own source once it is complete.
	manager.state.Store(smsReceived)
	reconcile(SMS)
	if got[0].Text == "" || got[0].SourceKey == report.SourceKey || manager.deletes.Load() != 1 {
		t.Fatalf("SMS %+v, deletes %d", got[0], manager.deletes.Load())
	}
}

func TestALeftoverPartIsReportedOnceAndRemoved(t *testing.T) {
	// The network had delivered a part of a two days old SMS twice. It shows up when the stored messages are read again.
	ctx, c, manager := smsFixture(t)
	manager.stamp.Store(time.Now().Add(-48 * time.Hour).Format(time.RFC3339))
	var got []Message
	reconcile := func() {
		t.Helper()
		got = nil
		if err := c.reconcile(ctx, func(ctx context.Context, message Message) error {
			got = append(got, message)
			return c.Delete(ctx, message)
		}); err != nil {
			t.Fatal(err)
		}
	}

	// It could also be an SMS that waited in the network, so its parts get the same hour as others.
	reconcile()
	c.age(59 * time.Minute)
	reconcile()
	if len(got) != 0 || manager.deletes.Load() != 0 {
		t.Fatalf("handed over %+v, deletes %d", got, manager.deletes.Load())
	}
	c.age(2 * time.Minute)
	reconcile()
	if len(got) != 1 || got[0].Kind != IncompleteSMS || !got[0].Leftover || manager.deletes.Load() != 0 {
		t.Fatalf("handed over %+v, deletes %d", got, manager.deletes.Load())
	}
	reconcile()
	if len(got) != 0 || manager.deletes.Load() != 1 {
		t.Errorf("handed over %+v, deletes %d", got, manager.deletes.Load())
	}
}

func TestALeftoverPartStaysUntilItsNoticeIsDelivered(t *testing.T) {
	// Telegram cannot be reached at first, so the notice waits in the queue.
	ctx, c, manager := smsFixture(t)
	manager.stamp.Store(time.Now().Add(-48 * time.Hour).Format(time.RFC3339))
	deliver := false
	reconcile := func(deletes int64) {
		t.Helper()
		if err := c.reconcile(ctx, func(ctx context.Context, message Message) error {
			if deliver {
				return c.Delete(ctx, message)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if got := manager.deletes.Load(); got != deletes {
			t.Fatalf("%d deletes, want %d", got, deletes)
		}
	}
	reconcile(0)
	c.age(61 * time.Minute)
	reconcile(0)
	reconcile(0)
	deliver = true
	reconcile(0) // Delivers the notice.
	reconcile(1)
}

func TestAnSMSAnnouncedAsIncompleteGetsItsDay(t *testing.T) {
	// It waited in the network for most of a day, so its timestamp passes a day soon after the notice.
	ctx, c, manager := smsFixture(t)
	manager.stamp.Store(time.Now().Add(-23 * time.Hour).Format(time.RFC3339))
	var got []Message
	reconcile := func() {
		t.Helper()
		if err := c.reconcile(ctx, func(ctx context.Context, message Message) error {
			got = append(got, message)
			return c.Delete(ctx, message)
		}); err != nil {
			t.Fatal(err)
		}
	}
	reconcile()
	c.age(61 * time.Minute)
	reconcile()
	if len(got) != 1 || got[0].Leftover {
		t.Fatalf("handed over %+v", got)
	}

	// The notice said that the SMS has a day, so it stays although it is old by now.
	for key, sms := range c.incomplete {
		sms.sent = sms.sent.Add(-3 * time.Hour)
		c.incomplete[key] = sms
	}
	c.age(3 * time.Hour)
	reconcile()
	if manager.deletes.Load() != 0 {
		t.Fatal("deleted before its day was over")
	}
	c.age(21 * time.Hour)
	reconcile()
	if len(got) != 1 || manager.deletes.Load() != 1 {
		t.Fatalf("handed over %+v, deletes %d", got, manager.deletes.Load())
	}
}

func smsFixture(t *testing.T) (context.Context, *Client, *fakeManager) {
	t.Helper()
	// Serve one receiving SMS on a private bus; no voice objects replace the messaging properties.
	path, err := exec.LookPath("dbus-daemon")
	if err != nil {
		t.Skip("dbus-daemon is required for the isolated D-Bus contract test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	process := exec.CommandContext(ctx, path, "--session", "--nofork", "--print-address=1")
	out, err := process.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = process.Process.Kill(); _ = process.Wait() })
	reader := bufio.NewScanner(out)
	if !reader.Scan() {
		t.Fatal("private bus did not publish an address")
	}

	// Connect the client under test to the synthetic ModemManager.
	manager := fakeService(t, reader.Text(), smsReceiving)
	conn, err := dbus.Connect(reader.Text())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return ctx, &Client{conn: conn, bootID: "synthetic-boot", log: slog.New(slog.NewJSONHandler(io.Discard, nil)),
		wake: make(chan struct{}, 1)}, manager
}

func TestNewSMSDoesNotWaitForOtherSignals(t *testing.T) {
	// The SMS is not complete at startup, so only a signal can bring it in. A call rings from
	// then on, reported without its number so far.
	parent, c, manager := smsFixture(t)
	ctx, cancel := context.WithCancel(parent)
	var ringing atomic.Bool
	manager.voice.Store(true)
	callsRead := make(chan struct{}, 1)
	objects := modemProperties{messagingIF: func() map[string]dbus.Variant {
		return map[string]dbus.Variant{"Messages": dbus.MakeVariant([]dbus.ObjectPath{root + "/SMS/0"})}
	}, voiceIF: func() map[string]dbus.Variant {
		calls := []dbus.ObjectPath{}
		if ringing.Load() {
			calls = append(calls, root+"/Call/0")
		}
		select {
		case callsRead <- struct{}{}:
		default:
		}
		return map[string]dbus.Variant{"Calls": dbus.MakeVariant(calls)}
	}}
	call := fakeProperties{callIF, func() map[string]dbus.Variant {
		return map[string]dbus.Variant{"Direction": dbus.MakeVariant(callIncoming), "State": dbus.MakeVariant(callRingingIn)}
	}}
	if err := manager.conn.Export(objects, root+"/Modem/0", propertiesIF); err != nil {
		t.Fatal(err)
	}
	if err := manager.conn.Export(call, root+"/Call/0", propertiesIF); err != nil {
		t.Fatal(err)
	}
	messages := make(chan Message, 4)
	done := make(chan error, 1)
	go func() {
		done <- c.Run(ctx, func(_ context.Context, message Message) error {
			messages <- message
			return nil
		})
	}()
	select {
	case <-callsRead:
	case <-ctx.Done():
		t.Fatal("startup snapshot missing")
	}

	// Property updates arriving all the time keep putting off the reconciliation they ask for.
	ringing.Store(true)
	emitting := make(chan struct{})
	go func() {
		defer close(emitting)
		for {
			_ = manager.conn.Emit(root+"/Modem/0", propertiesIF+".PropertiesChanged", modemIF,
				map[string]dbus.Variant{"AccessTechnologies": dbus.MakeVariant(uint32(1))}, []string{})
			select {
			case <-ctx.Done():
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}()

	// A new SMS is read all the same, and the call is left until its number can be there.
	manager.state.Store(smsReceived)
	if err := manager.conn.Emit(root+"/Modem/0", messagingIF+".Added", dbus.ObjectPath(root+"/SMS/0"), true); err != nil {
		t.Fatal(err)
	}
	select {
	case message := <-messages:
		if message.Kind != SMS || message.Text != "你好 🌍" {
			t.Errorf("kind %d, text %q", message.Kind, message.Text)
		}
	case <-ctx.Done():
		t.Error("the new SMS waited for the other signals")
	}
	select {
	case message := <-messages:
		if message.Kind == IncomingCall {
			t.Error("the call was read before its number could arrive")
		}
	case <-time.After(50 * time.Millisecond):
	}
	cancel()
	<-emitting
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// modemProperties serves several interfaces of one modem object.
type modemProperties map[string]func() map[string]dbus.Variant

func (p modemProperties) GetAll(iface string) (map[string]dbus.Variant, *dbus.Error) {
	values, found := p[iface]
	if !found {
		return nil, dbus.NewError("org.freedesktop.DBus.Error.UnknownInterface", nil)
	}
	return values(), nil
}
