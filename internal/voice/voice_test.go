package voice

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// adbDevices is `adb devices -l` from the board with two unlocked modems.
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

func TestRouteCommands(t *testing.T) {
	var calls []string
	path := Path{Transport: 2, Card: 3}
	adb := fakeADB("", &calls)
	if err := path.StartRoute(context.Background(), adb); err != nil {
		t.Fatal(err)
	}
	if err := path.StopRoute(context.Background(), adb); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"-t 2 shell /tmp/mavo-pcm-bridge.armv7 --voice-route-session >/dev/null 2>&1 &",
		"-t 2 shell /tmp/mavo-pcm-bridge.armv7 --audio-disable",
	}
	if strings.Join(calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("adb calls:\n%s", strings.Join(calls, "\n"))
	}
	if args := strings.Join(path.alsaArgs(), " "); !strings.Contains(args, "-D plughw:3,0 -f S16_LE -r 8000 -c 1") {
		t.Fatalf("alsa args: %s", args)
	}
}
