package voice

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeModem is one modem behind the fake adb: its kernel, loaded state and /tmp.
type fakeModem struct {
	kernel  string
	loaded  bool
	corrupt bool // pushed files arrive damaged
	files   map[string][]byte
	log     []string
}

// modemADB models `adb -t N` against several modems, like the real client.
func modemADB(modems map[int]*fakeModem) ADB {
	return func(_ context.Context, args ...string) ([]byte, error) {
		if len(args) < 3 || args[0] != "-t" {
			return nil, fmt.Errorf("unexpected adb %v", args)
		}
		id, _ := strconv.Atoi(args[1])
		m := modems[id]
		if m == nil {
			return nil, errors.New("no device")
		}
		switch args[2] {
		case "push":
			data, err := os.ReadFile(args[3])
			if err != nil {
				return nil, err
			}
			if m.corrupt {
				data = []byte("corrupt")
			}
			m.files[args[4]] = data
			return nil, nil
		case "shell":
			cmd := args[3]
			m.log = append(m.log, cmd)
			switch {
			case cmd == "uname -r":
				return []byte(m.kernel + "\r\n"), nil
			case cmd == "cat /proc/modules":
				if m.loaded {
					return []byte("qdc507_voice 16384 0 - Live 0xbf000000 (O)\n"), nil
				}
				return []byte("ipv6 1 0 - Live\n"), nil
			case strings.HasPrefix(cmd, "sha256sum "):
				path := strings.TrimPrefix(cmd, "sha256sum ")
				sum := sha256.Sum256(m.files[path])
				return []byte(hex.EncodeToString(sum[:]) + "  " + path + "\n"), nil
			case strings.HasPrefix(cmd, "insmod"):
				m.loaded = true
				return nil, nil
			case cmd == "ls /dev/snd/pcmC0D4p":
				if m.loaded {
					return []byte("/dev/snd/pcmC0D4p\n"), nil
				}
				return nil, errors.New("exit status 1")
			}
			return nil, nil
		}
		return nil, fmt.Errorf("unexpected adb %v", args)
	}
}

func runtimeDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	lines := []string{"SOURCE_REPO=x", "KERNEL_RELEASE=3.18.44"}
	for name, mode := range map[string]string{"qdc507_aprv3.ko": "0644", "qdc507_voice.ko": "0644", "mavo-pcm-bridge.armv7": "0755"} {
		data := []byte(name)
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(data)
		lines = append(lines, hex.EncodeToString(sum[:])+"  "+name+"  "+mode)
	}
	if err := os.WriteFile(filepath.Join(dir, "runtime.manifest"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func newModem(kernel string) *fakeModem {
	return &fakeModem{kernel: kernel, files: map[string][]byte{}}
}

func TestEnsureLoadsOnlyWhatIsMissing(t *testing.T) {
	modems := map[int]*fakeModem{1: newModem("3.18.44"), 2: newModem("3.18.44"), 3: newModem("4.14.0")}
	modems[2].loaded = true
	r := Runtime{Dir: runtimeDir(t), ADB: modemADB(modems), SettleWait: 100 * time.Millisecond}

	if loaded, err := r.Ensure(context.Background(), 1); err != nil || !loaded {
		t.Fatalf("fresh modem: loaded=%v err=%v", loaded, err)
	}
	if len(modems[1].files) != 3 || !modems[1].loaded {
		t.Fatalf("fresh modem files %d loaded %v", len(modems[1].files), modems[1].loaded)
	}
	if !strings.Contains(strings.Join(modems[1].log, "\n"), "chmod 0755 /tmp/mavo-pcm-bridge.armv7") {
		t.Fatalf("bridge not made executable: %q", modems[1].log)
	}
	// Repeating is harmless: nothing is pushed again.
	if loaded, err := r.Ensure(context.Background(), 1); err != nil || loaded {
		t.Fatalf("second ensure: loaded=%v err=%v", loaded, err)
	}
	if loaded, err := r.Ensure(context.Background(), 2); err != nil || loaded || len(modems[2].files) != 0 {
		t.Fatalf("already loaded modem: loaded=%v err=%v files=%d", loaded, err, len(modems[2].files))
	}
	if _, err := r.Ensure(context.Background(), 3); err == nil || !strings.Contains(err.Error(), "4.14.0") {
		t.Fatalf("other kernel: %v", err)
	}
	if len(modems[3].files) != 0 {
		t.Fatal("pushed into a modem with another kernel")
	}
}

func TestEnsureStopsOnBadCopy(t *testing.T) {
	modems := map[int]*fakeModem{1: newModem("3.18.44")}
	modems[1].corrupt = true
	r := Runtime{Dir: runtimeDir(t), ADB: modemADB(modems)}
	if _, err := r.Ensure(context.Background(), 1); err == nil || !strings.Contains(err.Error(), "checksum mismatch in the modem") {
		t.Fatalf("got %v", err)
	}
	if strings.Contains(strings.Join(modems[1].log, "\n"), "insmod") {
		t.Fatal("loaded drivers from a damaged copy")
	}
}

func TestEnsureChecksLocalFilesFirst(t *testing.T) {
	modems := map[int]*fakeModem{1: newModem("3.18.44")}
	dir := runtimeDir(t)
	if err := os.WriteFile(filepath.Join(dir, "qdc507_voice.ko"), []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := Runtime{Dir: dir, ADB: modemADB(modems)}
	if _, err := r.Ensure(context.Background(), 1); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("got %v", err)
	}
	if len(modems[1].log) != 0 {
		t.Fatal("talked to the modem with a tampered runtime")
	}
	// Without the runtime installed there is nothing to do.
	r.Dir = t.TempDir()
	if _, err := r.Ensure(context.Background(), 1); !errors.Is(err, ErrNoRuntime) {
		t.Fatalf("got %v", err)
	}
}

func TestTransport(t *testing.T) {
	var calls []string
	p := Pairer{ADB: func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))
		return []byte(adbDevices), nil
	}}
	if id, err := p.Transport(context.Background(), "/sys/devices/platform/soc/5101000.usb/usb1/1-1"); err != nil || id != 2 {
		t.Fatalf("got %d, %v", id, err)
	}
	if _, err := p.Transport(context.Background(), "/sys/devices/platform/soc/5101000.usb/usb3/3-1"); !errors.Is(err, ErrNoADB) {
		t.Fatalf("got %v", err)
	}
}
