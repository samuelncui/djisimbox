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

	"github.com/tphakala/go-opus/opus"

	"github.com/samuelncui/djisimbox/internal/config"
	"github.com/samuelncui/djisimbox/internal/simbox"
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
	busy, noCall, noPhone, callsOff, pickSIM, unknownSIM, sharedName, badNumber, unavailable, noCallback, smsSent, smsFailed, calling string
	// Why an SMS or a SIM is not usable now.
	smsNumberOnly, smsPending, smsUnknown, smsRefused, noModem, noAudio, noLink, seeLog string
	// What the network says later about an SMS, and how long that took.
	smsDelivered, smsRetrying, smsUndelivered, seconds, minutes, hours string
	// What to say when a Telegram call fails, and when phone calls stop altogether.
	noMedia, phoneStopped string
	// That the assistant cannot take a call, and why it passes one on when the caller did not say it.
	assistFailed, assistLost, assistUnclear string
	// What becomes of a call that an agent asks for, and why it came to nothing or broke off.
	errandAsk, errandBegun, errandDeclined, errandExpired, errandWithdrawn, errandOver, errandLost, errandFailed string
	// The same for a call at a later time.
	errandAskLater, errandScheduled, errandCanceled, errandExpiredLater, errandMissed string
	// What to say when a SIM stops receiving, with noModem, noNetwork, noLink or seeLog as the reason, and when it is
	// back.
	simLost, simBack, noNetwork string
	callReasons                 map[telegram.Reason]string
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
			"用 Telegram 打给打电话账号：回拨最近一个来电",
		helpSIMs:       "有多张卡可用时，会先问你用哪张；也可以在命令后加 @卡名或 ICCID 尾号直接指定，例如 /sms @5678 +6591234567",
		busy:           "现在有一通电话。请等它结束，然后再试。",
		noCall:         "现在没有通话。",
		noPhone:        "打电话功能没有设置。要设置它，请在设备上运行 sudo djisimbox setup。",
		callsOff:       "这张卡不能打电话。设置里关闭了这张卡的通话。",
		pickSIM:        "请先选一张卡。点那条消息下面的按钮。如果没有按钮，请重新发命令。",
		unknownSIM:     "没有找到这张卡：%s。请检查卡名或 ICCID 尾号。",
		sharedName:     "不止一张卡叫 %s。请重新发命令，在命令后面加 @ 和 ICCID 的最后至少四位。",
		badNumber:      "%s 不是电话号码，不能打电话或发短信给它。电话号码的例子：+6591234567。",
		unavailable:    "这张卡现在不能打电话。原因：%s。",
		noCallback:     "没有可以回拨的来电。请发 /call 和号码。",
		smsSent:        "短信已发送到 %s。",
		smsFailed:      "短信没有发出。原因：%s。",
		smsNumberOnly:  "请在 /sms 后面只写号码。短信内容写在下一条消息里。",
		smsPending:     "发给 %s 的短信还没有结果。请不要再发一次。有结果时，我会告诉你。",
		smsUnknown:     "我不知道发给 %s 的短信有没有发出。模块没有给出明确的结果。再发一次之前，请先问对方有没有收到。",
		smsRefused:     "模块拒绝了这条短信",
		smsDelivered:   "短信已送达 %s。用时 %s。",
		smsRetrying:    "发给 %s 的短信还没有送达。运营商会继续尝试。你不用操作。",
		smsUndelivered: "发给 %s 的短信没有送达。运营商已经停止尝试。请检查号码，或者稍后再发一次。",
		seconds:        "%d 秒", minutes: "%d 分钟", hours: "%d 小时",
		noModem:      "没有找到插着这张卡的模块",
		noAudio:      "模块的通话声音没有准备好。请一分钟后再试。如果还是不行，细节在设备的日志里",
		noLink:       "插着模块的设备连不上",
		seeLog:       "不清楚，细节在设备的日志里",
		simLost:      "%s 收不到短信和电话，已经超过 %d 分钟。原因：%s。恢复时，我会告诉你。",
		simBack:      "%s 恢复了。它可以收短信和电话了。",
		noNetwork:    "这张卡没有连上运营商的网络",
		noMedia:      "Telegram 电话接通了，但是没有声音。设备的网络可能不允许 UDP，Telegram 电话要用它。请检查路由器的设置。",
		phoneStopped: "打电话功能停止了。Telegram 登出了打电话账号。请在设备上运行 sudo djisimbox setup，重新登录。短信不受影响。",
		callReasons: map[telegram.Reason]string{
			telegram.ReasonOther:      "Telegram 电话没有打通。细节在设备的日志里。",
			telegram.ReasonNotContact: "Telegram 电话没有打通。你和打电话账号不是联系人。请互相添加联系人。",
			telegram.ReasonPrivacy:    "Telegram 电话没有打通。你的 Telegram 设置不允许打电话账号呼叫你。请检查隐私设置和黑名单。",
			telegram.ReasonLoggedOut:  "Telegram 电话没有打通。Telegram 登出了打电话账号。请在设备上运行 sudo djisimbox setup，重新登录。",
			telegram.ReasonOffline:    "Telegram 电话没有打通。打电话账号现在连不上 Telegram。请稍后再试。",
		},
		assistFailed:  "AI 不能接这通电话。我现在打给你。细节在设备的日志里。",
		assistLost:    "AI 断线了，没有问完",
		assistUnclear: "对方没有说清楚，AI 的时间已经用完",

		errandAsk:       "AI 会在电话里办这个任务。你同意吗？如果 %d 分钟内没有回答，AI 就不打这个电话。",
		errandBegun:     "AI 现在打电话。如果要停止，请发 /hangup。",
		errandDeclined:  "你拒绝了。AI 不打这个电话。",
		errandExpired:   "%d 分钟内没有回答。AI 不打这个电话。",
		errandWithdrawn: "请求取消了。AI 不打这个电话。",
		errandOver:      "这个请求已经结束。",
		errandLost:      "AI 在通话中断线了。任务可能没有办完。",
		errandFailed:    "AI 没有准备好，所以没有拨号。细节在设备的日志里。",

		errandAskLater:     "现在离打电话还有 %s。到了时间，AI 会直接打，不再问你。你同意吗？如果到了时间还没有回答，AI 就不打。",
		errandScheduled:    "已经定好。到了时间，AI 会打这个电话。",
		errandCanceled:     "你取消了。AI 不打这个电话。",
		errandExpiredLater: "到了时间还没有回答。AI 不打这个电话。",
		errandMissed:       "AI 没有打这个定时电话，以后也不会再打。可能是线路被占用，卡不能用，程序没有运行，或者设置改过。",

		calling:    "我先打给你。你接起后，我再拨号。",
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
		helpSIMs:       "With several SIMs I ask which one to use; or name it after the command by @name or the ICCID's last digits, such as /sms @5678 +6591234567",
		busy:           "A call is in progress. Wait until it ends. Then try again.",
		noCall:         "There is no call now.",
		noPhone:        "Phone calls are not set up. To set them up, run sudo djisimbox setup on the device.",
		callsOff:       "This SIM cannot make calls. Its settings turn calls off.",
		pickSIM:        "Pick a SIM first. Tap a button below that message. If there is no button, send the command again.",
		unknownSIM:     "There is no such SIM: %s. Check the name or the last digits of the ICCID.",
		sharedName:     "More than one SIM has the name %s. Send the command again. After the command, add @ and at least the last four characters of the ICCID.",
		badNumber:      "%s is not a phone number. You cannot call it or send an SMS to it. Example of a phone number: +6591234567.",
		unavailable:    "This SIM cannot make calls now. Cause: %s.",
		noCallback:     "There is no caller to call back. Send /call and a number.",
		smsSent:        "The SMS was sent to %s.",
		smsFailed:      "The SMS was not sent. Cause: %s.",
		smsNumberOnly:  "Write only the number after /sms. Write the text in the next message.",
		smsPending:     "There is no result yet for the SMS to %s. Do not send it again. I will tell you the result.",
		smsUnknown:     "I do not know if the SMS to %s was sent. The modem gave no clear result. Before you send it again, ask the recipient.",
		smsRefused:     "the modem refused this SMS",
		smsDelivered:   "The SMS was delivered to %s. It took %s.",
		smsRetrying:    "The SMS to %s is not delivered yet. The carrier will try again. You do not have to do anything.",
		smsUndelivered: "The SMS to %s was not delivered. The carrier stopped trying. Check the number, or send the SMS again later.",
		seconds:        "%d s", minutes: "%d min", hours: "%d h",
		noModem:      "no connected modem has this SIM",
		noAudio:      "the call audio of the modem is not ready. Try again in one minute. If it still fails, the log of the device has the details",
		noLink:       "the device with the modems cannot be reached",
		seeLog:       "unknown, but the log of the device has the details",
		simLost:      "%s cannot receive SMS or calls. This started more than %d minutes ago. Cause: %s. I will tell you when it works again.",
		simBack:      "%s works again. It can receive SMS and calls.",
		noNetwork:    "this SIM is not connected to the network of its carrier",
		noMedia:      "The Telegram call was answered, but there is no sound. The network of the device possibly does not allow UDP, which Telegram calls need. Check the settings of the router.",
		phoneStopped: "Phone calls stopped. Telegram signed the phone-call account out. Run sudo djisimbox setup on the device to sign in again. SMS continue to work.",
		callReasons: map[telegram.Reason]string{
			telegram.ReasonOther:      "The Telegram call was not connected. The log of the device has the details.",
			telegram.ReasonNotContact: "The Telegram call was not connected. You and the phone-call account are not contacts. Add each other as contacts.",
			telegram.ReasonPrivacy:    "The Telegram call was not connected. Your Telegram settings do not let the phone-call account call you. Check your privacy settings and your block list.",
			telegram.ReasonLoggedOut:  "The Telegram call was not connected. Telegram signed the phone-call account out. Run sudo djisimbox setup on the device to sign in again.",
			telegram.ReasonOffline:    "The Telegram call was not connected. The phone-call account cannot connect to Telegram now. Try again later.",
		},
		assistFailed:  "The AI cannot answer this call. I call you now. The log of the device has the details.",
		assistLost:    "the AI lost its connection before it was done",
		assistUnclear: "the caller did not say clearly what it is about before the AI's time was over",

		errandAsk:       "The AI will do this task on the phone. Do you approve? If you do not answer in %d minutes, the AI will not make this call.",
		errandBegun:     "The AI makes the call now. To stop it, send /hangup.",
		errandDeclined:  "You declined. The AI does not make this call.",
		errandExpired:   "There was no answer in %d minutes. The AI does not make this call.",
		errandWithdrawn: "The request was canceled. The AI does not make this call.",
		errandOver:      "This request is over.",
		errandLost:      "The AI lost its connection during the call. It is possible that the task is not done.",
		errandFailed:    "The AI was not ready, so it did not dial. The log of the device has the details.",

		errandAskLater:     "It is %s until the call. At that time, the AI will make it and will not ask you again. Do you approve? If you do not answer before then, the AI will not make it.",
		errandScheduled:    "This is settled. The AI will make this call at that time.",
		errandCanceled:     "You canceled it. The AI does not make this call.",
		errandExpiredLater: "There was no answer before the time of the call. The AI does not make it.",
		errandMissed:       "The AI did not make this scheduled call, and will not make it later. It is possible that the line was busy, that the SIM could not be used, that the program did not run or that the settings were changed.",

		calling:    "I call you first. I dial the number after you answer.",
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
		g.request(ctx, m.From, telegram.AskCallNumber, m.Contact, routes)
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
			g.request(ctx, m.From, telegram.AskCallNumber, m.Contact, routes)
			return
		}
		g.command(service, m.From, m.Text, routes)
		return
	}
	if header.SIM == "" && len(routes) > 1 {
		g.send(ctx, m.From, g.words().pickSIM) // A question which SIM to use, answered in writing.
		return
	}
	route, err := g.routeByLabel(routes, header.SIM)
	if err != nil {
		g.send(ctx, m.From, g.simProblem(err, header.SIM))
		return
	}
	switch header.Ask {
	case telegram.AskCallNumber:
		g.request(ctx, m.From, telegram.AskCallNumber, text, []config.Route{route})
		return
	case telegram.AskSMSNumber:
		g.askSMSText(ctx, m.From, header.SIM, text)
		return
	}
	if call {
		g.request(ctx, m.From, telegram.AskCallNumber, header.Number, []config.Route{route})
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

	// A call for an agent is approved or declined.
	if id, approved := telegram.ParseApproval(p.Data); id != "" {
		return g.decide(p.From, id, approved)
	}

	// A SIM picked for a call or an SMS goes on with the number of the question, if it had one.
	header := telegram.ParseHeader(p.Message)
	if ask, iccid := telegram.ParseSIMChoice(p.Data); ask != telegram.AskNothing {
		return g.picked(ctx, p, ask, iccid, header.Number, routes)
	}

	// The other buttons call or write to a number: one of those offered, or that of the message with the button.
	ask, number := telegram.ParseContact(p.Data)
	if ask == telegram.AskNothing {
		number = header.Number
	}
	if p.Data == telegram.ActionCall {
		ask = telegram.AskCallNumber
	}
	if number == "" {
		return ""
	}
	route, err := g.routeByLabel(routes, header.SIM)
	if err != nil {
		return g.simProblem(err, header.SIM)
	}
	switch {
	case p.Data == telegram.ActionSMS:
		g.prompt(ctx, p.From, telegram.FormatSMSPrompt(g.cfg.Language, header.SIM, number, true))
		return ""
	case ask == telegram.AskNothing:
		return ""
	}
	reply := g.begin(ctx, p.From, ask, number, []config.Route{route})
	if reply == "" && ask == telegram.AskCallNumber {
		return g.words().calling
	}
	return reply
}

// picked goes on with a call or an SMS from the SIM the user picked, and returns the text to show briefly.
func (g *Gateway) picked(ctx context.Context, p telegram.Press, ask telegram.Ask, iccid, number string,
	routes []config.Route) string {
	i := slices.IndexFunc(routes, func(r config.Route) bool { return r.ICCID == iccid })
	if i < 0 {
		return fmt.Sprintf(g.words().unknownSIM, telegram.SIMLabel(g.cfg.Language, "", "", iccid))
	}
	if reply := g.begin(ctx, p.From, ask, number, routes[i:i+1]); reply != "" {
		return reply
	}

	// The question is answered; its buttons stay only when nothing came of it.
	if err := g.chat.ClearKeyboard(ctx, strconv.FormatInt(p.From, 10), p.MessageID); err != nil {
		g.log.Debug("choice of SIM not removed", "error", err)
	}
	if ask == telegram.AskCallNumber && number != "" {
		return g.words().calling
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
func (g *Gateway) labelFor(route config.Route) string {
	sim, _ := g.live.SIM(route.ICCID) // Without it, a SIM that knows its own number is named by another.
	return route.Label(g.cfg.Language, sim.Number)
}

// routeByLabel finds the user's route that a notice's SIM label names, by the rule
// of config.Route.Label; a user with one route needs no match.
func (g *Gateway) routeByLabel(routes []config.Route, label string) (config.Route, error) {
	if len(routes) == 1 {
		return routes[0], nil
	}

	// Compare with every route: a label that fits two of them must not pick either.
	var found []config.Route
	for _, route := range routes {
		if g.labelFor(route) == label {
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
		candidates, number, err := pickRoutes(routes, text[len(fields[0]):])
		if err != nil {
			g.later(ctx, from, g.simProblem(err, number))
			return
		}
		ask := telegram.AskCallNumber
		if command == "/sms" {
			ask = telegram.AskSMSNumber
		}
		g.request(ctx, from, ask, number, candidates)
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
			g.request(ctx, from, telegram.AskCallNumber, compact, routes)
			return
		}
		g.later(ctx, from, g.help(routes))
	}
}

// request is begin for a message, which is answered when nothing comes of it.
func (g *Gateway) request(ctx context.Context, user int64, ask telegram.Ask, number string, routes []config.Route) {
	if reply := g.begin(ctx, user, ask, number, routes); reply != "" {
		g.later(ctx, user, reply)
	}
}

// begin starts a call or an SMS, as ask says, from one of routes. It asks for what is missing, one thing at a
// time: the SIM when several can do it, then the number, then the text. It returns why it cannot, or "".
func (g *Gateway) begin(ctx context.Context, user int64, ask telegram.Ask, number string, routes []config.Route) string {
	// Leave out the SIMs that are kept out of phone calls.
	call := ask == telegram.AskCallNumber
	if call && g.phone == nil {
		return g.words().noPhone
	}
	if call {
		routes = slices.DeleteFunc(slices.Clone(routes), config.Route.CallsOff)
	}
	if len(routes) == 0 {
		return g.words().callsOff
	}

	// Only a number follows /sms: a text on the same line could not be told from a number typed with spaces.
	number = normalize(number)
	if number != "" && !dialable.MatchString(number) {
		if call {
			return fmt.Sprintf(g.words().badNumber, number)
		}
		return g.words().smsNumberOnly
	}

	// Ask for the next thing, or call. The question is put together after the message or tap that led to it is done with.
	ctx = context.WithoutCancel(ctx)
	switch {
	case len(routes) > 1:
		g.tasks.Go(func() { g.askSIM(ctx, user, ask, number, routes) })
	case number == "":
		g.tasks.Go(func() { g.askNumber(ctx, user, ask, g.labelFor(routes[0])) })
	case call:
		if !g.submit(job{dial: &dial{user: user, route: routes[0], number: number}}) {
			return g.words().busy
		}
	default:
		g.tasks.Go(func() { g.askSMSText(ctx, user, g.labelFor(routes[0]), number) })
	}
	return ""
}

// askNumber asks for the number to call or send an SMS to, from the SIM label names, and offers those the user
// was in touch with. Telegram takes buttons and an opened reply only in separate messages.
func (g *Gateway) askNumber(ctx context.Context, user int64, ask telegram.Ask, label string) {
	g.mu.Lock()
	contacts := g.contacts[user]
	g.mu.Unlock()
	if len(contacts) > 0 {
		text, keyboard := telegram.FormatContacts(g.cfg.Language, label, ask, contacts)
		g.sendWith(ctx, user, text, keyboard)
	}
	g.prompt(ctx, user, telegram.FormatNumberPrompt(g.cfg.Language, label, ask))
}

// askSIM asks from which SIM to call or send an SMS.
func (g *Gateway) askSIM(ctx context.Context, user int64, ask telegram.Ask, number string, routes []config.Route) {
	sims := make([]telegram.SIM, 0, len(routes))
	for _, route := range routes {
		sims = append(sims, telegram.SIM{ICCID: route.ICCID, Label: g.labelFor(route)})
	}
	text, keyboard := telegram.FormatSIMChoice(g.cfg.Language, ask, number, sims)
	g.sendWith(ctx, user, text, keyboard)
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
		if err := g.box.Tones(toneCtx, call, digits); err != nil {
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
	// A report of the delivery can come at any time from now on. It goes into the message that says how the
	// send went, so it waits for that one; answered holds its ID.
	var id int64
	answered := make(chan int64, 1)
	defer func() { answered <- id }()
	retrying := false
	report := func(r simbox.Report) {
		// Someone who was told of trouble is also told that it is over, which a changed message would not do.
		late := retrying
		retrying = r.Outcome == simbox.Retrying
		g.tasks.Go(func() {
			id := <-answered
			answered <- id
			if late {
				id = 0
			}
			g.smsReported(ctx, user, number, id, r)
		})
	}

	// Wait for the modem's answer, saying once that it is still pending.
	started, sim := time.Now(), suffix(route.ICCID)
	sms := simbox.SMS{ID: simbox.NewID(), ICCID: route.ICCID, Number: number, Text: body}
	g.expect(sms.ID, report)
	result := make(chan error, 1)
	go func() { result <- g.box.Send(ctx, sms) }()
	var err error
	select {
	case err = <-result:
	case <-time.After(g.smsWait):
		g.send(ctx, user, fmt.Sprintf(g.words().smsPending, number))
		err = <-result
	}

	// An unreported send may have left the modem, so it is not called a failure.
	if err != nil {
		g.log.Warn("SMS not confirmed sent", "sim_suffix", sim, "error", err)
	}
	switch {
	case errors.Is(err, simbox.ErrOutcomeUnknown):
		g.send(ctx, user, fmt.Sprintf(g.words().smsUnknown, number))
	case errors.Is(err, simbox.ErrNoSIM), errors.Is(err, simbox.ErrModems), errors.Is(err, simbox.ErrUnreachable):
		g.send(ctx, user, fmt.Sprintf(g.words().smsFailed, g.cause(err)))
	case err != nil:
		g.send(ctx, user, fmt.Sprintf(g.words().smsFailed, g.words().smsRefused))
	default:
		g.log.Info("SMS sent", "sim_suffix", sim, "seconds", time.Since(started).Seconds())
		id = g.sendWith(ctx, user, fmt.Sprintf(g.words().smsSent, number), nil)
		g.contacted(user, number)
	}
}

// maxSent is for how many SMS a report is waited for. Many carriers send none.
const maxSent = 256

// sentSMS is an SMS whose delivery may still be reported.
type sentSMS struct {
	id     string
	report func(simbox.Report)
}

// expect remembers who wants to hear of the delivery of an SMS.
func (g *Gateway) expect(id string, report func(simbox.Report)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.sent = append(g.sent[max(len(g.sent)-maxSent+1, 0):], sentSMS{id: id, report: report})
}

// Report takes what the network says about an SMS. Nobody waits for that of an SMS sent before the program was
// started again.
func (g *Gateway) Report(r simbox.Report) {
	g.mu.Lock()
	i := slices.IndexFunc(g.sent, func(s sentSMS) bool { return s.id == r.SMS })
	if i < 0 {
		g.mu.Unlock()
		return
	}
	report := g.sent[i].report
	if r.Outcome != simbox.Retrying { // Otherwise another one follows.
		g.sent = slices.Delete(slices.Clone(g.sent), i, i+1)
	}
	g.mu.Unlock()
	report(r)
}

// smsReported tells the user what became of an SMS after it was sent. A delivery only changes sent, the message
// that said so, unless that is 0; anything else is news.
func (g *Gateway) smsReported(ctx context.Context, user int64, number string, sent int64, r simbox.Report) {
	g.log.Info("SMS delivery reported", "outcome", r.Outcome, "seconds", r.After.Seconds())
	switch r.Outcome {
	case simbox.Delivered:
		g.replace(ctx, user, sent, fmt.Sprintf(g.words().smsDelivered, number, g.elapsed(r.After)), nil)
	case simbox.Retrying:
		g.send(ctx, user, fmt.Sprintf(g.words().smsRetrying, number))
	case simbox.Undelivered:
		g.send(ctx, user, fmt.Sprintf(g.words().smsUndelivered, number))
	}
}

// replace changes the text of a message to the user and the buttons under it, or sends a new one when it cannot.
func (g *Gateway) replace(ctx context.Context, user, id int64, text string, keyboard telegram.Keyboard) {
	if id != 0 {
		editCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		err := g.chat.Edit(editCtx, strconv.FormatInt(user, 10), id, text, keyboard)
		if err == nil {
			return
		}
		g.log.Warn("message not changed", "error", err)
	}
	g.sendWith(ctx, user, text, keyboard)
}

// elapsed words a duration in the largest unit that keeps it above one.
func (g *Gateway) elapsed(d time.Duration) string {
	w := g.words()
	switch {
	case d < 2*time.Minute:
		return fmt.Sprintf(w.seconds, max(1, int(d.Round(time.Second)/time.Second)))
	case d < 2*time.Hour:
		return fmt.Sprintf(w.minutes, int(d/time.Minute))
	}
	return fmt.Sprintf(w.hours, int(d/time.Hour))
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

// pickRoutes reads the optional "@name" before a command's arguments and returns the
// SIM it selects and what follows. A name may contain spaces, so the longest name the
// text starts with wins; otherwise the word ends the SIM's ICCID. Without a selector
// every SIM is left to choose from. When it selects none, the error is errNoSIM or
// errSharedName and rest is what was typed.
func pickRoutes(routes []config.Route, args string) (_ []config.Route, rest string, err error) {
	args = strings.Join(strings.Fields(args), " ") // As in configured names, any space is a plain one.
	selector, found := strings.CutPrefix(args, "@")
	if !found {
		return routes, args, nil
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
		return nil, named.Name, errSharedName
	}
	if named.Name != "" {
		return []config.Route{named}, strings.TrimSpace(selector[len(named.Name):]), nil
	}

	// At least four characters of the ICCID, which may hold the letters A-F.
	word := selector
	if end := strings.IndexFunc(selector, unicode.IsSpace); end >= 0 {
		word = selector[:end]
	}
	rest = strings.TrimSpace(selector[len(word):])
	if word == "" {
		return routes, rest, nil
	}
	for _, route := range routes {
		if len(word) >= 4 && strings.HasSuffix(strings.ToUpper(route.ICCID), strings.ToUpper(word)) {
			return []config.Route{route}, rest, nil
		}
	}
	return nil, word, errNoSIM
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
// answered or ends, the user hangs up, or ctx ends. It returns the
// call as it is then, and whether it was answered or ended.
func (g *Gateway) ringback(ctx context.Context, peer Peer, call simbox.Call) (simbox.Call, bool) {
	enc, err := opus.NewEncoder(opus.EncoderConfig{SampleRate: voice.SampleRate, Channels: 1, Bitrate: opusBitrate})
	if err != nil {
		return call, false
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	reached := make(chan simbox.Call, 1)
	go func() {
		if now, err := g.live.Wait(ctx, call.ID, simbox.Active, simbox.Ended); err == nil {
			reached <- now
		}
	}()
	frame := make([]int16, voice.FrameSamples)
	packet := make([]byte, 1276)
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for n := 0; ; {
		select {
		case <-ctx.Done():
			return call, false
		case <-peer.Done():
			return call, false
		case now := <-reached:
			return now, true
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
