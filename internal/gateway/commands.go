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
	"unicode"
	"unicode/utf8"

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
	busy, noCall, noPhone, callsOff, unknownSIM, sharedName, badNumber, unavailable, noCallback, smsSent, smsFailed, calling string
	// Why an SMS or a SIM is not usable now.
	smsNumberOnly, smsPending, smsUnknown, smsRefused, noModem, noAudio, seeLog string
	// What to say when a Telegram call fails, and when phone calls stop altogether.
	noMedia, phoneStopped string
	callReasons           map[telegram.Reason]string
	// help is the command list: its SMS part, the part that needs phone calls, and the SIM selector.
	helpTitle, helpSMS, helpCalls, helpSIMs string
	// menu describes the commands in the bot's command menu.
	menuCall, menuSMS, menuHangup, menuHelp string
}

var replies = map[string]words{
	config.LanguageChinese: {
		helpTitle: "可用命令（输入框旁的菜单里也有）：",
		helpSMS: "/sms 号码：发短信，内容在下一条消息里写；只发 /sms 会先问号码\n" +
			"短信提醒下点「回短信」，或直接回复提醒：给对方回短信",
		helpCalls: "/call：打电话，会问你号码；也可以写 /call 号码，或直接发号码。先打给你，你接起后再拨出\n" +
			"分享通讯录联系人：拨打这个号码\n" +
			"提醒下点「回拨」，或回复提醒 /call：回拨\n" +
			"通话中：用弹出的拨号盘按键或挂断，也可以直接发数字\n" +
			"/hangup：挂断当前通话\n" +
			"用 Telegram 打给通话账号：回拨最近一个来电",
		helpSIMs:      "有多张卡时，在命令后加 @卡名或 ICCID 尾号，例如 /sms @5678 +6591234567",
		busy:          "正在通话中，请稍后再试。",
		noCall:        "当前没有进行中的通话。",
		noPhone:       "没有设置电话功能。",
		callsOff:      "这张卡设置为不打电话。要用别的卡，在 /call 后加 @卡名或 ICCID 尾号。",
		unknownSIM:    "找不到这张卡：%s",
		sharedName:    "有几张卡都叫 %s，分不清是哪张。请重新发命令，在后面加 @ 和 ICCID 末尾至少四位。",
		badNumber:     "号码无效：%s",
		unavailable:   "这张卡现在不能通话：%s",
		noCallback:    "没有可以回拨的来电。",
		smsSent:       "短信已发送到 %s",
		smsFailed:     "短信没有发出：%s",
		smsNumberOnly: "/sms 后面只写号码，短信内容在下一条消息里发。",
		smsPending:    "发给 %s 的短信还没有结果。请先不要重发，有结果我会告诉你。",
		smsUnknown:    "无法确定发给 %s 的短信是否已经发出。",
		smsRefused:    "模块拒绝发送这条短信，详情见日志",
		noModem:       "SIM 卡不在任何已连接的模块上",
		noAudio:       "这个模块的通话音频还没有就绪",
		seeLog:        "详情见日志",
		noMedia:       "Telegram 电话已接起，但声音没有接通。请检查设备所在的网络是否允许 UDP。",
		phoneStopped:  "电话功能已停用：通话账号需要重新登录，请在设备上运行 sudo djisimbox setup。短信照常收发。",
		callReasons: map[telegram.Reason]string{
			telegram.ReasonOther:      "Telegram 电话没有打通，详情见日志。",
			telegram.ReasonNotContact: "Telegram 电话没有打通：通话账号和你还没有互加联系人。",
			telegram.ReasonPrivacy:    "Telegram 电话没有打通：你的隐私设置或黑名单不允许通话账号呼叫你。",
			telegram.ReasonLoggedOut:  "Telegram 电话没有打通：通话账号需要重新登录，请在设备上运行 sudo djisimbox setup。",
			telegram.ReasonOffline:    "Telegram 电话没有打通：通话账号暂时连不上 Telegram，请稍后再试。",
		},
		calling:    "先打给你，接起后再拨出",
		menuCall:   "打电话",
		menuSMS:    "发短信",
		menuHangup: "挂断当前通话",
		menuHelp:   "使用说明",
	},
	config.LanguageEnglish: {
		helpTitle: "Commands (also in the menu next to the input field):",
		helpSMS: "/sms NUMBER: send an SMS; you write the text in the next message. /sms alone asks for the number first\n" +
			"Tap Reply by SMS under a notice, or reply to the notice: text the sender back",
		helpCalls: "/call: make a call; I ask for the number. Or write /call NUMBER, or just the number. I call you first, then dial once you answer\n" +
			"Share a contact: call its number\n" +
			"Tap Call back under a notice, or reply /call to it: call back\n" +
			"During a call: tap the keypad that appears for tones or to hang up, or send digits\n" +
			"/hangup: end the current call\n" +
			"Call the phone-call account on Telegram: call back the last caller",
		helpSIMs:      "With several SIMs, add @name or the ICCID's last digits after the command, such as /sms @5678 +6591234567",
		busy:          "A call is in progress. Try again later.",
		noCall:        "No call is in progress.",
		noPhone:       "Phone calls are not set up.",
		callsOff:      "Phone calls are off for this SIM. To use another one, add @name or the ICCID's last digits after /call.",
		unknownSIM:    "No such SIM: %s",
		sharedName:    "Several SIMs are named %s. Send the command again with @ and the last four or more characters of the ICCID.",
		badNumber:     "Not a phone number: %s",
		unavailable:   "This SIM cannot make calls now: %s",
		noCallback:    "There is no incoming call to call back.",
		smsSent:       "SMS sent to %s",
		smsFailed:     "SMS not sent: %s",
		smsNumberOnly: "Put only the number after /sms; send the SMS text in the next message.",
		smsPending:    "No result yet for the SMS to %s. Do not send it again; I will tell you the result.",
		smsUnknown:    "It is unknown whether the SMS to %s was sent.",
		smsRefused:    "the modem refused this SMS; details in the log",
		noModem:       "the SIM is not in a connected modem",
		noAudio:       "call audio is not ready for this modem",
		seeLog:        "details in the log",
		noMedia:       "You answered the Telegram call, but the sound did not connect. Check that the device's network allows UDP.",
		phoneStopped: "Phone calls are off: the phone-call account has to sign in again. Run sudo djisimbox setup " +
			"on the device. SMS keep working.",
		callReasons: map[telegram.Reason]string{
			telegram.ReasonOther:      "The Telegram call did not go through; details in the log.",
			telegram.ReasonNotContact: "The Telegram call did not go through: you and the phone-call account are not contacts yet.",
			telegram.ReasonPrivacy: "The Telegram call did not go through: your privacy settings or block list " +
				"do not allow calls from the phone-call account.",
			telegram.ReasonLoggedOut: "The Telegram call did not go through: the phone-call account has to sign in again. " +
				"Run sudo djisimbox setup on the device.",
			telegram.ReasonOffline: "The Telegram call did not go through: the phone-call account cannot reach Telegram " +
				"at the moment. Try again later.",
		},
		calling:    "Calling you first; I dial once you answer",
		menuCall:   "Make a call",
		menuSMS:    "Send an SMS",
		menuHangup: "End the current call",
		menuHelp:   "How to use",
	},
}

func (g *Gateway) words() words {
	if w, ok := replies[g.cfg.Language]; ok {
		return w
	}
	return replies[config.LanguageChinese]
}

// help lists what a user with these routes can do; the call part only when phone calls are
// set up and go through one of their SIMs.
func (g *Gateway) help(routes []config.Route) string {
	w := g.words()
	parts := []string{w.helpTitle, w.helpSMS}
	if g.phone != nil && slices.ContainsFunc(routes, func(r config.Route) bool { return !r.CallsOff() }) {
		parts = append(parts, w.helpCalls)
	}
	return strings.Join(append(parts, w.helpSIMs), "\n")
}

// Commands is the bot's command menu.
func (g *Gateway) Commands() []telegram.Command {
	w := g.words()
	var commands []telegram.Command
	if g.phone != nil {
		commands = append(commands, telegram.Command{Name: "call", Description: w.menuCall})
	}
	commands = append(commands, telegram.Command{Name: "sms", Description: w.menuSMS})
	if g.phone != nil {
		commands = append(commands, telegram.Command{Name: "hangup", Description: w.menuHangup})
	}
	return append(commands, telegram.Command{Name: "help", Description: w.menuHelp})
}

// Message handles a message a user sent to the bot. Only recipients of a route may
// use it; everyone else is ignored. It returns quickly: replies and SMS run in the
// background.
func (g *Gateway) Message(ctx context.Context, m telegram.Incoming) {
	routes := g.routesFor(m.From)
	if len(routes) == 0 {
		return
	}
	switch {
	case m.Replied != "":
		g.tasks.Go(func() { g.reply(ctx, m, routes) })
	case m.Contact != "":
		g.requestDial(ctx, m.From, routes[0], m.Contact)
	default:
		g.command(ctx, m.From, m.Text, routes)
	}
}

// reply acts on a reply to a notice, call record or prompt. To a message that names
// a number, /call calls it back and other text goes to it as an SMS; to a prompt for a
// number, the text or a shared contact is that number. Both use the message's SIM. A
// reply to any other message, and digits during the user's call, are ordinary messages.
func (g *Gateway) reply(service context.Context, m telegram.Incoming, routes []config.Route) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(service), 30*time.Second)
	defer cancel()
	text := strings.TrimSpace(m.Text)
	if text == "" {
		text = m.Contact
	}
	if compact := normalize(text); tones.MatchString(compact) && g.sendTones(ctx, m.From, strings.ToUpper(compact)) {
		return
	}
	call := strings.EqualFold(text, "/call")
	header := telegram.ParseHeader(m.Replied)
	if text == "" || (strings.HasPrefix(text, "/") && !call) || (header.Number == "" && header.Ask == telegram.AskNothing) {
		if m.Contact != "" && m.Text == "" {
			g.requestDial(ctx, m.From, routes[0], m.Contact)
			return
		}
		g.command(service, m.From, m.Text, routes)
		return
	}
	route, err := g.routeByLabel(ctx, routes, header.SIM)
	if err != nil {
		g.send(ctx, m.From, g.simProblem(err, header.SIM))
		return
	}
	switch header.Ask {
	case telegram.AskCallNumber:
		g.requestDial(ctx, m.From, route, text)
		return
	case telegram.AskSMSNumber:
		g.askSMSText(ctx, m.From, header.SIM, text)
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
	g.sendSMS(service, m.From, route, number, text)
}

// Press handles a tap on a button under the bot's messages. Only recipients' taps
// count; each is answered in the background with a brief text, if any.
func (g *Gateway) Press(ctx context.Context, p telegram.Press) {
	routes := g.routesFor(p.From)
	if len(routes) == 0 {
		return
	}
	g.tasks.Go(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := g.chat.Answer(ctx, p.ID, g.pressed(ctx, p, routes)); err != nil {
			g.log.Debug("button press not answered", "error", err)
		}
	})
}

// pressed acts on a button and returns the text to show briefly.
func (g *Gateway) pressed(ctx context.Context, p telegram.Press, routes []config.Route) string {
	switch {
	case p.Data == telegram.ActionHangup:
		if !g.hangUp(p.From) {
			return g.words().noCall
		}
		return ""
	case strings.HasPrefix(p.Data, telegram.ActionTone):
		key := strings.TrimPrefix(p.Data, telegram.ActionTone)
		if !tones.MatchString(key) || !g.sendTones(ctx, p.From, key) {
			return g.words().noCall
		}
		return ""
	}

	// Call back and reply by SMS act on the number of the message carrying the button.
	header := telegram.ParseHeader(p.Message)
	if header.Number == "" {
		return ""
	}
	route, err := g.routeByLabel(ctx, routes, header.SIM)
	if err != nil {
		return g.simProblem(err, header.SIM)
	}
	switch p.Data {
	case telegram.ActionCall:
		if reply := g.dial(p.From, route, header.Number); reply != "" {
			return reply
		}
		return g.words().calling
	case telegram.ActionSMS:
		g.prompt(ctx, p.From, telegram.FormatSMSPrompt(g.cfg.Language, header.SIM, header.Number, true))
	}
	return ""
}

// prompt asks the user for text that comes back as a reply.
func (g *Gateway) prompt(ctx context.Context, user int64, text string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if _, err := g.chat.Prompt(ctx, strconv.FormatInt(user, 10), text); err != nil {
		g.log.Warn("prompt not sent", "error", err)
	}
}

// askSMSText asks for the text of an SMS to number, from the SIM label names.
func (g *Gateway) askSMSText(ctx context.Context, user int64, label, number string) {
	if number = normalize(number); !dialable.MatchString(number) {
		g.send(ctx, user, fmt.Sprintf(g.words().badNumber, number))
		return
	}
	g.prompt(ctx, user, telegram.FormatSMSPrompt(g.cfg.Language, label, number, false))
}

// labelFor names a route's SIM the way notices do.
func (g *Gateway) labelFor(ctx context.Context, route config.Route) string {
	ownNumber := ""
	if devices, err := g.modem.Devices(ctx); err == nil {
		if i := slices.IndexFunc(devices, func(d modem.Device) bool { return d.SIMID == route.ICCID }); i >= 0 {
			ownNumber = devices[i].OwnNumber
		}
	}
	return route.Label(g.cfg.Language, ownNumber)
}

// routeByLabel finds the user's route that a notice's SIM label names, by the rule
// of config.Route.Label; a user with one route needs no match.
func (g *Gateway) routeByLabel(ctx context.Context, routes []config.Route, label string) (config.Route, error) {
	if len(routes) == 1 {
		return routes[0], nil
	}

	// Compare with every route: a label that fits two of them must not pick either.
	devices, _ := g.modem.Devices(ctx) // Without them, labels that are own numbers do not match.
	var found []config.Route
	for _, route := range routes {
		ownNumber := ""
		if i := slices.IndexFunc(devices, func(d modem.Device) bool { return d.SIMID == route.ICCID }); i >= 0 {
			ownNumber = devices[i].OwnNumber
		}
		if route.Label(g.cfg.Language, ownNumber) == label {
			found = append(found, route)
		}
	}
	switch len(found) {
	case 0:
		return config.Route{}, errNoSIM
	case 1:
		return found[0], nil
	}
	return config.Route{}, errSharedName
}

// simProblem tells why name selects no SIM.
func (g *Gateway) simProblem(err error, name string) string {
	if errors.Is(err, errSharedName) {
		return fmt.Sprintf(g.words().sharedName, name)
	}
	return fmt.Sprintf(g.words().unknownSIM, name)
}

// command handles a text command or a bare number.
func (g *Gateway) command(ctx context.Context, from int64, text string, routes []config.Route) {
	text = strings.TrimSpace(text)
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return
	}
	command := strings.ToLower(fields[0])
	switch command {
	case "/call", "/sms":
		route, args, err := pickRoute(routes, text[len(fields[0]):])
		switch {
		case err != nil:
			g.later(ctx, from, g.simProblem(err, args))
		case command == "/sms":
			g.smsCommand(ctx, from, route, args)
		case g.phone == nil:
			g.later(ctx, from, g.words().noPhone)
		case route.CallsOff():
			g.later(ctx, from, g.words().callsOff)
		case args == "":
			// Ask for the number, so the command menu's /call works on its own.
			g.tasks.Go(func() {
				g.prompt(ctx, from, telegram.FormatNumberPrompt(g.cfg.Language, g.labelFor(ctx, route), telegram.AskCallNumber))
			})
		default:
			g.requestDial(ctx, from, route, strings.Join(strings.Fields(args), ""))
		}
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
		g.later(ctx, from, g.help(routes))
	}
}

// smsCommand asks for what /sms still lacks. Only a number follows the command: a
// text on the same line could not be told from a number typed with spaces.
func (g *Gateway) smsCommand(ctx context.Context, from int64, route config.Route, args string) {
	if args == "" {
		g.tasks.Go(func() {
			g.prompt(ctx, from, telegram.FormatNumberPrompt(g.cfg.Language, g.labelFor(ctx, route), telegram.AskSMSNumber))
		})
		return
	}
	number := normalize(args)
	if !dialable.MatchString(number) {
		g.later(ctx, from, g.words().smsNumberOnly)
		return
	}
	g.tasks.Go(func() { g.askSMSText(ctx, from, g.labelFor(ctx, route), number) })
}

// requestDial queues a call to number for user, or tells them why it cannot.
func (g *Gateway) requestDial(ctx context.Context, user int64, route config.Route, number string) {
	if reply := g.dial(user, route, number); reply != "" {
		g.later(ctx, user, reply)
	}
}

// dial queues a call to number for user and returns why it could not, or "".
func (g *Gateway) dial(user int64, route config.Route, number string) string {
	if g.phone == nil {
		return g.words().noPhone
	}
	if route.CallsOff() {
		return g.words().callsOff
	}
	number = normalize(number)
	if !dialable.MatchString(number) {
		return fmt.Sprintf(g.words().badNumber, number)
	}
	if !g.submit(job{dial: &dial{user: user, route: route, number: number}}) {
		return g.words().busy
	}
	return ""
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

// sendSMS sends one SMS and tells the user how it went. ctx is the service's: a send
// takes as long as the modem needs, and only the service stopping cuts it short.
func (g *Gateway) sendSMS(ctx context.Context, user int64, route config.Route, number, body string) {
	// Find the modem that holds the SIM.
	devices, err := g.modem.Devices(ctx)
	if err != nil {
		g.log.Warn("SMS not sent: modems not listed", "error", err)
		g.send(ctx, user, fmt.Sprintf(g.words().smsFailed, g.words().seeLog))
		return
	}
	i := slices.IndexFunc(devices, func(d modem.Device) bool { return d.SIMID == route.ICCID })
	if i < 0 {
		g.log.Warn("SMS not sent", "error", errNoModem)
		g.send(ctx, user, fmt.Sprintf(g.words().smsFailed, g.words().noModem))
		return
	}

	// Wait for the modem's report, saying once that it is still pending.
	result := make(chan error, 1)
	go func() { result <- g.modem.SendSMS(ctx, devices[i].Path, number, body) }()
	select {
	case err = <-result:
	case <-time.After(g.smsWait):
		g.send(ctx, user, fmt.Sprintf(g.words().smsPending, number))
		err = <-result
	}

	// An unreported send may have left the modem, so it is not called a failure.
	if err != nil {
		g.log.Warn("SMS not confirmed sent", "modem", devices[i].Path, "error", err)
	}
	switch {
	case errors.Is(err, modem.ErrOutcomeUnknown):
		g.send(ctx, user, fmt.Sprintf(g.words().smsUnknown, number))
	case err != nil:
		g.send(ctx, user, fmt.Sprintf(g.words().smsFailed, g.words().smsRefused))
	default:
		g.send(ctx, user, fmt.Sprintf(g.words().smsSent, number))
	}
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

// Why "@name" selects no SIM.
var (
	errNoSIM      = errors.New("no such SIM")
	errSharedName = errors.New("several SIMs have this name")
)

// pickRoute reads the optional "@name" before a command's arguments and returns the
// SIM it selects and what follows. A name may contain spaces, so the longest name the
// text starts with wins; otherwise the word ends the SIM's ICCID. Without a selector
// the first SIM is used. When it selects none, the error is errNoSIM or errSharedName and
// rest is what was typed.
func pickRoute(routes []config.Route, args string) (_ config.Route, rest string, err error) {
	args = strings.Join(strings.Fields(args), " ") // As in configured names, any space is a plain one.
	selector, found := strings.CutPrefix(args, "@")
	if !found {
		return routes[0], args, nil
	}
	var named config.Route
	same := 0
	for _, route := range routes {
		if route.Name == "" || len(route.Name) < len(named.Name) || !startsWithName(selector, route.Name) {
			continue
		}
		if len(route.Name) > len(named.Name) {
			named, same = route, 0
		}
		same++
	}
	if same > 1 {
		return config.Route{}, named.Name, errSharedName
	}
	if named.Name != "" {
		return named, strings.TrimSpace(selector[len(named.Name):]), nil
	}

	// At least four characters of the ICCID, which may hold the letters A-F.
	word := selector
	if end := strings.IndexFunc(selector, unicode.IsSpace); end >= 0 {
		word = selector[:end]
	}
	rest = strings.TrimSpace(selector[len(word):])
	if word == "" {
		return routes[0], rest, nil
	}
	for _, route := range routes {
		if len(word) >= 4 && strings.HasSuffix(strings.ToUpper(route.ICCID), strings.ToUpper(word)) {
			return route, rest, nil
		}
	}
	return config.Route{}, word, errNoSIM
}

// startsWithName reports whether text begins with name, in any case, as whole words.
func startsWithName(text, name string) bool {
	if len(text) < len(name) || !strings.EqualFold(text[:len(name)], name) {
		return false
	}
	next, size := utf8.DecodeRuneInString(text[len(name):])
	return size == 0 || unicode.IsSpace(next)
}

func normalize(number string) string {
	return numberSeparators.Replace(strings.TrimSpace(number))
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
