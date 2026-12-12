package gateway

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/tphakala/go-opus/opus"

	"github.com/samuelncui/djisimbox/internal/config"
	"github.com/samuelncui/djisimbox/internal/modem"
	"github.com/samuelncui/djisimbox/internal/telegram"
	"github.com/samuelncui/djisimbox/internal/voice"
)

var (
	// A number to dial: digits with an optional leading +, and * or # for service codes.
	dialable = regexp.MustCompile(`^\+?[0-9*#]{3,20}$`)
	// Tones ModemManager can send during a call.
	tones = regexp.MustCompile(`^[0-9*#A-Da-d]{1,32}$`)
	// Separators people type inside phone numbers.
	numberSeparators = strings.NewReplacer(" ", "", "-", "", "(", "", ")", "", ".", "")
)

// words holds the gateway's replies for one language.
type words struct {
	help, busy, noCall, unknownSIM, badNumber, unavailable, noCallback, smsSent, smsFailed string
}

var replies = map[string]words{
	config.LanguageChinese: {
		help: "可用命令：\n" +
			"/call 号码：先打给你，你接起后再拨出\n" +
			"分享通讯录联系人：拨打这个号码\n" +
			"回复短信提醒或通话记录：发文字即回短信，发 /call 即回拨\n" +
			"/sms 号码 内容：发短信\n" +
			"/hangup：挂断当前通话\n" +
			"通话中发数字：按键音\n" +
			"直接用 Telegram 打给我：回拨最近一个来电\n" +
			"有多张卡时，在命令后加 @卡名或 ICCID 尾号，例如 /call @5678 +6591234567",
		busy:        "正在通话中，请稍后再试。",
		noCall:      "当前没有进行中的通话。",
		unknownSIM:  "找不到这张卡：%s",
		badNumber:   "号码无效：%s",
		unavailable: "这张卡现在不能通话：%v",
		noCallback:  "没有可以回拨的来电。",
		smsSent:     "短信已发送到 %s",
		smsFailed:   "短信没有发出：%v",
	},
	config.LanguageEnglish: {
		help: "Commands:\n" +
			"/call NUMBER: I call you first, then dial once you answer\n" +
			"Share a contact: call its number\n" +
			"Reply to an SMS notice or call log: text sends an SMS back, /call calls back\n" +
			"/sms NUMBER TEXT: send an SMS\n" +
			"/hangup: end the current call\n" +
			"Digits during a call: keypad tones\n" +
			"Call me on Telegram: call back the last caller\n" +
			"With several SIMs, add @name or the ICCID's last digits after the command, such as /call @5678 +6591234567",
		busy:        "A call is in progress. Try again later.",
		noCall:      "No call is in progress.",
		unknownSIM:  "No such SIM: %s",
		badNumber:   "Not a phone number: %s",
		unavailable: "This SIM cannot make calls now: %v",
		noCallback:  "There is no incoming call to call back.",
		smsSent:     "SMS sent to %s",
		smsFailed:   "SMS not sent: %v",
	},
}

func (g *Gateway) words() words {
	if w, ok := replies[g.cfg.Language]; ok {
		return w
	}
	return replies[config.LanguageChinese]
}

// Message handles a message a user sent to the account. Only recipients of a route
// may use it; everyone else is ignored. It returns quickly: replies and SMS run in
// the background.
func (g *Gateway) Message(ctx context.Context, m telegram.Incoming) {
	routes := g.routesFor(m.From)
	if len(routes) == 0 {
		return
	}
	switch {
	case m.Contact != "":
		g.requestDial(ctx, m.From, routes[0], m.Contact)
	case m.ReplyTo != 0:
		// Reading the replied message needs the network; the update loop must not wait.
		g.tasks.Go(func() { g.reply(ctx, m, routes) })
	default:
		g.command(ctx, m.From, m.Text, routes)
	}
}

// reply acts on a reply to a notice or call record: /call calls its number back and
// other text goes to it as an SMS, from the notice's SIM. A reply to any other
// message, and digits during the user's call, are handled as ordinary messages.
func (g *Gateway) reply(ctx context.Context, m telegram.Incoming, routes []config.Route) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	text := strings.TrimSpace(m.Text)
	if compact := normalize(text); tones.MatchString(compact) && g.sendTones(ctx, m.From, strings.ToUpper(compact)) {
		return
	}
	call := strings.EqualFold(text, "/call")
	if text == "" || (strings.HasPrefix(text, "/") && !call) {
		g.command(ctx, m.From, m.Text, routes)
		return
	}
	header, err := g.telegram.Replied(ctx, m.ReplyTo)
	if err != nil {
		g.log.Warn("read replied message failed", "error", err)
	}
	if header.Number == "" {
		g.command(ctx, m.From, m.Text, routes)
		return
	}
	route, ok := g.routeByLabel(ctx, routes, header.SIM)
	if !ok {
		g.send(ctx, m.From, fmt.Sprintf(g.words().unknownSIM, header.SIM))
		return
	}
	if call {
		g.requestDial(ctx, m.From, route, header.Number)
		return
	}
	number := normalize(header.Number)
	if !dialable.MatchString(number) {
		g.send(ctx, m.From, fmt.Sprintf(g.words().badNumber, header.Number))
		return
	}
	g.sendSMS(ctx, m.From, route, number, text)
}

// routeByLabel finds the user's route that a notice's SIM label names, by the rule
// of telegram.SIMLabel; a user with one route needs no match.
func (g *Gateway) routeByLabel(ctx context.Context, routes []config.Route, label string) (config.Route, bool) {
	if len(routes) == 1 {
		return routes[0], true
	}
	devices, _ := g.modem.Devices(ctx) // Without them, labels that are own numbers do not match.
	for _, route := range routes {
		ownNumber := ""
		if i := slices.IndexFunc(devices, func(d modem.Device) bool { return d.SIMID == route.ICCID }); i >= 0 {
			ownNumber = devices[i].OwnNumber
		}
		if telegram.SIMLabel(g.cfg.Language, route.Name, ownNumber, route.ICCID) == label {
			return route, true
		}
	}
	return config.Route{}, false
}

// command handles a text command or a bare number.
func (g *Gateway) command(ctx context.Context, from int64, text string, routes []config.Route) {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return
	}
	command := strings.ToLower(fields[0])
	switch command {
	case "/call", "/sms":
		args := fields[1:]
		selector := ""
		if len(args) > 0 && strings.HasPrefix(args[0], "@") {
			selector, args = args[0][1:], args[1:]
		}
		route, err := pickRoute(routes, selector)
		if err != nil {
			g.later(ctx, from, fmt.Sprintf(g.words().unknownSIM, selector))
			return
		}
		if len(args) == 0 {
			g.later(ctx, from, g.words().help)
			return
		}
		if command == "/call" {
			g.requestDial(ctx, from, route, strings.Join(args, ""))
			return
		}
		number := normalize(args[0])
		body := textAfter(text, args[0])
		if !dialable.MatchString(number) || body == "" {
			g.later(ctx, from, g.words().help)
			return
		}
		g.tasks.Go(func() { g.sendSMS(ctx, from, route, number, body) })
	case "/hangup":
		if !g.hangUp(from) {
			g.later(ctx, from, g.words().noCall)
		}
	default:
		// Digits during the user's call are tones; otherwise a bare number is dialed.
		compact := normalize(text)
		if tones.MatchString(compact) && g.sendTones(ctx, from, strings.ToUpper(compact)) {
			return
		}
		if dialable.MatchString(compact) {
			g.requestDial(ctx, from, routes[0], compact)
			return
		}
		g.later(ctx, from, g.words().help)
	}
}

func (g *Gateway) requestDial(ctx context.Context, user int64, route config.Route, number string) {
	number = normalize(number)
	if !dialable.MatchString(number) {
		g.later(ctx, user, fmt.Sprintf(g.words().badNumber, number))
		return
	}
	if !g.submit(job{dial: &dial{user: user, route: route, number: number}}) {
		g.later(ctx, user, g.words().busy)
	}
}

// sendTones sends DTMF on the user's connected call; false means there is none.
func (g *Gateway) sendTones(ctx context.Context, user int64, digits string) bool {
	g.mu.Lock()
	active := g.active
	g.mu.Unlock()
	if active == nil || active.user != user || active.call == "" {
		return false
	}
	call := active.call
	g.tasks.Go(func() {
		toneCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := g.modem.SendDTMF(toneCtx, call, digits); err != nil {
			g.log.Warn("DTMF failed", "error", err)
		}
	})
	return true
}

// hangUp ends the user's call; false means there is none.
func (g *Gateway) hangUp(user int64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active == nil || g.active.user != user {
		return false
	}
	g.active.cancel()
	return true
}

func (g *Gateway) sendSMS(ctx context.Context, user int64, route config.Route, number, body string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	devices, err := g.modem.Devices(ctx)
	if err != nil {
		g.send(ctx, user, fmt.Sprintf(g.words().smsFailed, err))
		return
	}
	i := slices.IndexFunc(devices, func(d modem.Device) bool { return d.SIMID == route.ICCID })
	if i < 0 {
		g.send(ctx, user, fmt.Sprintf(g.words().smsFailed, errors.New("the SIM is not in a connected modem")))
		return
	}
	if err := g.modem.SendSMS(ctx, devices[i].Path, number, body); err != nil {
		g.log.Warn("SMS not sent", "modem", devices[i].Path, "error", err)
		g.send(ctx, user, fmt.Sprintf(g.words().smsFailed, err))
		return
	}
	g.send(ctx, user, fmt.Sprintf(g.words().smsSent, number))
}

// later sends a reply without holding up the caller.
func (g *Gateway) later(ctx context.Context, user int64, text string) {
	g.tasks.Go(func() { g.send(ctx, user, text) })
}

// routesFor lists the routes a user receives, in configuration order.
func (g *Gateway) routesFor(user int64) []config.Route {
	id := strconv.FormatInt(user, 10)
	var routes []config.Route
	for _, route := range g.cfg.Routes {
		if slices.Contains(route.Recipients, id) {
			routes = append(routes, route)
		}
	}
	return routes
}

// pickRoute selects by name (any case) or by the last digits of the ICCID; empty picks the first.
func pickRoute(routes []config.Route, selector string) (config.Route, error) {
	if selector == "" {
		return routes[0], nil
	}
	for _, route := range routes {
		if strings.EqualFold(route.Name, selector) ||
			(len(selector) >= 4 && strings.HasSuffix(route.ICCID, selector)) {
			return route, nil
		}
	}
	return config.Route{}, errors.New("no matching SIM")
}

func normalize(number string) string {
	return numberSeparators.Replace(strings.TrimSpace(number))
}

// textAfter returns the message text after the first occurrence of token, keeping its line breaks.
func textAfter(text, token string) string {
	i := strings.Index(text, token)
	if i < 0 {
		return ""
	}
	return strings.TrimSpace(text[i+len(token):])
}

// ringback plays a ringback tone on the Telegram call until the dialed call is
// answered or ends, the user hangs up, or the dial timeout passes. It returns the
// call's last state; CallUnknown means none was reached.
func (g *Gateway) ringback(ctx context.Context, peer Peer, call dbus.ObjectPath) int32 {
	enc, err := opus.NewEncoder(opus.EncoderConfig{SampleRate: voice.SampleRate, Channels: 1, Bitrate: opusBitrate})
	if err != nil {
		return modem.CallUnknown
	}
	frame := make([]int16, voice.FrameSamples)
	packet := make([]byte, 1276)
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	poll := time.NewTicker(g.poll)
	defer poll.Stop()
	deadline := time.After(g.dialTimeout)
	for n := 0; ; {
		select {
		case <-ctx.Done():
			return modem.CallUnknown
		case <-peer.Done():
			return modem.CallUnknown
		case <-deadline:
			return modem.CallUnknown
		case <-poll.C:
			state, err := g.modem.CallState(ctx, call)
			if err == nil && (state == modem.CallActive || state == modem.CallTerminated) {
				return state
			}
		case <-tick.C:
			ringbackFrame(frame, n)
			n++
			if size, err := enc.Encode(frame, packet); err == nil {
				_ = peer.Send(packet[:size])
			}
		}
	}
}

// ringbackFrame fills frame n of a 425 Hz tone, one second on and four off.
func ringbackFrame(frame []int16, n int) {
	on := n%250 < 50
	for i := range frame {
		if !on {
			frame[i] = 0
			continue
		}
		t := float64(n*len(frame)+i) / voice.SampleRate
		frame[i] = int16(5000 * math.Sin(2*math.Pi*425*t))
	}
}
