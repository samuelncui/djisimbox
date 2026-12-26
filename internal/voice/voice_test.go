package voice

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// adbDevices is `adb devices -l` with two unlocked modems connected.
const adbDevices = `List of devices attached
(no serial number)     device usb:1-1 transport_id:2
(no serial number)     device usb:4-1 transport_id:1
(no serial number)     offline usb:2-1 transport_id:9
`

// soundTree mirrors /sys/class/sound on the board: two modem cards and two on-board ones.
func soundTree(t *testing.T) (class, devices string) {
	t.Helper()
	dir := t.TempDir()
	devices = filepath.Join(dir, "devices", "platform", "soc")
	class = filepath.Join(dir, "class", "sound")
	for card, device := range map[string]string{
		"card0": "5096000.codec",
		"card1": "5200000.usb/usb4/4-1/4-1:1.7",
		"card2": "soc:ahub1_mach",
		"card3": "5101000.usb/usb1/1-1/1-1:1.7",
	} {
		target := filepath.Join(devices, device)
		if err := os.MkdirAll(target, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(class, card), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(class, card, "device")); err != nil {
			t.Fatal(err)
		}
	}
	// A sibling port name sharing a prefix must not match.
	if err := os.MkdirAll(filepath.Join(devices, "5101000.usb/usb1/1-10"), 0o755); err != nil {
		t.Fatal(err)
	}
	return class, devices
}

func fakeADB(out string, calls *[]string) ADB {
	return func(_ context.Context, args ...string) ([]byte, error) {
		*calls = append(*calls, strings.Join(args, " "))
		return []byte(out), nil
	}
}

func TestPair(t *testing.T) {
	class, devices := soundTree(t)
	var calls []string
	p := Pairer{ADB: fakeADB(adbDevices, &calls), SoundClass: class}

	for _, test := range []struct {
		usb       string
		transport int
		card      int
	}{
		{"5101000.usb/usb1/1-1", 2, 3},
		{"5200000.usb/usb4/4-1/", 1, 1},
	} {
		path, err := p.Pair(context.Background(), filepath.Join(devices, test.usb))
		if err != nil || path.Transport != test.transport || path.Card != test.card {
			t.Errorf("%s: got %+v, %v", test.usb, path, err)
		}
	}

	// An offline transport, a port with no card, and a prefix-sharing port do not pair.
	for _, usb := range []string{"5101000.usb/usb2/2-1", "5101000.usb/usb1/1-10", ""} {
		if usb != "" {
			usb = filepath.Join(devices, usb)
		}
		if path, err := p.Pair(context.Background(), usb); err == nil {
			t.Errorf("%q paired as %+v", usb, path)
		}
	}
}

func TestPairWithoutRuntime(t *testing.T) {
	class, devices := soundTree(t)
	var calls []string
	// ADB is up but the sound card is missing: the runtime is not loaded.
	if err := os.RemoveAll(filepath.Join(class, "card3")); err != nil {
		t.Fatal(err)
	}
	p := Pairer{ADB: fakeADB(adbDevices, &calls), SoundClass: class}
	_, err := p.Pair(context.Background(), filepath.Join(devices, "5101000.usb/usb1/1-1"))
	if err == nil || !strings.Contains(err.Error(), "runtime") {
		t.Fatalf("got %v", err)
	}

	// adb failing is reported as is.
	failing := Pairer{SoundClass: class, ADB: func(context.Context, ...string) ([]byte, error) {
		return nil, errors.New("adb devices: not running")
	}}
	if _, err := failing.Pair(context.Background(), filepath.Join(devices, "5101000.usb/usb1/1-1")); err == nil {
		t.Fatal("adb failure ignored")
	}
}

// fakeBridge puts an adb on PATH that plays the modem's bridge: the route session
// prints its output and runs until killall sends it SIGTERM. FAKE_ROUTE=fail makes
// the session fail before the route is active. Like adb, it would start a server of its own
// unless it is given one by address.
const fakeBridge = `#!/bin/sh
dir=$(dirname "$0")
case "$ADB_SERVER_SOCKET" in tcp:127.0.0.1:*) ;; *) echo "started a server" >> "$dir/calls";; esac
echo "$*" >> "$dir/calls"
case "$*" in
*--voice-route-session)
	if [ "$FAKE_ROUTE" = fail ]; then echo "pcm_open() failed"; exit 1; fi
	echo "pcm_open() /dev/snd/pcmC0D4c"
	trap 'echo stopped >> "$dir/calls"; exit 0' TERM
	echo $$ > "$dir/pid"
	echo "mavo-pcm-bridge[info]: VoLTE route session active on hw:0,4; send SIGTERM to stop"
	while :; do sleep 1 >/dev/null 2>&1 & wait $!; done;;
*killall*) kill -TERM "$(cat "$dir/pid")";;
esac
`

func fakeBridgeADB(t *testing.T) (calls func() string) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "adb"), []byte(fakeBridge), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() string {
		out, _ := os.ReadFile(filepath.Join(dir, "calls"))
		return strings.TrimSpace(string(out))
	}
}

func TestRoute(t *testing.T) {
	calls := fakeBridgeADB(t)
	path := Path{Transport: 2, Card: 3}

	// The route stays up until Close stops the bridge with SIGTERM.
	route, err := path.StartRoute()
	if err != nil {
		t.Fatal(err)
	}
	if err := route.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if closed(route.done) {
		t.Fatal("route ended right after it started")
	}
	if err := route.Close(context.Background(), RunADB); err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{
		"-t 2 shell /tmp/mavo-pcm-bridge.armv7 --voice-route-session",
		"-t 2 shell killall -TERM mavo-pcm-bridge.armv7",
		"stopped",
	}, "\n")
	if got := calls(); got != want {
		t.Fatalf("adb calls:\n%s", got)
	}

	// A bridge that fails is reported with its last output line.
	t.Setenv("FAKE_ROUTE", "fail")
	if route, err = path.StartRoute(); err != nil {
		t.Fatal(err)
	}
	if err := route.Wait(context.Background()); err == nil || !strings.Contains(err.Error(), "pcm_open() failed") {
		t.Fatalf("got %v", err)
	}

	if args := strings.Join(path.alsaArgs(), " "); !strings.Contains(args, "-D plughw:3,0 -f S16_LE -r 8000 -c 1") {
		t.Fatalf("alsa args: %s", args)
	}
}
