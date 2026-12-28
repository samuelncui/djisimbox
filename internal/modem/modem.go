// Package modem receives SMS and incoming-call notices through ModemManager's system D-Bus API.
package modem

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/godbus/dbus/v5"
)

const (
	service         = "org.freedesktop.ModemManager1"
	root            = dbus.ObjectPath("/org/freedesktop/ModemManager1")
	modemIF         = service + ".Modem"
	messagingIF     = modemIF + ".Messaging"
	smsIF           = service + ".Sms"
	simIF           = service + ".Sim"
	propertiesIF    = "org.freedesktop.DBus.Properties"
	objectsIF       = "org.freedesktop.DBus.ObjectManager"
	stateDisabled   = int32(3)
	stateRegistered = int32(8)
	smsReceiving    = uint32(2)
	smsReceived     = uint32(3)
	pduDeliver      = uint32(1)
	maxTextBytes    = 256 * 1024
)

// ErrSourcesChanged asks the supervisor to rebuild RAM state from retained modem originals.
var ErrSourcesChanged = errors.New("modem source identity changed; restart to rebuild the memory queue")

// Kind distinguishes retained SMS originals and MMS notifications from passive incoming-call notices.
type Kind uint8

const (
	SMS Kind = iota
	IncomingCall
	MMS
	// IncompleteSMS says that a multipart SMS has been missing parts for a while; it carries no text.
	IncompleteSMS
)

// Message belongs to one SIM and one ModemManager object lifetime.
type Message struct {
	Kind      Kind
	SourceKey string
	SIMID     string
	OwnNumber string
	Sender    string
	Text      string
	// Timestamp is when the network took the SMS, or when the call was first seen here; zero when unknown.
	Timestamp time.Time
	// MMS holds an MMS notification's metadata when Kind is MMS.
	MMS MMSNotice
	// Leftover says of an IncompleteSMS that it is too old for its missing parts to come.
	Leftover bool
	Path     dbus.ObjectPath
	Modem    dbus.ObjectPath
	owner    string
	removed  bool
}

func (m Message) belongsTo(device Device) bool {
	return m.owner == device.owner && m.Modem == device.Path && m.SIMID == device.SIMID
}

// Device describes a discovered modem without exposing its full SIM identifier or number in JSON.
type Device struct {
	Path       dbus.ObjectPath `json:"path"`
	Model      string          `json:"model"`
	State      int32           `json:"state"`
	SIMSuffix  string          `json:"sim_suffix,omitempty"`
	Interfaces []string        `json:"network_interfaces"`
	Voice      bool            `json:"voice"`
	// Sysfs is the modem's USB device in sysfs; its sound card and ADB transport hang off it.
	Sysfs     string `json:"sysfs,omitempty"`
	SIMID     string `json:"-"`
	OwnNumber string `json:"-"`
	owner     string
}

// Registered reports whether the modem is on a network, at home or roaming, so that its SIM can receive.
func (d Device) Registered() bool { return d.State >= stateRegistered }

// Client owns a private D-Bus connection; Close interrupts blocked bus operations.
type Client struct {
	conn   *dbus.Conn
	bootID string
	log    *slog.Logger
	wake   chan struct{}
	mu     sync.Mutex
	// Ambiguous deletes stay in RAM until a same-owner snapshot confirms their outcome.
	deletions map[string]Message
	// notices are those that delete nothing on the modem once delivered: about calls and incomplete SMS.
	notices map[string]localNotice
	// incomplete holds the multipart SMS that still miss parts; only reconciliation uses it.
	incomplete map[incompleteKey]incompleteSMS
	// reread holds the incomplete SMS of a modem whose messages are being read again, until they have been.
	reread map[modemKey][]incompleteSMS
	// sending counts the SMS being sent per modem, and sent holds those whose delivery may still be reported.
	sending map[dbus.ObjectPath]int
	sent    map[reportKey]sentSMS
	// waitingSIM holds modems already reported as having no SIM, so the report is not repeated.
	waitingSIM map[dbus.ObjectPath]bool
}

// Open connects to the system bus without starting a cellular data connection.
func Open(logger *slog.Logger) (*Client, error) {
	// Scope source identity to this OS boot and the daemon's unique bus owner.
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return nil, fmt.Errorf("read boot identity: %w", err)
	}
	conn, err := dbus.ConnectSystemBus()
	if err != nil {
		return nil, safeError("connect system bus", err)
	}
	return &Client{conn: conn, bootID: strings.TrimSpace(string(boot)), log: logger, wake: make(chan struct{}, 1)}, nil
}

// Close releases the client's system-bus connection.
func (c *Client) Close() error { return c.conn.Close() }

// Wake requests a fresh source snapshot after a delivery has been acknowledged.
func (c *Client) Wake() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// Devices returns current modems and checks that their known host network ports are down.
func (c *Client) Devices(ctx context.Context) ([]Device, error) {
	// Verify the persistent protection independently of ModemManager's port discovery.
	if err := CheckNetwork(); err != nil {
		return nil, err
	}
	callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var owner string
	if err := c.conn.BusObject().CallWithContext(callCtx, "org.freedesktop.DBus.GetNameOwner", 0, service).
		Store(&owner); err != nil {
		return nil, safeError("find ModemManager", err)
	}
	var objects map[dbus.ObjectPath]map[string]map[string]dbus.Variant
	if err := c.conn.Object(owner, root).CallWithContext(callCtx, objectsIF+".GetManagedObjects", 0).
		Store(&objects); err != nil {
		return nil, safeError("discover modems", err)
	}

	// Resolve SIM identity from its owner and preserve unknown identity as absent.
	var devices []Device
	for path, interfaces := range objects {
		props, found := interfaces[modemIF]
		if !found {
			continue
		}
		d := Device{Path: path, owner: owner}
		_, d.Voice = interfaces[voiceIF]
		if value, ok := props["Model"]; ok {
			_ = value.Store(&d.Model)
		}
		if value, ok := props["Device"]; ok {
			_ = value.Store(&d.Sysfs)
		}
		if value, ok := props["State"]; ok {
			_ = value.Store(&d.State)
		}
		var numbers []string
		if value, ok := props["OwnNumbers"]; ok {
			_ = value.Store(&numbers)
		}
		for _, number := range numbers {
			if number = strings.TrimSpace(number); number != "" {
				d.OwnNumber = number
				break
			}
		}
		var ports []struct {
			Name string
			Type uint32
		}
		if value, ok := props["Ports"]; ok {
			if err := value.Store(&ports); err != nil {
				return nil, errors.New("invalid modem port properties")
			}
		}
		for _, port := range ports {
			iface, err := net.InterfaceByName(port.Name)
			if err != nil {
				continue
			}
			if err := checkInterface(iface); err != nil {
				return nil, err
			}
			d.Interfaces = append(d.Interfaces, port.Name)
		}
		var sim dbus.ObjectPath
		if value, ok := props["Sim"]; ok {
			_ = value.Store(&sim)
		}
		if sim.IsValid() && sim != "/" {
			values, err := c.properties(callCtx, owner, sim, simIF)
			if err != nil {
				return nil, err
			}
			if value, ok := values["SimIdentifier"]; ok {
				_ = value.Store(&d.SIMID)
			}
			if len(d.SIMID) >= 4 {
				d.SIMSuffix = d.SIMID[len(d.SIMID)-4:]
			}
		}
		devices = append(devices, d)
	}
	return devices, nil
}

// Run subscribes before the initial snapshot and reconciles after events and every minute.
// It enables an already-discovered disabled modem for SMS; it never creates or connects a bearer.
func (c *Client) Run(ctx context.Context, handle func(context.Context, Message) error) error {
	// Install both match rules before asking for any existing device or message.
	signals := make(chan *dbus.Signal, 128)
	c.conn.Signal(signals)
	defer c.conn.RemoveSignal(signals)
	rules := [][]dbus.MatchOption{
		{dbus.WithMatchSender(service), dbus.WithMatchPathNamespace(root)},
		{dbus.WithMatchSender("org.freedesktop.DBus"), dbus.WithMatchInterface("org.freedesktop.DBus"),
			dbus.WithMatchMember("NameOwnerChanged"), dbus.WithMatchArg(0, service)},
	}
	for _, rule := range rules {
		if err := c.conn.AddMatchSignalContext(ctx, rule...); err != nil {
			return safeError("subscribe modem events", err)
		}
		defer c.conn.RemoveMatchSignal(rule...)
	}

	// Coalesce bursts of property updates without losing reconciliation after daemon restart.
	// The wait also lets a caller's number arrive: ModemManager can report the ringing first.
	// A new SMS needs neither, so SMS alone are read as soon as a burst of them ends.
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	trigger := time.NewTimer(0)
	defer trigger.Stop()
	arrived := time.NewTimer(time.Minute)
	arrived.Stop()
	defer arrived.Stop()
	for {
		// Wait until there is something to read; calls are left out when only an SMS came.
		calls := true
		select {
		case <-ctx.Done():
			return nil
		case <-c.conn.Context().Done():
			return errors.New("system bus disconnected")
		case signal, ok := <-signals:
			if !ok {
				return errors.New("modem signal stream closed")
			}
			if sourcesChanged(signal) {
				return ErrSourcesChanged
			}
			trigger.Reset(200 * time.Millisecond)
			if signal.Name == messagingIF+".Added" {
				arrived.Reset(20 * time.Millisecond)
			}
			continue
		case <-ticker.C:
			trigger.Reset(0)
			continue
		case <-c.wake:
			trigger.Reset(0)
			continue
		case <-arrived.C:
			calls = false
		case <-trigger.C:
		}

		if err := c.reconcileSources(ctx, handle, calls); err != nil {
			if errors.Is(err, ErrNetworkActive) {
				return err
			}
			c.log.Warn("modem reconciliation deferred", "error", err)
		}
	}
}

func sourcesChanged(signal *dbus.Signal) bool {
	// Source objects cannot survive owner replacement, modem removal, or SIM identity changes.
	switch signal.Name {
	case "org.freedesktop.DBus.NameOwnerChanged":
		if len(signal.Body) != 3 {
			return false
		}
		name, _ := signal.Body[0].(string)
		previous, _ := signal.Body[1].(string)
		return name == service && previous != ""
	case objectsIF + ".InterfacesRemoved":
		if len(signal.Body) != 2 {
			return false
		}
		interfaces, _ := signal.Body[1].([]string)
		for _, iface := range interfaces {
			if iface == modemIF {
				return true
			}
		}
	case propertiesIF + ".PropertiesChanged":
		if len(signal.Body) != 3 {
			return false
		}
		iface, _ := signal.Body[0].(string)
		changed, _ := signal.Body[1].(map[string]dbus.Variant)
		switch iface {
		case modemIF:
			_, found := changed["Sim"]
			return found
		case simIF:
			_, found := changed["SimIdentifier"]
			return found
		}
	}
	return false
}

// reconcileSources reads the stored SMS of every modem, and its calls when asked.
func (c *Client) reconcileSources(ctx context.Context, handle func(context.Context, Message) error, calls bool) error {
	// Refresh devices and identities rather than retaining stale paths across hotplug.
	devices, err := c.Devices(ctx)
	if err != nil {
		return err
	}
	for _, device := range devices {
		if device.State == stateDisabled {
			callCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
			err := c.conn.Object(device.owner, device.Path).
				CallWithContext(callCtx, modemIF+".Enable", 0, true).Err
			cancel()
			if err != nil {
				c.log.Warn("enable SMS modem failed", "modem", device.Path, "error", safeError("enable modem", err))
			}
			continue
		}

		// Without a SIM, ModemManager exports no messaging interface and nothing can be routed.
		if !c.simPresent(device) {
			continue
		}

		// SMS and voice discovery fail independently; neither interface can suppress the other.
		if err := c.reconcileMessages(ctx, device, handle); err != nil {
			c.log.Warn("SMS reconciliation deferred", "modem", device.Path, "error", err)
		}
		if !calls {
			continue
		}
		if err := c.reconcileCalls(ctx, device, handle); err != nil {
			c.log.Warn("call reconciliation deferred", "modem", device.Path, "error", err)
		}
	}
	return nil
}

// simPresent reports whether device has a SIM, logging a missing SIM once per modem.
func (c *Client) simPresent(device Device) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.waitingSIM == nil {
		c.waitingSIM = map[dbus.ObjectPath]bool{}
	}
	if device.SIMID != "" {
		delete(c.waitingSIM, device.Path)
		return true
	}
	if !c.waitingSIM[device.Path] {
		c.waitingSIM[device.Path] = true
		c.log.Info("modem has no SIM; waiting for one", "modem", device.Path)
	}
	return false
}

func (c *Client) retryDeletions(ctx context.Context, device Device, paths []dbus.ObjectPath,
	handle func(context.Context, Message) error) {
	// Only an authoritative snapshot from the same modem, SIM and unique bus owner proves absence.
	present := make(map[dbus.ObjectPath]struct{}, len(paths))
	for _, path := range paths {
		present[path] = struct{}{}
	}
	c.mu.Lock()
	var removed []Message
	for _, message := range c.deletions {
		if !message.belongsTo(device) {
			continue
		}
		if _, found := present[message.Path]; found {
			continue
		}
		message.removed = true
		removed = append(removed, message)
	}
	c.mu.Unlock()

	// Revisit the acknowledged source so the application can release its existing queue entry.
	for _, message := range removed {
		if err := handle(ctx, message); err != nil {
			c.log.Error("completed SMS release deferred", "modem", device.Path, "error", err)
			continue
		}
		c.mu.Lock()
		delete(c.deletions, message.SourceKey)
		c.mu.Unlock()
	}
}

// Delete releases an SMS source or acknowledges a call notice without controlling the call.
func (c *Client) Delete(ctx context.Context, message Message) error {
	// These acknowledgments change only local RAM: deleting a ModemManager Call could hang it up, and
	// an incomplete SMS still waits for its parts.
	if message.Kind == IncomingCall || message.Kind == IncompleteSMS {
		c.mu.Lock()
		defer c.mu.Unlock()
		notice, found := c.notices[message.SourceKey]
		if !found {
			return errors.New("notification source unavailable")
		}
		if message.Kind == IncompleteSMS {
			delete(c.notices, message.SourceKey)
			return nil
		}
		notice.acknowledged = true
		c.notices[message.SourceKey] = notice
		return nil
	}
	if message.Kind != SMS && message.Kind != MMS {
		return errors.New("unsupported notification kind")
	}

	// Reconciliation can confirm a timed-out delete without issuing a second wire request.
	if message.removed {
		return nil
	}

	// Use the unique owner so a restarted daemon cannot interpret a reused object path.
	callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	err := c.conn.Object(message.owner, message.Modem).
		CallWithContext(callCtx, messagingIF+".Delete", 0, message.Path).Err

	// A failed reply leaves the outcome unknown; keep the source available for snapshot reconciliation.
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		if c.deletions == nil {
			c.deletions = make(map[string]Message)
		}
		c.deletions[message.SourceKey] = message
		return safeError("release stored SMS", err)
	}
	delete(c.deletions, message.SourceKey)
	return nil
}

func (c *Client) properties(ctx context.Context, owner string, path dbus.ObjectPath,
	iface string) (map[string]dbus.Variant, error) {
	var values map[string]dbus.Variant
	if err := c.conn.Object(owner, path).CallWithContext(ctx, propertiesIF+".GetAll", 0, iface).
		Store(&values); err != nil {
		return nil, safeError("read modem properties", err)
	}
	return values, nil
}

func incoming(boot string, device Device, path dbus.ObjectPath, values map[string]dbus.Variant) (Message, bool) {
	// Received state and incoming PDU type must be explicit.
	state, ok := values["State"].Value().(uint32)
	if !ok || state != smsReceived {
		return Message{}, false
	}
	kind, ok := values["PduType"].Value().(uint32)
	if !ok || kind != pduDeliver {
		return Message{}, false
	}

	message := describe(boot, device, path, values)

	// Binary SMS qualify only as MMS notifications, whose MMS sender replaces the push gateway number.
	if data, ok := values["Data"].Value().([]byte); ok && len(data) > 0 {
		sender, notice, ok := parseMMSNotification(data, message.Timestamp)
		if !ok {
			return Message{}, false
		}
		message.Kind, message.MMS = MMS, notice
		if sender != "" {
			message.Sender = sender
		}
		return message, true
	}

	// Text SMS must carry a bounded, valid UTF-8 body.
	text, ok := values["Text"].Value().(string)
	if !ok || !utf8.ValidString(text) || len(text) > maxTextBytes {
		return Message{}, false
	}
	message.Text = text
	return message, true
}

func sourceKey(boot string, device Device, path dbus.ObjectPath) string {
	key := strings.Join([]string{boot, device.owner, string(device.Path), string(path), device.SIMID}, "\x00")
	return fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
}

func safeError(operation string, err error) error {
	// D-Bus error bodies can contain device data; retain only their stable names.
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("%s: %w", operation, context.Canceled)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s: %w", operation, context.DeadlineExceeded)
	}
	var failure dbus.Error
	if errors.As(err, &failure) {
		return fmt.Errorf("%s: %s", operation, failure.Name)
	}
	return fmt.Errorf("%s: bus operation failed", operation)
}

// describe reads what an SMS object says about itself besides its content.
func describe(boot string, device Device, path dbus.ObjectPath, values map[string]dbus.Variant) Message {
	// Object identity deduplicates only within the owner lifetime, never by SMS text or time.
	message := Message{SIMID: device.SIMID, OwnNumber: device.OwnNumber, Path: path, Modem: device.Path,
		owner: device.owner, SourceKey: sourceKey(boot, device, path)}
	if value, ok := values["Number"]; ok {
		_ = value.Store(&message.Sender)
	}
	if value, ok := values["Timestamp"].Value().(string); ok {
		message.Timestamp = parseSMSTime(value)
	}
	return message
}
