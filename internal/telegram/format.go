package telegram

import (
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// MaxTextUnits is the conservative Telegram text limit in UTF-16 code units.
const MaxTextUnits = 4096

const maxHeaderFieldUnits = 256

// maxPartUnits leaves room in every part of an SMS for the line AddTime may add.
const maxPartUnits = MaxTextUnits - 64

// lateAfter is how far a notice's time may be from the moment it is sent before it states
// its time; Telegram itself shows when the message was sent.
const lateAfter = 5 * time.Minute

// timeFormat shows a time with its zone, which may not be that of the reader.
const timeFormat = "2006-01-02 15:04 -07:00"

// arrow separates the other party from the SIM in a notice's first line.
const arrow = " → "

// wording holds the fixed notification text for one language.
type wording struct {
	call, mms, time, unknownNumber, subject, unreadable, size, expiry, notDownloaded, iccidEnding string
	// incomplete is about a long SMS that still misses parts, and leftover about one so old that they do not come.
	incomplete, leftover string
	// from precedes the number in notices of v0.2.0 and older, which can still be replied to.
	from string
	// Call records after the phone gateway handled a call.
	record, incoming, outgoing, number, result, answered, missed, declined, failed string
	// Buttons and the messages that carry them.
	callBack, replySMS, hangUp, inCall, keypadHint, smsPrompt, smsAsk string
	// Prompts that ask for a number: to call, or to send an SMS to.
	callPrompt, callAsk, newSMS, smsNumberAsk string
	// simAsk asks which SIM to call or send from, above a button for each, and recent does the same with numbers.
	simAsk, recent string
	// The AI that answers calls: the title of its transfer notice, the result in the call record, and the parts
	// of the conversation.
	transfer, assisted, caller, purpose, summary, callerSaid, assistantSaid string
	// The same on a call that the AI placed, and the request for one.
	placed, calleeSaid, request, fromSIM, callee, task, atMost, spoken, chinese, english, approve, decline, cancel string
}

// wordings is keyed by the configuration language; Chinese is the default.
var wordings = map[string]wording{
	"zh-CN": {call: "来电", mms: "彩信", from: "号码: ", time: "时间: ",
		unknownNumber: "未知号码", subject: "主题: ", unreadable: "（无法显示）", size: "大小: ", expiry: "有效期至: ",
		notDownloaded: "彩信的内容没有下载。下载要用这张卡的蜂窝数据，但是程序不使用蜂窝数据。如果你需要内容，请让对方用别的方式发送。", iccidEnding: "ICCID 尾号 ",
		incomplete: "这条短信不完整。它分成几部分发送，有的部分还没有到。现在看不到内容。\n\n" +
			"你不用操作。收齐后，我会把整条短信发给你。如果一天后还没有收齐，我会删除它。",
		leftover: "这是一条旧短信的一部分。其他部分不在模块里。你看不到内容。\n\n" +
			"你可能早就收到了整条短信。如果没有收到，请让对方再发一次。我会删除这一部分。",
		record: "通话记录", incoming: "来电", outgoing: "去电", number: "号码: ", result: "结果: ",
		answered: "已接通，时长 ", missed: "未接", declined: "已拒接", failed: "未能接通",
		callBack: "回拨", replySMS: "回短信", hangUp: "挂断", inCall: "通话中", keypadHint: "点按键发送按键音。",
		smsPrompt: "回短信", smsAsk: "直接回复这条消息，写下要发的短信内容。",
		callPrompt: "打电话", callAsk: "直接回复这条消息，写下要拨的号码，或分享一个联系人。",
		newSMS: "发短信", smsNumberAsk: "直接回复这条消息，写下对方号码，或分享一个联系人；之后再写短信内容。",
		simAsk: "用哪张卡？", recent: "最近联系的号码：",
		transfer: "AI 转接", assisted: "AI 接听，时长 ",
		caller: "对方: ", purpose: "事情: ", summary: "总结: ", callerSaid: "来电: ", assistantSaid: "AI: ",
		placed: "AI 拨打，时长 ", calleeSaid: "对方: ", request: "AI 请求打电话", fromSIM: "用这张卡: ", callee: "打给: ", task: "任务: ",
		atMost: "时长: 最多 %d 分钟", spoken: "语言: ", chinese: "中文", english: "英语", approve: "同意", decline: "拒绝", cancel: "取消"},
	"en": {call: "Incoming call", mms: "MMS", from: "From: ", time: "Time: ",
		unknownNumber: "Unknown number", subject: "Subject: ", unreadable: "(cannot be displayed)", size: "Size: ", expiry: "Expires: ",
		notDownloaded: "The content of the MMS was not downloaded. The download needs the cellular data of this SIM, and the program does not use cellular data. If you need the content, ask the sender to send it in another way.",
		iccidEnding:   "ICCID ending ",
		incomplete: "This SMS is not complete. It was sent in parts, and some parts are not here yet. You cannot see the text now.\n\n" +
			"You do not have to do anything. I will send you the full SMS when all parts are here. If parts are still missing after one day, I will delete it.",
		leftover: "This is one part of an old SMS. The other parts are not on the modem. You cannot see the text.\n\n" +
			"It is possible that you already received the full SMS. If you did not, ask the sender to send it again. I will delete this part.",
		record: "Call log", incoming: "incoming", outgoing: "outgoing", number: "Number: ", result: "Result: ",
		answered: "Answered, duration ", missed: "Missed", declined: "Declined", failed: "Could not connect",
		callBack: "Call back", replySMS: "Reply by SMS", hangUp: "Hang up", inCall: "On a call",
		keypadHint: "Tap a key to send its tone.", smsPrompt: "Reply by SMS", smsAsk: "Reply to this message with the SMS text.",
		callPrompt: "Call", callAsk: "Reply to this message with the number to call, or share a contact.",
		newSMS: "Send an SMS", smsNumberAsk: "Reply to this message with the recipient's number, or share a contact; the text comes next.",
		simAsk: "From which SIM?", recent: "Recent numbers:",
		transfer: "Call from the AI", assisted: "Answered by the AI, duration ",
		caller: "Caller: ", purpose: "About: ", summary: "Summary: ", callerSaid: "Caller: ", assistantSaid: "AI: ",
		placed: "Made by the AI, duration ", calleeSaid: "Other side: ", request: "The AI asks to make a call", fromSIM: "From: ", callee: "To: ", task: "Task: ",
		atMost: "Duration: at most %d minutes", spoken: "Language: ", chinese: "Chinese", english: "English", approve: "Approve", decline: "Decline", cancel: "Cancel"},
}

func wordingFor(language string) wording {
	if w, ok := wordings[language]; ok {
		return w
	}
	return wordings["zh-CN"]
}

// ICCIDEndingLabel names a SIM by its ICCID's last digits when no name or number is known.
func ICCIDEndingLabel(language, suffix string) string {
	return wordingFor(language).iccidEnding + suffix
}

// SIMLabel names a SIM in messages: its configured name, else its own number, else
// the last four digits of its ICCID.
func SIMLabel(language, name, ownNumber, iccid string) string {
	switch {
	case name != "":
		return name
	case ownNumber != "":
		return ownNumber
	}
	return ICCIDEndingLabel(language, iccid[max(0, len(iccid)-4):])
}

// Message contains display metadata and an unmodified SMS body.
type Message struct {
	Language string
	Label    string
	Sender   string
	Text     string
}

// Call contains observed incoming-call metadata for a text notification.
type Call struct {
	Language string
	Label    string
	Number   string
}

// MMS contains an MMS notification's metadata; the carrier keeps the content.
type MMS struct {
	Language string
	Label    string
	Sender   string
	Subject  string
	// SubjectUndisplayable marks a subject that arrived in a charset the program cannot decode.
	SubjectUndisplayable bool
	Size                 int64
	Expiry               string
}

// FormatMMS renders one bounded notification, preserving unknown optional metadata as absent.
func FormatMMS(mms MMS) string {
	// List under the header what the notification says about the stored content.
	w := wordingFor(mms.Language)
	subject := headerValue(mms.Subject)
	if mms.SubjectUndisplayable {
		subject = w.unreadable
	}
	var text strings.Builder
	text.WriteString(formatHeader(w, w.mms+" ", mms.Label, mms.Sender))
	text.WriteByte('\n')
	for _, field := range []struct{ name, value string }{
		{w.subject, subject},
		{w.size, formatSize(mms.Size)},
		{w.expiry, headerValue(mms.Expiry)},
	} {
		if field.value != "" {
			text.WriteString("\n" + field.name + field.value)
		}
	}

	// The content needs the SIM's cellular data, which the service never uses.
	text.WriteString("\n" + w.notDownloaded)
	return text.String()
}

func formatSize(size int64) string {
	switch {
	case size <= 0:
		return ""
	case size < 1024:
		return fmt.Sprintf("%d B", size)
	case size < 1024*1024:
		return fmt.Sprintf("%d KB", (size+512)/1024)
	default:
		return fmt.Sprintf("%.1f MB", float64(size)/(1024*1024))
	}
}

// Outcome is how a call handled by the phone gateway ended.
type Outcome uint8

// Call outcomes.
const (
	Answered Outcome = iota
	Missed
	Declined
	Failed
	// Assisted means that the AI talked and the recipient did not.
	Assisted
)

// CallRecord describes one call the phone gateway handled.
type CallRecord struct {
	Language string
	Label    string
	Number   string
	Outgoing bool
	Outcome  Outcome
	// Duration counts from the moment both sides were connected; only answered calls have one.
	Duration time.Duration
	// Problem tells why Telegram did not connect, if there is something to tell.
	Problem string
	// Summary and Conversation are what the AI reports of a call on which it talked.
	Summary      string
	Conversation []Line
}

// Line is what one side of a call with the AI said without a break.
type Line struct {
	// Assistant is set for the AI's words; the others are the other party's.
	Assistant bool
	Text      string
}

// FormatCallRecord renders the message sent after a call ends; it carries the number
// because the Telegram call itself shows only the gateway account. Only after a long
// conversation with the AI does it take several parts.
func FormatCallRecord(r CallRecord) []string {
	w := wordingFor(r.Language)
	direction, assisted := w.incoming, w.assisted
	if r.Outgoing {
		direction, assisted = w.outgoing, w.placed
	}
	number := headerValue(r.Number)
	if number == "" {
		number = w.unknownNumber
	}
	result := [...]string{w.answered + clock(r.Duration), w.missed, w.declined, w.failed, assisted + clock(r.Duration)}[r.Outcome]
	var b strings.Builder
	b.WriteString(w.record + " · " + direction)
	if label := headerValue(r.Label); label != "" {
		b.WriteString("\nSIM: " + label)
	}
	b.WriteString("\n" + w.number + number)
	b.WriteString("\n" + w.result + result)
	if r.Problem != "" {
		b.WriteString("\n" + r.Problem)
	}
	if summary := headerValue(r.Summary); summary != "" {
		b.WriteString("\n\n" + w.summary + summary)
	}
	writeConversation(&b, w, r.Conversation, r.Outgoing)
	return split(b.String())
}

// TransferNotice is a call the AI passes on to the recipient.
type TransferNotice struct {
	Call
	// Caller and Purpose are who is on the line and why, as they told the AI.
	Caller, Purpose string
	Conversation    []Line
	// Outgoing says that the AI placed the call.
	Outgoing bool
}

// FormatTransfer renders what the recipient sees when the AI passes a call on, by which they decide whether to take it.
func FormatTransfer(n TransferNotice) []string {
	w := wordingFor(n.Language)
	var b strings.Builder
	b.WriteString(formatHeader(w, w.transfer+" ", n.Label, n.Number) + "\n")
	party := w.caller
	if n.Outgoing {
		party = w.calleeSaid
	}
	if caller := headerValue(n.Caller); caller != "" {
		b.WriteString("\n" + party + caller)
	}
	b.WriteString("\n" + w.purpose + headerValue(n.Purpose))
	writeConversation(&b, w, n.Conversation, n.Outgoing)
	return split(b.String())
}

// writeConversation appends what was said, under a blank line: ParseHeader does not read beyond one, so no
// caller can talk the program into another number.
func writeConversation(b *strings.Builder, w wording, lines []Line, outgoing bool) {
	if len(lines) > 0 {
		b.WriteByte('\n')
	}
	other := w.callerSaid
	if outgoing {
		other = w.calleeSaid
	}
	for _, line := range lines {
		speaker := other
		if line.Assistant {
			speaker = w.assistantSaid
		}
		b.WriteString("\n" + speaker + strings.Join(strings.Fields(line.Text), " "))
	}
}

// clock renders a duration as m:ss, or h:mm:ss from one hour on.
func clock(d time.Duration) string {
	seconds := int(d.Round(time.Second) / time.Second)
	if seconds >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", seconds/3600, seconds/60%60, seconds%60)
	}
	return fmt.Sprintf("%d:%02d", seconds/60, seconds%60)
}

// FormatCall renders the one-line notice of an incoming call.
func FormatCall(call Call) string {
	w := wordingFor(call.Language)
	return formatHeader(w, w.call+" ", call.Label, call.Number)
}

// Format prepends one readable header and splits text at UTF-8 rune boundaries.
// Joining all returned parts reproduces the header and complete original SMS body.
// Metadata is bounded and kept on that one line.
func Format(message Message) []string {
	return split(formatHeader(wordingFor(message.Language), "", message.Label, message.Sender) + "\n\n" + message.Text)
}

// split slices text at rune boundaries into parts that fit a message; no bytes are inserted or removed.
func split(text string) []string {
	var parts []string
	start, units := 0, 0
	for offset, value := range text {
		size := 1
		if value > 0xffff {
			size = 2
		}
		if units+size > maxPartUnits {
			parts = append(parts, text[start:offset])
			start, units = offset, 0
		}
		units += size
	}
	return append(parts, text[start:])
}

// FormatIncomplete renders the notice about a long SMS whose parts have not all arrived, or with leftover, whose
// parts do not come any more.
func FormatIncomplete(message Message, leftover bool) string {
	w := wordingFor(message.Language)
	text := w.incomplete
	if leftover {
		text = w.leftover
	}
	return formatHeader(w, "", message.Label, message.Sender) + "\n\n" + text
}

// formatHeader renders a notice's first line, which ParseHeader reads back: the other party,
// said to be unknown when there is none, and the SIM. An SMS has no title.
func formatHeader(w wording, title, label, number string) string {
	// An MMS names its sender in any characters, so an arrow there must not pass for ours,
	// nor its replacement for a separator inside a number.
	number = strings.ReplaceAll(headerValue(number), "→", ">")
	if number == "" {
		number = w.unknownNumber
	}
	header := title + number
	if label = headerValue(label); label != "" {
		header += arrow + label
	}
	return header
}

// AddTime puts a notice's time under its first line when now is not close to it, as for an
// SMS that waited for the network or arrived while the box was off. A zero time is unknown and
// stays absent.
func AddTime(language, notice string, at, now time.Time) string {
	// A box without a clock battery can also run slow after a start, so either side counts.
	if at.IsZero() || now.Sub(at).Abs() < lateAfter {
		return notice
	}

	// A time taken here, as a call's is, may come from before the clock was set; how long ago it
	// was still holds, and gives the right time by the present clock.
	shown := now.Add(-now.Sub(at)).In(at.Location()).Format(timeFormat)

	// Keep the rest of the notice as it is.
	header, rest, more := strings.Cut(notice, "\n")
	header += "\n" + wordingFor(language).time + shown
	if more {
		header += "\n" + rest
	}
	return header
}

// Data of the buttons the gateway puts under its messages.
const (
	ActionCall   = "call"
	ActionSMS    = "sms"
	ActionHangup = "hangup"
	// ActionTone is followed by the key to send as a keypad tone.
	ActionTone = "tone:"
	// actionCallFrom and actionSMSFrom are followed by the ICCID of the SIM to use; ParseSIMChoice reads them.
	actionCallFrom = "call-from:"
	actionSMSFrom  = "sms-from:"
	// actionCallTo and actionSMSTo are followed by a number; ParseContact reads them.
	actionCallTo = "call-to:"
	actionSMSTo  = "sms-to:"
	// actionApprove and actionDecline are followed by the ID of a call that the AI asks for; ParseApproval reads them.
	actionApprove = "approve:"
	actionDecline = "decline:"
)

// replyable is a number that calls and SMS can go to, once spaces and dashes are removed.
var replyable = regexp.MustCompile(`^\+?[0-9]{3,20}$`)

// NoticeKeyboard is the buttons under a notice or call record that names a number:
// reply by SMS, and call back when the gateway can place calls. Other text gets none.
func NoticeKeyboard(language, text string, calls bool) Keyboard {
	number := strings.NewReplacer(" ", "", "-", "").Replace(ParseHeader(text).Number)
	if !replyable.MatchString(number) {
		return nil
	}
	w := wordingFor(language)
	row := []Button{{Text: w.replySMS, Data: ActionSMS}}
	if calls {
		row = append([]Button{{Text: w.callBack, Data: ActionCall}}, row...)
	}
	return Keyboard{row}
}

// FormatInCall renders the message that carries the keypad while a call is connected.
func FormatInCall(language, label, number string) string {
	w := wordingFor(language)
	return formatParty(w, w.inCall, label, number) + "\n\n" + w.keypadHint
}

// Keypad is the keypad tones and a hang-up button, for the message shown during a call.
func Keypad(language string) Keyboard {
	var rows Keyboard
	for _, keys := range []string{"123", "456", "789", "*0#"} {
		var row []Button
		for _, key := range keys {
			row = append(row, Button{Text: string(key), Data: ActionTone + string(key)})
		}
		rows = append(rows, row)
	}
	return append(rows, []Button{{Text: wordingFor(language).hangUp, Data: ActionHangup}})
}

// FormatSMSPrompt renders the request for the text of an SMS to number; a reply to
// it is sent there, from the SIM label names. reply titles it as an answer to a notice.
func FormatSMSPrompt(language, label, number string, reply bool) string {
	w := wordingFor(language)
	title := w.newSMS
	if reply {
		title = w.smsPrompt
	}
	return formatParty(w, title, label, number) + "\n\n" + w.smsAsk
}

// FormatNumberPrompt renders the request for a number, from the SIM label names:
// the number to call, or the number to send an SMS to. ParseHeader reads back which.
func FormatNumberPrompt(language, label string, ask Ask) string {
	w := wordingFor(language)
	question := w.callAsk
	if ask == AskSMSNumber {
		question = w.smsNumberAsk
	}
	return askTitle(w, label, ask) + "\n\n" + question
}

// askTitle renders the lines that say what a number is asked for, and for which SIM.
func askTitle(w wording, label string, ask Ask) string {
	title := w.callPrompt
	if ask == AskSMSNumber {
		title = w.newSMS
	}
	if label = headerValue(label); label != "" {
		title += "\nSIM: " + label
	}
	return title
}

// SIM is one choice of FormatSIMChoice.
type SIM struct {
	ICCID, Label string
}

// FormatSIMChoice renders the question from which SIM to call or send an SMS, as ask says, with a
// button for each. ParseHeader reads back the number, which is left out while it is not known.
func FormatSIMChoice(language string, ask Ask, number string, sims []SIM) (string, Keyboard) {
	w := wordingFor(language)
	text, action := w.callPrompt, actionCallFrom
	if ask == AskSMSNumber {
		text, action = w.newSMS, actionSMSFrom
	}
	if number = headerValue(number); number != "" {
		text += "\n" + w.number + number
	}
	var keyboard Keyboard
	for _, sim := range sims {
		keyboard = append(keyboard, []Button{{Text: sim.Label, Data: action + sim.ICCID}})
	}
	return text + "\n\n" + w.simAsk, keyboard
}

// ParseSIMChoice reads a button of FormatSIMChoice; AskNothing means it is another button.
func ParseSIMChoice(data string) (ask Ask, iccid string) {
	return parseChoice(data, actionCallFrom, actionSMSFrom)
}

// FormatContacts renders numbers to call or send an SMS to, as ask says, from the SIM label names, with a
// button for each. ParseHeader reads back the SIM and what is asked for, as from FormatNumberPrompt.
func FormatContacts(language, label string, ask Ask, numbers []string) (string, Keyboard) {
	w := wordingFor(language)
	action := actionCallTo
	if ask == AskSMSNumber {
		action = actionSMSTo
	}
	var keyboard Keyboard
	for _, number := range numbers {
		keyboard = append(keyboard, []Button{{Text: number, Data: action + number}})
	}
	return askTitle(w, label, ask) + "\n\n" + w.recent, keyboard
}

// ParseContact reads a button of FormatContacts; AskNothing means it is another button.
func ParseContact(data string) (ask Ask, number string) {
	return parseChoice(data, actionCallTo, actionSMSTo)
}

func parseChoice(data, call, sms string) (Ask, string) {
	if choice, ok := strings.CutPrefix(data, call); ok {
		return AskCallNumber, choice
	}
	if choice, ok := strings.CutPrefix(data, sms); ok {
		return AskSMSNumber, choice
	}
	return AskNothing, ""
}

// CallRequest is a call that the AI asks to make.
type CallRequest struct {
	Language string
	// Label names the SIM, Number and Callee who is called, and Task is all that the AI will know about it.
	Label, Number, Callee, Task string
	// At is when to call, zero for at once; Minutes is how long the call may take, and Spoken the language that the AI
	// begins in, if the agent chose one.
	At      time.Time
	Minutes int
	Spoken  string
}

// FormatCallRequest renders what the owner approves or declines. The facts come last, next to the buttons, where nothing
// in the task can pass for them. ParseHeader stops at the blank line under the title, so that a comment written in reply
// is not sent to the number as an SMS.
func FormatCallRequest(r CallRequest) string {
	w := wordingFor(r.Language)
	text := w.request + "\n\n" + w.task + strings.ToValidUTF8(r.Task, "�") + "\n\n" + w.callee + headerValue(r.Callee) +
		"\n" + w.number + headerValue(r.Number) + "\n" + w.fromSIM + headerValue(r.Label)
	if !r.At.IsZero() {
		text += "\n" + w.time + r.At.Format(timeFormat)
	}
	text += "\n" + fmt.Sprintf(w.atMost, r.Minutes)
	switch r.Spoken {
	case "zh-CN":
		text += "\n" + w.spoken + w.chinese
	case "en":
		text += "\n" + w.spoken + w.english
	}
	return text
}

// ApprovalButtons approve or decline the call request with an ID.
func ApprovalButtons(language, id string) Keyboard {
	w := wordingFor(language)
	return Keyboard{{{Text: w.approve, Data: actionApprove + id}, {Text: w.decline, Data: actionDecline + id}}}
}

// CancelButton declines the call request with an ID after all.
func CancelButton(language, id string) Keyboard {
	return Keyboard{{{Text: wordingFor(language).cancel, Data: actionDecline + id}}}
}

// ParseApproval reads a button of ApprovalButtons or CancelButton; an empty ID means it is another button.
func ParseApproval(data string) (id string, approved bool) {
	if id, ok := strings.CutPrefix(data, actionApprove); ok {
		return id, true
	}
	id, _ = strings.CutPrefix(data, actionDecline)
	if id == data {
		return "", false
	}
	return id, false
}

// Ask is what a prompt without a number asks for.
type Ask uint8

// What a prompt asks for.
const (
	AskNothing Ask = iota
	AskCallNumber
	AskSMSNumber
)

// formatParty renders a title with the SIM and number lines ParseHeader reads back.
func formatParty(w wording, title, label, number string) string {
	text := title
	if label = headerValue(label); label != "" {
		text += "\nSIM: " + label
	}
	return text + "\n" + w.number + headerValue(number)
}

// Header is what a notice or call record says about its SIM and the other party.
type Header struct {
	// SIM is the SIM's label as SIMLabel wrote it.
	SIM string
	// Number is the other party; empty when the notice gave none.
	Number string
	// Ask is what a prompt without a number asks for; AskNothing for anything else.
	Ask Ask
}

// ParseHeader reads the SIM and number back from a notice, call record or prompt
// this package formatted, in either language. A notice says both in its first line; in
// the others, and in notices of v0.2.0 and older, only the lines before the first blank
// line are read. So an SMS body cannot pass for a header, except where a very long SMS goes
// on in another message.
func ParseHeader(text string) Header {
	var header Header
	first := true
	for line := range strings.Lines(text) {
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		if first {
			first = false
			if party, label, ok := strings.Cut(line, arrow); ok {
				return Header{SIM: label, Number: partyNumber(party)}
			}
			header.Ask = asks(line)
			continue
		}
		if value, ok := strings.CutPrefix(line, "SIM: "); ok && header.SIM == "" {
			header.SIM = value
			continue
		}
		for _, w := range wordings {
			value, ok := strings.CutPrefix(line, w.from)
			if !ok {
				value, ok = strings.CutPrefix(line, w.number)
			}
			if ok && header.Number == "" {
				header.Number = knownNumber(value)
			}
		}
	}
	if header.Number != "" {
		header.Ask = AskNothing // A prompt that names its number asks for the text.
	}
	return header
}

// partyNumber is the number before the arrow in a notice's first line, without the title;
// empty when the notice says that it is unknown.
func partyNumber(party string) string {
	for _, w := range wordings {
		for _, title := range [...]string{w.call, w.mms, w.transfer} {
			if number, ok := strings.CutPrefix(party, title+" "); ok {
				return knownNumber(number)
			}
		}
	}
	return knownNumber(party)
}

// asks tells a number prompt by its title line.
func asks(title string) Ask {
	for _, w := range wordings {
		switch title {
		case w.callPrompt:
			return AskCallNumber
		case w.newSMS:
			return AskSMSNumber
		}
	}
	return AskNothing
}

// knownNumber is value, or empty when it only says that the number is unknown.
func knownNumber(value string) string {
	for _, w := range wordings {
		if value == w.unknownNumber {
			return ""
		}
	}
	return value
}

func headerValue(value string) string {
	// Keep metadata from injecting lines while accepting arbitrary Unicode names.
	value = strings.Map(func(value rune) rune {
		if unicode.IsControl(value) || unicode.IsSpace(value) {
			return ' '
		}
		return value
	}, strings.ToValidUTF8(value, "�"))
	value = strings.TrimSpace(value)

	// Leave one unit for a visible truncation marker without splitting an emoji.
	units := 0
	for offset, character := range value {
		size := 1
		if character > 0xffff {
			size = 2
		}
		if units+size > maxHeaderFieldUnits-1 {
			return value[:offset] + "…"
		}
		units += size
	}
	return value
}

func textUnits(value string) int {
	units := utf8.RuneCountInString(value)
	for _, character := range value {
		if character > 0xffff {
			units++
		}
	}
	return units
}
