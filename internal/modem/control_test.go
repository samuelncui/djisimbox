package modem

import (
	"bufio"
	"context"
	"errors"
	"os/exec"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

// fakeVoice exports ModemManager's Voice and Call methods with their real signatures.
type fakeVoice struct {
	mu      sync.Mutex
	numbers []string
	calls   []string // method names in order
	state   int32
	deleted []dbus.ObjectPath
}

func (v *fakeVoice) record(method string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.calls = append(v.calls, method)
}

type fakeVoiceObject struct{ v *fakeVoice }

func (o fakeVoiceObject) CreateCall(properties map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	o.v.mu.Lock()
	defer o.v.mu.Unlock()
	number, _ := properties["number"].Value().(string)
	o.v.numbers = append(o.v.numbers, number)
	return root + "/Call/7", nil
}

func (o fakeVoiceObject) DeleteCall(path dbus.ObjectPath) *dbus.Error {
	o.v.mu.Lock()
	defer o.v.mu.Unlock()
	o.v.deleted = append(o.v.deleted, path)
	return nil
}

type fakeMessaging struct{ v *fakeVoice }

func (o fakeMessaging) Create(properties map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	number, _ := properties["number"].Value().(string)
	text, _ := properties["text"].Value().(string)
	if wanted, _ := properties["delivery-report-request"].Value().(bool); wanted {
		text += " (report)"
	}
	o.v.record("Create:" + number + ":" + text)
	return root + "/SMS/5", nil
}

func (o fakeMessaging) Delete(path dbus.ObjectPath) *dbus.Error {
	o.v.record("DeleteSMS:" + string(path))
	return nil
}

type fakeSMS struct {
	v *fakeVoice
	// refuse makes the modem refuse the SMS.
	refuse bool
	// hold, when set, delays the answer to Send until it is closed.
	hold chan struct{}
}

func (o fakeSMS) Send() *dbus.Error {
	o.v.record("Send")
	if o.hold != nil {
		<-o.hold
	}
	if o.refuse {
		return dbus.NewError(service+".Error.Core.WrongState", nil)
	}
	return nil
}

type fakeCallObject struct{ v *fakeVoice }

func (o fakeCallObject) Start() *dbus.Error  { o.v.record("Start"); return nil }
func (o fakeCallObject) Accept() *dbus.Error { o.v.record("Accept"); return nil }

func (o fakeCallObject) Hangup() *dbus.Error {
	o.v.record("Hangup")
	o.v.mu.Lock()
	defer o.v.mu.Unlock()
	if o.v.state == CallTerminated {
		return dbus.NewError("org.freedesktop.ModemManager1.Error.Core.WrongState", nil)
	}
	o.v.state = CallTerminated
	return nil
}

func (o fakeCallObject) SendDtmf(digits string) *dbus.Error {
	o.v.record("SendDtmf:" + digits)
	return nil
}

type fakeCallProperties struct{ v *fakeVoice }

func (p fakeCallProperties) Get(iface, name string) (dbus.Variant, *dbus.Error) {
	if iface != callIF || name != "State" {
		return dbus.Variant{}, dbus.NewError("org.freedesktop.DBus.Error.UnknownProperty", nil)
	}
	p.v.mu.Lock()
	defer p.v.mu.Unlock()
	return dbus.MakeVariant(p.v.state), nil
}

type fakeExport struct {
	value any
	path  dbus.ObjectPath
	iface string
}

// controlFixture serves the exports as ModemManager on a private bus and returns a connected client.
func controlFixture(t *testing.T, exports []fakeExport) *Client {
	t.Helper()
	// Start a private bus.
	path, err := exec.LookPath("dbus-daemon")
	if err != nil {
		t.Skip("dbus-daemon is required for the isolated D-Bus contract test")
	}
	busCtx, stopBus := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(stopBus)
	process := exec.CommandContext(busCtx, path, "--session", "--nofork", "--print-address=1")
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
	address := reader.Text()

	// Export the fake service.
	server, err := dbus.Connect(address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	for _, export := range exports {
		if err := server.Export(export.value, export.path, export.iface); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := server.RequestName(service, dbus.NameFlagDoNotQueue); err != nil {
		t.Fatal(err)
	}

	// Connect the client under test.
	conn, err := dbus.Connect(address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return &Client{conn: conn}
}

// TestCallControlContract checks call control against ModemManager's D-Bus signatures.
func TestCallControlContract(t *testing.T) {
	v := &fakeVoice{state: CallRingingIn}
	modemPath, callPath := root+"/Modem/0", root+"/Call/7"
	c := controlFixture(t, []fakeExport{
		{fakeVoiceObject{v}, modemPath, voiceIF},
		{fakeCallObject{v}, callPath, callIF},
		{fakeCallProperties{v}, callPath, propertiesIF},
		{fakeMessaging{v}, modemPath, messagingIF},
		{fakeSMS{v: v}, root + "/SMS/5", smsIF},
	})
	ctx := context.Background()

	if state, err := c.CallState(ctx, callPath); err != nil || state != CallRingingIn {
		t.Fatalf("state = %d, %v", state, err)
	}
	if err := c.Accept(ctx, callPath); err != nil {
		t.Fatal(err)
	}
	if err := c.SendDTMF(ctx, callPath, "12#"); err != nil {
		t.Fatal(err)
	}
	if err := c.Hangup(ctx, callPath); err != nil {
		t.Fatal(err)
	}
	// Hanging up a call that already ended is not an error.
	if err := c.Hangup(ctx, callPath); err != nil {
		t.Fatalf("second hangup: %v", err)
	}
	dialed, err := c.Dial(ctx, modemPath, "+6591234567")
	if err != nil || dialed != callPath {
		t.Fatalf("dial = %s, %v", dialed, err)
	}
	if err := c.DeleteCall(ctx, modemPath, callPath); err != nil {
		t.Fatal(err)
	}
	if err := c.SendSMS(ctx, modemPath, "+6591234567", "你好", nil); err != nil {
		t.Fatal(err)
	}

	// A call ModemManager no longer exports reads as terminated.
	if state, err := c.CallState(ctx, root+"/Call/99"); err != nil || state != CallTerminated {
		t.Fatalf("missing call state = %d, %v", state, err)
	}

	v.mu.Lock()
	defer v.mu.Unlock()
	want := []string{"Accept", "SendDtmf:12#", "Hangup", "Hangup", "Start",
		"Create:+6591234567:你好", "Send", "DeleteSMS:/org/freedesktop/ModemManager1/SMS/5"}
	if len(v.calls) != len(want) {
		t.Fatalf("methods = %v, want %v", v.calls, want)
	}
	for i := range want {
		if v.calls[i] != want[i] {
			t.Fatalf("methods = %v, want %v", v.calls, want)
		}
	}
	if len(v.numbers) != 1 || v.numbers[0] != "+6591234567" || len(v.deleted) != 1 {
		t.Fatalf("numbers %v deleted %v", v.numbers, v.deleted)
	}
}

// TestSendSMSWithoutAnswer checks that a send ModemManager has not answered is reported as unknown and
// its message stays on the modem until the answer arrives.
func TestSendSMSWithoutAnswer(t *testing.T) {
	// Serve a modem whose Send answers only when released.
	v := &fakeVoice{}
	hold := make(chan struct{})
	modemPath := root + "/Modem/0"
	c := controlFixture(t, []fakeExport{
		{fakeMessaging{v}, modemPath, messagingIF},
		{fakeSMS{v: v, hold: hold}, root + "/SMS/5", smsIF},
	})

	// The caller gives up first.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	err := c.SendSMS(ctx, modemPath, "+6591234567", "text", nil)
	if !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("err = %v, want ErrOutcomeUnknown", err)
	}
	recorded := func() []string {
		v.mu.Lock()
		defer v.mu.Unlock()
		return slices.Clone(v.calls)
	}
	if got := recorded(); len(got) != 2 {
		t.Fatalf("methods before the answer = %v", got)
	}

	// The late answer releases the message.
	close(hold)
	for deadline := time.Now().Add(2 * time.Second); len(recorded()) < 3; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("message not deleted after the answer: %v", recorded())
		}
	}
}

func TestRefused(t *testing.T) {
	// Only an answer that says the SMS was not taken is a refusal; the rest may be on its way.
	for name, want := range map[string]bool{
		"org.freedesktop.ModemManager1.Error.Message.NoNetwork":          true,
		"org.freedesktop.ModemManager1.Error.MobileEquipment.NotAllowed": true,
		"org.freedesktop.ModemManager1.Error.Core.WrongState":            true,
		"org.freedesktop.DBus.Error.AccessDenied":                        true,
		"org.freedesktop.ModemManager1.Error.Message.NetworkTimeout":     false,
		"org.freedesktop.ModemManager1.Error.Message.MeFailure":          false,
		"org.freedesktop.ModemManager1.Error.Serial.ResponseTimeout":     false,
		"org.freedesktop.ModemManager1.Error.Core.Aborted":               false,
		"org.freedesktop.ModemManager1.Error.Core.Timeout":               false,
		"org.freedesktop.DBus.Error.NoReply":                             false,
	} {
		if got := refused(dbus.Error{Name: name}); got != want {
			t.Errorf("%s: refused = %v, want %v", name, got, want)
		}
	}
	if refused(errors.New("connection closed")) {
		t.Error("a broken bus connection does not say that the SMS was refused")
	}
}
