package modem

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

// storedSMS is a modem that holds one long SMS and, when asked to, a complete one and a call. Enabling it
// gives the long SMS a new object, complete when the missing part is stored.
type storedSMS struct {
	mu       sync.Mutex
	enabled  []bool
	failures int // How many times enabling fails.
	stored   bool
	path     dbus.ObjectPath
	state    uint32
	complete bool
	// unreadable lists an SMS without an object.
	unreadable bool
	calls      []dbus.ObjectPath
}

func (s *storedSMS) Enable(enable bool) *dbus.Error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.enabled = append(s.enabled, enable)
	if enable && s.failures > 0 {
		s.failures--
		return dbus.NewError("org.freedesktop.ModemManager1.Error.Core.Failed", nil)
	}
	if enable {
		s.path = root + "/SMS/7"
		if s.stored {
			s.state = smsReceived
		}
	}
	return nil
}

func rereadFixture(t *testing.T) (context.Context, *Client, *storedSMS) {
	t.Helper()
	ctx, c, manager := smsFixture(t)
	manager.voice.Store(true)
	s := &storedSMS{path: root + "/SMS/0", state: smsReceiving}
	locked := func(read func() map[string]dbus.Variant) func() map[string]dbus.Variant {
		return func() map[string]dbus.Variant {
			s.mu.Lock()
			defer s.mu.Unlock()
			return read()
		}
	}
	long := fakeProperties{smsIF, locked(func() map[string]dbus.Variant {
		return map[string]dbus.Variant{"State": dbus.MakeVariant(s.state), "PduType": dbus.MakeVariant(pduDeliver),
			"Number": dbus.MakeVariant("10086"), "Text": dbus.MakeVariant("long"), "Timestamp": dbus.MakeVariant("2026-10-22T12:00:00+08")}
	})}
	for _, export := range []fakeExport{
		{s, root + "/Modem/0", modemIF},
		{modemProperties{messagingIF: locked(func() map[string]dbus.Variant {
			paths := []dbus.ObjectPath{s.path}
			if s.complete {
				paths = append(paths, root+"/SMS/5")
			}
			if s.unreadable {
				paths = append(paths, root+"/SMS/99")
			}
			return map[string]dbus.Variant{"Messages": dbus.MakeVariant(paths)}
		}), voiceIF: locked(func() map[string]dbus.Variant {
			return map[string]dbus.Variant{"Calls": dbus.MakeVariant(append([]dbus.ObjectPath{}, s.calls...))}
		})}, root + "/Modem/0", propertiesIF},
		{long, root + "/SMS/0", propertiesIF},
		{long, root + "/SMS/7", propertiesIF},
		{fakeProperties{smsIF, func() map[string]dbus.Variant {
			return map[string]dbus.Variant{"State": dbus.MakeVariant(smsReceived), "PduType": dbus.MakeVariant(pduDeliver),
				"Text": dbus.MakeVariant("short")}
		}}, root + "/SMS/5", propertiesIF},
	} {
		if err := manager.conn.Export(export.value, export.path, export.iface); err != nil {
			t.Fatal(err)
		}
	}
	return ctx, c, s
}

// read runs one snapshot of the SMS and returns the texts handed over.
func (s *storedSMS) read(ctx context.Context, t *testing.T, c *Client) (texts []string) {
	t.Helper()
	devices, err := c.Devices(ctx)
	if err != nil || len(devices) != 1 {
		t.Fatalf("devices %v, %v", devices, err)
	}
	if err := c.reconcileMessages(ctx, devices[0], func(_ context.Context, message Message) error {
		texts = append(texts, message.Text)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return texts
}

func (s *storedSMS) toggles() []bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.enabled)
}

func TestAPartThatWasMissedIsReadAgain(t *testing.T) {
	ctx, c, s := rereadFixture(t)
	s.stored = true // Before anything reads it.

	// Parts get time to arrive by themselves; then the modem's list is read again and has them all.
	s.read(ctx, t, c)
	c.age(50 * time.Second)
	if got := s.read(ctx, t, c); len(got) != 0 || len(s.toggles()) != 0 {
		t.Fatalf("handed over %q, enabled %v", got, s.toggles())
	}
	c.age(20 * time.Second)
	if got := s.read(ctx, t, c); !slices.Equal(got, []string{"long"}) || !slices.Equal(s.toggles(), []bool{false, true}) {
		t.Fatalf("handed over %q, enabled %v", got, s.toggles())
	}
}

func TestAPartThatNeverCameIsLookedForOnce(t *testing.T) {
	ctx, c, s := rereadFixture(t)
	s.read(ctx, t, c)
	c.age(30 * time.Minute)
	s.read(ctx, t, c)
	c.age(20 * time.Minute)
	s.read(ctx, t, c)
	if got := s.toggles(); len(got) != 2 {
		t.Fatalf("enabled %v", got)
	}

	// Its new object goes on with the wait of the old one.
	if len(c.incomplete) != 1 {
		t.Fatalf("incomplete %v", c.incomplete)
	}
	for key, sms := range c.incomplete {
		if waited := time.Since(sms.since); key.path != root+"/SMS/7" || waited < 50*time.Minute || waited > 51*time.Minute {
			t.Fatalf("%s waited %v", key.path, waited)
		}
	}
}

func TestAFailedEnableIsNotRepeated(t *testing.T) {
	ctx, c, s := rereadFixture(t)
	s.read(ctx, t, c)
	c.age(30 * time.Minute)
	s.mu.Lock()
	s.failures = 1
	s.mu.Unlock()
	devices, err := c.Devices(ctx)
	if err != nil {
		t.Fatal(err)
	}
	discard := func(context.Context, Message) error { return nil }
	if err := c.reconcileMessages(ctx, devices[0], discard); err == nil {
		t.Fatal("the failure is not reported")
	}

	// The next reconciliation enables the modem, which gives the SMS a new object with the same history.
	if err := s.Enable(true); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		s.read(ctx, t, c)
		c.age(5 * time.Minute)
	}
	if got := s.toggles(); !slices.Equal(got, []bool{false, true, true}) || len(c.reread) != 0 {
		t.Fatalf("enabled %v, history %v", got, c.reread)
	}
	for _, sms := range c.incomplete {
		if waited := time.Since(sms.since); waited < 45*time.Minute {
			t.Fatalf("waited %v", waited)
		}
	}
}

func TestOnlyTheSameSMSHasAHistory(t *testing.T) {
	device := Device{owner: ":1.2", Path: root + "/Modem/0"}
	sent := time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)
	old := incompleteSMS{sender: "10086", sent: sent, reread: true}
	c := &Client{reread: map[modemKey][]incompleteSMS{{device.owner, device.Path}: {old}}}
	for _, test := range []struct {
		sender string
		sent   time.Time
		want   bool
	}{{"10086", sent.Add(2 * time.Second), true}, {"10086", sent.Add(time.Hour), false}, {"10010", sent, false}} {
		if got := c.history(device, incompleteSMS{sender: test.sender, sent: test.sent}); got.reread != test.want {
			t.Errorf("%s at %v: %+v", test.sender, test.sent, got)
		}
	}
}

func TestReadingAgainDisturbsNothing(t *testing.T) {
	for name, busy := range map[string]func(*Client, *storedSMS){
		"SMS to deliver":          func(_ *Client, s *storedSMS) { s.complete = true },
		"call":                    func(_ *Client, s *storedSMS) { s.calls = []dbus.ObjectPath{root + "/Call/1"} },
		"SMS going out":           func(c *Client, _ *storedSMS) { c.sendStarted(root + "/Modem/0") },
		"SMS that cannot be read": func(_ *Client, s *storedSMS) { s.unreadable = true },
	} {
		t.Run(name, func(t *testing.T) {
			ctx, c, s := rereadFixture(t)
			s.read(ctx, t, c)
			c.age(2 * time.Minute)
			s.mu.Lock()
			busy(c, s)
			s.mu.Unlock()
			s.read(ctx, t, c)
			if got := s.toggles(); len(got) != 0 {
				t.Fatalf("enabled %v", got)
			}

			// It is only put off.
			s.mu.Lock()
			s.complete, s.unreadable, s.calls, c.sending = false, false, nil, nil
			s.mu.Unlock()
			s.read(ctx, t, c)
			if got := s.toggles(); len(got) != 2 {
				t.Fatalf("enabled %v afterwards", got)
			}
		})
	}
}
