package modem

import (
	"bufio"
	"context"
	"os/exec"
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
	o.v.record("Create:" + number + ":" + text)
	return root + "/SMS/5", nil
}

func (o fakeMessaging) Delete(path dbus.ObjectPath) *dbus.Error {
	o.v.record("DeleteSMS:" + string(path))
	return nil
}

type fakeSMS struct{ v *fakeVoice }

func (o fakeSMS) Send() *dbus.Error { o.v.record("Send"); return nil }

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

// TestCallControlContract checks call control against ModemManager's D-Bus signatures.
func TestCallControlContract(t *testing.T) {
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
	v := &fakeVoice{state: CallRingingIn}
	modemPath, callPath := root+"/Modem/0", root+"/Call/7"
	for _, export := range []struct {
		value any
		path  dbus.ObjectPath
		iface string
	}{
		{fakeVoiceObject{v}, modemPath, voiceIF},
		{fakeCallObject{v}, callPath, callIF},
		{fakeCallProperties{v}, callPath, propertiesIF},
		{fakeMessaging{v}, modemPath, messagingIF},
		{fakeSMS{v}, root + "/SMS/5", smsIF},
	} {
		if err := server.Export(export.value, export.path, export.iface); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := server.RequestName(service, dbus.NameFlagDoNotQueue); err != nil {
		t.Fatal(err)
	}

	conn, err := dbus.Connect(address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	c := &Client{conn: conn}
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
	if err := c.SendSMS(ctx, modemPath, "+6591234567", "你好"); err != nil {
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
