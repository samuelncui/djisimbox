package voice

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// RuntimeDir is where `install.sh --voice` puts the runtime files and their manifest.
const RuntimeDir = "/usr/local/lib/djisimbox/voice"

var manifestLine = regexp.MustCompile(`^([0-9a-f]{64})\s+(\S+)\s+([0-7]{3,4})$`)

// ErrNoRuntime means the voice runtime is not installed on the host.
var ErrNoRuntime = errors.New("voice runtime not installed; run install.sh --voice")

// ErrNoADB means the modem has no ADB transport: it is not unlocked, or ADB is not up yet.
var ErrNoADB = errors.New("modem has no ADB transport")

// Runtime loads the modem-side drivers and bridge that give the modem a USB sound card.
// The modem's /tmp is cleared on every modem reboot, so the runtime is loaded again
// whenever a modem shows up without it.
type Runtime struct {
	Dir string
	ADB ADB
	// SettleWait bounds the wait for the sound card after loading; tests shorten it.
	SettleWait time.Duration
}

type runtimeFile struct {
	sha, name, mode string
}

type manifest struct {
	kernel string
	files  []runtimeFile
}

// Ensure makes sure the runtime runs in the modem on transport. It reports whether it
// loaded the runtime now (false when it was already running) and is safe to repeat.
func (r Runtime) Ensure(ctx context.Context, transport int) (bool, error) {
	m, err := r.manifest()
	if err != nil {
		return false, err
	}
	t := strconv.Itoa(transport)
	out, err := r.ADB(ctx, "-t", t, "shell", "uname -r")
	if err != nil {
		return false, err
	}
	if release := strings.TrimSpace(string(out)); release != m.kernel {
		return false, fmt.Errorf("modem kernel %q is not %s", release, m.kernel)
	}
	if out, err := r.ADB(ctx, "-t", t, "shell", "cat /proc/modules"); err != nil {
		return false, err
	} else if loadedModule(out, "qdc507_voice") {
		return false, nil
	}

	for _, f := range m.files {
		remote := "/tmp/" + f.name
		if _, err := r.ADB(ctx, "-t", t, "push", filepath.Join(r.Dir, f.name), remote); err != nil {
			return false, fmt.Errorf("push %s: %w", f.name, err)
		}
		if _, err := r.ADB(ctx, "-t", t, "shell", "chmod "+f.mode+" "+remote); err != nil {
			return false, fmt.Errorf("chmod %s: %w", f.name, err)
		}
		out, err := r.ADB(ctx, "-t", t, "shell", "sha256sum "+remote)
		if err != nil || !strings.HasPrefix(strings.TrimSpace(string(out)), f.sha) {
			return false, fmt.Errorf("%s checksum mismatch in the modem", f.name)
		}
	}
	if _, err := r.ADB(ctx, "-t", t, "shell", "insmod /tmp/qdc507_aprv3.ko; insmod /tmp/qdc507_voice.ko"); err != nil {
		return false, fmt.Errorf("load drivers: %w", err)
	}
	wait := r.SettleWait
	if wait == 0 {
		wait = 10 * time.Second
	}
	for deadline := time.Now().Add(wait); ; {
		if out, err := r.ADB(ctx, "-t", t, "shell", "ls /dev/snd/pcmC0D4p"); err == nil && bytes.Contains(out, []byte("pcmC0D4p")) {
			return true, nil
		}
		if time.Now().After(deadline) {
			return false, errors.New("no sound card in the modem after loading")
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(wait / 10):
		}
	}
}

// manifest reads runtime.manifest and checks every local file against it.
func (r Runtime) manifest() (manifest, error) {
	data, err := os.ReadFile(filepath.Join(r.Dir, "runtime.manifest"))
	if errors.Is(err, os.ErrNotExist) {
		return manifest{}, ErrNoRuntime
	}
	if err != nil {
		return manifest{}, err
	}
	var m manifest
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if kernel, ok := strings.CutPrefix(line, "KERNEL_RELEASE="); ok {
			m.kernel = kernel
		} else if match := manifestLine.FindStringSubmatch(line); match != nil {
			m.files = append(m.files, runtimeFile{sha: match[1], name: match[2], mode: match[3]})
		}
	}
	if m.kernel == "" || len(m.files) == 0 {
		return manifest{}, errors.New("runtime manifest lists no kernel or files")
	}
	for _, f := range m.files {
		data, err := os.ReadFile(filepath.Join(r.Dir, f.name))
		if err != nil {
			return manifest{}, ErrNoRuntime
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != f.sha {
			return manifest{}, fmt.Errorf("checksum mismatch: %s; run install.sh --voice again", f.name)
		}
	}
	return m, nil
}

func loadedModule(procModules []byte, name string) bool {
	for _, line := range strings.Split(string(procModules), "\n") {
		if strings.HasPrefix(line, name+" ") {
			return true
		}
	}
	return false
}

// Transport finds the ADB transport of the modem on usbDevice, before its sound card exists.
func (p Pairer) Transport(ctx context.Context, usbDevice string) (int, error) {
	if usbDevice == "" {
		return 0, errors.New("modem has no USB device path")
	}
	out, err := p.ADB(ctx, "devices", "-l")
	if err != nil {
		return 0, err
	}
	transport, ok := transportFor(out, filepath.Base(filepath.Clean(usbDevice)))
	if !ok {
		return 0, ErrNoADB
	}
	return transport, nil
}
