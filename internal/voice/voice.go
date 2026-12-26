// Package voice finds a modem's call-audio path on the host and drives it: the
// ADB transport that controls audio routing inside the modem, and the USB sound
// card that carries the call's 8 kHz mono audio.
package voice

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// SampleRate and frame size of the modem's sound card: 8 kHz, mono, 16-bit.
	SampleRate = 8000
	// FrameSamples is one 20 ms frame.
	FrameSamples = SampleRate / 50

	bridge       = "/tmp/mavo-pcm-bridge.armv7"
	routeActive  = "route session active"
	routeTimeout = 5 * time.Second
	stopTimeout  = 3 * time.Second
	adbTimeout   = 15 * time.Second
	soundClass   = "/sys/class/sound"
	transportKey = "transport_id:"
)

var cardName = regexp.MustCompile(`^card([0-9]+)$`)

// Path is the call-audio path of one modem.
type Path struct {
	// Transport is the ADB transport ID of the modem.
	Transport int
	// Card is the ALSA card index of the modem's sound card.
	Card int
}

// ADB runs the adb client; tests replace it.
type ADB func(ctx context.Context, args ...string) ([]byte, error)

// adbServer names the server of djisimbox-adb.service by address. For its default, the same
// server by name, the client starts a server of its own when none answers. That one could not
// open the modems, and would keep the service's from coming back.
const adbServer = "ADB_SERVER_SOCKET=tcp:127.0.0.1:5037"

// adbCommand prepares the adb client found in PATH.
func adbCommand(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "adb", args...)
	cmd.Env = append(os.Environ(), adbServer)
	return cmd
}

// RunADB runs the adb client.
func RunADB(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, adbTimeout)
	defer cancel()
	out, err := adbCommand(ctx, args...).Output()
	if err != nil {
		return nil, fmt.Errorf("adb %s: %w", args[0], err)
	}
	return out, nil
}

// Pairer matches a modem's USB device to its ADB transport and sound card.
type Pairer struct {
	ADB ADB
	// SoundClass is /sys/class/sound unless a test overrides it.
	SoundClass string
}

// Pair finds the audio path of the modem whose USB device is usbDevice, such as
// /sys/devices/platform/soc/5101000.usb/usb1/1-1 (ModemManager's Device property).
func (p Pairer) Pair(ctx context.Context, usbDevice string) (Path, error) {
	if usbDevice == "" {
		return Path{}, errors.New("modem has no USB device path")
	}
	usbDevice = filepath.Clean(usbDevice)
	port := filepath.Base(usbDevice)
	out, err := p.ADB(ctx, "devices", "-l")
	if err != nil {
		return Path{}, err
	}
	transport, ok := transportFor(out, port)
	if !ok {
		return Path{}, fmt.Errorf("no ADB transport on USB port %s; is the modem unlocked?", port)
	}
	card, ok, err := p.cardFor(usbDevice)
	if err != nil {
		return Path{}, err
	}
	if !ok {
		return Path{}, fmt.Errorf("no sound card under %s; is the voice runtime loaded?", port)
	}
	return Path{Transport: transport, Card: card}, nil
}

// transportFor picks the ready transport on USB port from `adb devices -l` output.
func transportFor(out []byte, port string) (int, bool) {
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || !containsField(fields, "device") || !containsField(fields, "usb:"+port) {
			continue
		}
		for _, field := range fields {
			if id, found := strings.CutPrefix(field, transportKey); found {
				if n, err := strconv.Atoi(id); err == nil && n > 0 {
					return n, true
				}
			}
		}
	}
	return 0, false
}

func containsField(fields []string, want string) bool {
	for _, field := range fields {
		if field == want {
			return true
		}
	}
	return false
}

// cardFor finds the sound card whose device sits under the modem's USB device.
func (p Pairer) cardFor(usbDevice string) (int, bool, error) {
	class := p.SoundClass
	if class == "" {
		class = soundClass
	}
	entries, err := os.ReadDir(class)
	if err != nil {
		return 0, false, fmt.Errorf("list sound cards: %w", err)
	}
	for _, entry := range entries {
		match := cardName.FindStringSubmatch(entry.Name())
		if match == nil {
			continue
		}
		device, err := filepath.EvalSymlinks(filepath.Join(class, entry.Name(), "device"))
		if err != nil {
			continue
		}
		if strings.HasPrefix(device, usbDevice+string(filepath.Separator)) {
			index, _ := strconv.Atoi(match[1])
			return index, true, nil
		}
	}
	return 0, false, nil
}

// Route is the bridge program running inside the modem for one call. It routes
// the call's audio to the sound card while its adb session stays open, and
// restores the modem's routing when it receives SIGTERM.
type Route struct {
	transport string
	cmd       *exec.Cmd
	ready     chan struct{}
	done      chan struct{}
	// last and err describe how the bridge ended; read them after done closes.
	last string
	err  error
}

// StartRoute starts routing call audio inside the modem to its sound card. Call it
// after the call connects; the card can stay silent if routing starts earlier. Wait
// tells when the card can be used. The route lasts until Close, also when Wait fails.
func (p Path) StartRoute() (*Route, error) {
	r := &Route{transport: strconv.Itoa(p.Transport), ready: make(chan struct{}), done: make(chan struct{})}
	r.cmd = adbCommand(context.Background(), "-t", r.transport, "shell", bridge, "--voice-route-session")
	out, err := r.cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	r.cmd.Stderr = r.cmd.Stdout
	if err := r.cmd.Start(); err != nil {
		return nil, fmt.Errorf("start audio route: %w", err)
	}
	go r.watch(out)
	return r, nil
}

// Wait returns once the route is active, or reports why it is not.
func (r *Route) Wait(ctx context.Context) error {
	timer := time.NewTimer(routeTimeout)
	defer timer.Stop()
	select {
	case <-r.ready:
		return nil
	case <-r.done:
		return fmt.Errorf("audio route failed: %v: %s", r.err, r.last)
	case <-timer.C:
		return errors.New("audio route did not start")
	case <-ctx.Done():
		return ctx.Err()
	}
}

// watch follows the bridge's output until it exits.
func (r *Route) watch(out io.Reader) {
	scanner := bufio.NewScanner(out)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if r.last = line; strings.Contains(line, routeActive) && !closed(r.ready) {
			close(r.ready)
		}
	}
	_, _ = io.Copy(io.Discard, out)
	r.err = r.cmd.Wait()
	close(r.done)
}

// Close sends the bridge SIGTERM so it restores the modem's routing, which also
// ends its adb session. It reports a route that ended before Close.
func (r *Route) Close(ctx context.Context, adb ADB) error {
	if closed(r.done) {
		return fmt.Errorf("audio route ended during the call: %v: %s", r.err, r.last)
	}
	_, err := adb(ctx, "-t", r.transport, "shell", "killall -TERM "+filepath.Base(bridge))
	timer := time.NewTimer(stopTimeout)
	defer timer.Stop()
	select {
	case <-r.done:
	case <-timer.C:
		_ = r.cmd.Process.Kill()
		<-r.done
		err = errors.Join(err, errors.New("audio route did not stop; ended its adb session"))
	}
	return err
}

func closed(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// alsaArgs are the arecord/aplay settings verified with the modem's card. A period
// of one 20 ms frame keeps arecord and aplay from holding audio back in larger chunks.
func (p Path) alsaArgs() []string {
	return []string{"-q", "-D", fmt.Sprintf("plughw:%d,0", p.Card), "-f", "S16_LE",
		"-r", strconv.Itoa(SampleRate), "-c", "1", "-t", "raw", "--buffer-size", "8192",
		"--period-size", strconv.Itoa(FrameSamples)}
}

// Stream is a running arecord or aplay process.
type Stream struct {
	cmd    *exec.Cmd
	stderr bytes.Buffer
	pipe   io.Closer
}

// Close stops the process and reports its failure, if any, with its stderr.
func (s *Stream) Close() error {
	_ = s.pipe.Close()
	if s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
	err := s.cmd.Wait()
	var exit *exec.ExitError
	if errors.As(err, &exit) && !exit.Exited() {
		return nil // Killed by Close.
	}
	if err != nil {
		return fmt.Errorf("%s: %w: %s", filepath.Base(s.cmd.Path), err, strings.TrimSpace(s.stderr.String()))
	}
	return nil
}

// Capture records the far end of the call: raw 8 kHz mono S16LE PCM.
func (p Path) Capture(ctx context.Context) (io.Reader, *Stream, error) {
	cmd := exec.CommandContext(ctx, "arecord", p.alsaArgs()...)
	s := &Stream{cmd: cmd}
	cmd.Stderr = &s.stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	s.pipe = out
	if err := cmd.Start(); err != nil {
		return nil, nil, fmt.Errorf("start arecord: %w", err)
	}
	return out, s, nil
}

// Playback plays raw 8 kHz mono S16LE PCM to the far end of the call.
func (p Path) Playback(ctx context.Context) (io.Writer, *Stream, error) {
	// Start playing once 60 ms is buffered rather than when the whole buffer is full:
	// the caller writes in real time, so the buffer stays near this level.
	cmd := exec.CommandContext(ctx, "aplay", append(p.alsaArgs(), "--start-delay", "60000")...)
	s := &Stream{cmd: cmd}
	cmd.Stderr = &s.stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, err
	}
	s.pipe = in
	if err := cmd.Start(); err != nil {
		return nil, nil, fmt.Errorf("start aplay: %w", err)
	}
	return in, s, nil
}
