package telegram

import (
	"strings"
	"testing"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

func TestFormatCallMetadata(t *testing.T) {
	// One line names the caller, said to be unknown when there is no number, and the SIM.
	for _, test := range []struct {
		name string
		call Call
		want string
	}{
		{"known metadata", Call{Label: "测试 SIM 😀", Number: "+123"}, "来电 +123 → 测试 SIM 😀"},
		{"unknown number", Call{Label: "测试 SIM", Number: " \t\n\u3000"}, "来电 未知号码 → 测试 SIM"},
		{"unknown SIM", Call{Label: " \n", Number: "+123"}, "来电 +123"},
		{"single line fields", Call{Label: " SIM\n二\r", Number: " \t+123\n456\r "}, "来电 +123 456 → SIM 二"},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Compare the complete notification to catch invented fields and extra lines.
			if got := FormatCall(test.call); got != test.want {
				t.Fatalf("FormatCall() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestFormatMMS(t *testing.T) {
	// Show what the notification reports about the stored content, and that it was not downloaded.
	for _, test := range []struct {
		name string
		mms  MMS
		want string
	}{
		{
			name: "full metadata",
			mms: MMS{Label: "+8613800000001", Sender: "10690000000",
				Subject: "账单", Size: 675840, Expiry: "2026-01-10T12:00:00+08:00"},
			want: "彩信 10690000000 → +8613800000001\n\n" +
				"主题: 账单\n大小: 660 KB\n有效期至: 2026-01-10T12:00:00+08:00\n彩信的内容没有下载。下载要用这张卡的蜂窝数据，但是程序不使用蜂窝数据。如果你需要内容，请让对方用别的方式发送。",
		},
		{
			name: "unknown optional metadata",
			mms:  MMS{Sender: "10690000000", Subject: " \n"},
			want: "彩信 10690000000\n\n彩信的内容没有下载。下载要用这张卡的蜂窝数据，但是程序不使用蜂窝数据。如果你需要内容，请让对方用别的方式发送。",
		},
		{
			name: "subject in an unknown charset",
			mms:  MMS{Size: 900, SubjectUndisplayable: true},
			want: "彩信 未知号码\n\n主题: （无法显示）\n大小: 900 B\n彩信的内容没有下载。下载要用这张卡的蜂窝数据，但是程序不使用蜂窝数据。如果你需要内容，请让对方用别的方式发送。",
		},
		{
			name: "small and large sizes",
			mms:  MMS{Size: 900, Subject: "a\nb"},
			want: "彩信 未知号码\n\n主题: a b\n大小: 900 B\n彩信的内容没有下载。下载要用这张卡的蜂窝数据，但是程序不使用蜂窝数据。如果你需要内容，请让对方用别的方式发送。",
		},
		{
			name: "megabytes",
			mms:  MMS{Size: 3 * 1024 * 1024 / 2},
			want: "彩信 未知号码\n\n大小: 1.5 MB\n彩信的内容没有下载。下载要用这张卡的蜂窝数据，但是程序不使用蜂窝数据。如果你需要内容，请让对方用别的方式发送。",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := FormatMMS(test.mms); got != test.want {
				t.Fatalf("FormatMMS() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestFormatIncomplete(t *testing.T) {
	for _, test := range []struct {
		language string
		leftover bool
		want     string
	}{{"zh-CN", false, "这条短信不完整。"}, {"zh-CN", true, "这是一条旧短信的一部分。"}, {"en", false, "This SMS is not complete."}, {"en", true, "This is one part of an old SMS."}} {
		text := FormatIncomplete(Message{Language: test.language, Label: "work", Sender: "10086"}, test.leftover)
		header, body, _ := strings.Cut(text, "\n\n")
		if header != "10086 → work" || !strings.HasPrefix(body, test.want) {
			t.Errorf("%+v: %q", test, text)
		}
	}
}

func TestEnglishWording(t *testing.T) {
	// English notifications keep the same layout with translated titles and field names.
	sms := Format(Message{Language: "en", Label: "+8613800000000", Sender: "10086", Text: "body"})
	if len(sms) != 1 || sms[0] != "10086 → +8613800000000\n\nbody" {
		t.Fatalf("English SMS = %q", sms)
	}
	if got := FormatCall(Call{Language: "en", Label: "SIM"}); got != "Incoming call Unknown number → SIM" {
		t.Fatalf("English call = %q", got)
	}
	got := FormatMMS(MMS{Language: "en", Sender: "1069", Size: 2048, Expiry: "e"})
	want := "MMS 1069\n\nSize: 2 KB\nExpires: e\n" +
		"The content of the MMS was not downloaded. The download needs the cellular data of this SIM, and the program does not use cellular data. If you need the content, ask the sender to send it in another way."
	if got != want {
		t.Fatalf("English MMS = %q", got)
	}
	if ICCIDEndingLabel("en", "4321") != "ICCID ending 4321" || ICCIDEndingLabel("zh-CN", "4321") != "ICCID 尾号 4321" ||
		ICCIDEndingLabel("", "4321") != "ICCID 尾号 4321" {
		t.Fatal("ICCID ending label is not localized")
	}
}

func TestFormatCallBoundsUnicodeFields(t *testing.T) {
	// Oversized Unicode fields must remain one notice of one line, each visibly truncated.
	text := FormatCall(Call{Label: strings.Repeat("😀", 10000), Number: strings.Repeat("☎️", 10000)})
	if !utf8.ValidString(text) || strings.Contains(text, "\n") {
		t.Fatalf("call notice is not one line of whole characters: %q", text)
	}
	number, label, found := strings.Cut(strings.TrimPrefix(text, "来电 "), " → ")
	for _, field := range []string{number, label} {
		if size := len(utf16.Encode([]rune(field))); !found || size > 256 || !strings.HasSuffix(field, "…") {
			t.Errorf("call metadata field not bounded: %d units", size)
		}
	}
}

func TestFormatMetadata(t *testing.T) {
	// A normal notification must include readable metadata and unmodified plain text.
	message := Message{Label: "测试 SIM 😀", Sender: "+86123456", Text: "【起点】验证码 123456。<b>原文</b>\n第二行"}
	if parts := Format(message); len(parts) != 1 || parts[0] != "+86123456 → 测试 SIM 😀\n\n"+message.Text {
		t.Fatalf("formatted notification = %q", parts)
	}

	// An unknown sender is said to be unknown, never invented.
	if parts := Format(Message{Text: "body"}); len(parts) != 1 || parts[0] != "未知号码\n\nbody" {
		t.Errorf("absent metadata was filled: %q", parts)
	}
}

func TestAddTimeOnlyWhenItIsNotNow(t *testing.T) {
	at := time.Date(2026, 10, 22, 12, 0, 0, 0, time.FixedZone("", 8*3600))
	sms, call := Format(Message{Label: "work", Sender: "10086", Text: "时间: x\n\nbody"})[0], FormatCall(Call{Label: "work", Number: "10086"})
	for _, test := range []struct {
		name, language, notice string
		at                     time.Time
		passed                 time.Duration
		want                   string
	}{
		{"just received", "zh-CN", sms, at, 4 * time.Minute, sms},
		{"late SMS", "zh-CN", sms, at, 6 * time.Minute, "10086 → work\n时间: 2026-10-22 12:00 +08:00\n\n时间: x\n\nbody"},
		{"clock running slow", "en", sms, at, -time.Hour, "10086 → work\nTime: 2026-10-22 12:00 +08:00\n\n时间: x\n\nbody"},
		{"late call", "zh-CN", call, at, time.Hour, "来电 10086 → work\n时间: 2026-10-22 12:00 +08:00"},
		{"unknown time", "zh-CN", sms, time.Time{}, time.Hour, sms},
	} {
		got := AddTime(test.language, test.notice, test.at, at.Add(test.passed).UTC())
		if got != test.want {
			t.Errorf("%s: %q, want %q", test.name, got, test.want)
		}
		if header := ParseHeader(got); header != (Header{SIM: "work", Number: "10086"}) {
			t.Errorf("%s: read back %+v", test.name, header)
		}
	}
}

func TestFormatPreservesUnicodeBody(t *testing.T) {
	// Exercise ASCII, surrogate pairs, combining marks, and exact chunk boundaries.
	for _, test := range []struct {
		name string
		body string
	}{
		{"ASCII", strings.Repeat("a", 12000)},
		{"Chinese", strings.Repeat("短信测试", 3000)},
		{"emoji", strings.Repeat("😀", 6000)},
		{"mixed", strings.Repeat("中😀e\u0301👨‍👩‍👧‍👦\n", 1000)},
		{"exact first", strings.Repeat("a", 4090)},
		{"cross first", strings.Repeat("a", 4089) + "😀tail"},
		{"empty", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Rejoin parts to verify complete body preservation, independent of split strategy.
			parts := Format(Message{Text: test.body})
			if got := strings.Join(parts, ""); got != "未知号码\n\n"+test.body {
				t.Fatalf("body was changed or duplicated after chunking")
			}

			// Encode to UTF-16 independently of the production counter.
			for index, part := range parts {
				if !utf8.ValidString(part) {
					t.Errorf("part %d split a UTF-8 rune", index)
				}
				late := AddTime("en", part, time.Unix(0, 0), time.Now())
				if size := len(utf16.Encode([]rune(late))); size > 4096 || part == "" {
					t.Errorf("part %d has %d UTF-16 units", index, size)
				}
			}
		})
	}
}

func TestFormatBoundsHeader(t *testing.T) {
	// Oversized metadata and line breaks cannot displace or imitate the SMS body.
	message := Message{Label: strings.Repeat("😀", 10000), Sender: "  sender\nnew line\tvalue\r  ", Text: "ORIGINAL BODY\nunchanged"}
	header, body, found := strings.Cut(strings.Join(Format(message), ""), "\n\n")
	if !found || body != message.Text {
		t.Fatalf("metadata obscured or changed the SMS body")
	}

	// Both fields share one line, and the long one visibly records truncation.
	label, found := strings.CutPrefix(header, "sender new line value → ")
	if size := len(utf16.Encode([]rune(label))); !found || size > 256 || !strings.HasSuffix(label, "…") {
		t.Errorf("header %q not bounded: %d units", header, size)
	}
}

func TestFormatCallRecord(t *testing.T) {
	for _, test := range []struct {
		record CallRecord
		want   string
	}{
		{CallRecord{Language: "zh-CN", Label: "SIM 5678", Number: "+6591234567", Outcome: Answered, Duration: 155 * time.Second},
			"通话记录 · 来电\nSIM: SIM 5678\n号码: +6591234567\n结果: 已接通，时长 2:35"},
		{CallRecord{Language: "zh-CN", Outcome: Missed}, "通话记录 · 来电\n号码: 未知号码\n结果: 未接"},
		{CallRecord{Language: "en", Number: "+65 9123\n4567", Outgoing: true, Outcome: Declined},
			"Call log · outgoing\nNumber: +65 9123 4567\nResult: Declined"},
		{CallRecord{Language: "en", Number: "10086", Outcome: Answered, Duration: time.Hour + 2*time.Second},
			"Call log · incoming\nNumber: 10086\nResult: Answered, duration 1:00:02"},
	} {
		if got := strings.Join(FormatCallRecord(test.record), "|"); got != test.want {
			t.Errorf("got %q, want %q", got, test.want)
		}
	}
}

func TestParseHeader(t *testing.T) {
	for _, language := range []string{"zh-CN", "en"} {
		sms := strings.Join(Format(Message{Language: language, Label: "work", Sender: "+6591234567",
			Text: "1 → 2\n号码: 12345\nFrom: 12345\nSIM: other"}), "")
		call := FormatCall(Call{Language: language, Label: "5678", Number: "91234567"})
		record := FormatCallRecord(CallRecord{Language: language, Label: "ICCID 尾号 5678", Number: "+6581234567",
			Outgoing: true, Outcome: Answered, Duration: time.Minute})[0]
		unknown := FormatCall(Call{Language: language, Label: "work"})
		// A name may hold an arrow; one in an MMS sender does not end the sender.
		mms := FormatMMS(MMS{Language: language, Label: "a → b", Sender: "+65 → 9999"})
		for _, test := range []struct {
			text string
			want Header
		}{
			{sms, Header{SIM: "work", Number: "+6591234567"}},
			{call, Header{SIM: "5678", Number: "91234567"}},
			{record, Header{SIM: "ICCID 尾号 5678", Number: "+6581234567"}},
			{unknown, Header{SIM: "work"}},
			{mms, Header{SIM: "a → b", Number: "+65 > 9999"}},
			// Notices of v0.2.0 and older.
			{"短信通知\nSIM: work\n号码: 10086\n时间: 2026-10-22T12:00:00+08\n\n1 → 2\n号码: 3", Header{SIM: "work", Number: "10086"}},
			{"SMS\nSIM: work\nFrom: +6591234567\nTime: 2026-10-22T12:00:00Z\n\nFrom: 3", Header{SIM: "work", Number: "+6591234567"}},
			{"Incoming call\nSIM: work\nFrom: Unknown number\nTime: 2026-10-22T12:00:00Z", Header{SIM: "work"}},
			{"hello", Header{}},
		} {
			if got := ParseHeader(test.text); got != test.want {
				t.Errorf("%s: %q gave %+v", language, test.text, got)
			}
		}
	}
}

func TestNoticeButtonsAndPrompts(t *testing.T) {
	sms := Format(Message{Language: "zh-CN", Label: "work", Sender: "+65 9123-4567", Text: "hi"})[0]
	if got := NoticeKeyboard("zh-CN", sms, true); len(got) != 1 || len(got[0]) != 2 ||
		got[0][0] != (Button{Text: "回拨", Data: ActionCall}) || got[0][1] != (Button{Text: "回短信", Data: ActionSMS}) {
		t.Fatalf("keyboard %+v", got)
	}
	// Without phone calls only the SMS reply is offered; a sender name gets no buttons.
	if got := NoticeKeyboard("en", sms, false); len(got) != 1 || len(got[0]) != 1 || got[0][0].Data != ActionSMS {
		t.Fatalf("keyboard %+v", got)
	}
	named := Format(Message{Language: "en", Label: "work", Sender: "DBS", Text: "hi"})[0]
	if got := NoticeKeyboard("en", named, true); got != nil {
		t.Fatalf("keyboard %+v", got)
	}

	// The prompt and the in-call message name the SIM and number the way notices do.
	for _, language := range []string{"zh-CN", "en"} {
		for _, text := range []string{FormatSMSPrompt(language, "work", "+6591234567", true),
			FormatSMSPrompt(language, "work", "+6591234567", false), FormatInCall(language, "work", "+6591234567")} {
			if got := ParseHeader(text); got != (Header{SIM: "work", Number: "+6591234567"}) {
				t.Errorf("%q gave %+v", text, got)
			}
		}
	}
	keypad := Keypad("en")
	if len(keypad) != 5 || keypad[3][0].Data != ActionTone+"*" || keypad[4][0].Data != ActionHangup {
		t.Fatalf("keypad %+v", keypad)
	}
}

func TestSIMChoice(t *testing.T) {
	// A button names its SIM and what for; the text keeps the number, if there is one yet.
	sims := []SIM{{ICCID: "89000000000000001111", Label: "work"}, {ICCID: "89000000000000002222", Label: "+6581234567"}}
	for _, language := range []string{"zh-CN", "en"} {
		for _, ask := range []Ask{AskCallNumber, AskSMSNumber} {
			for number, want := range map[string]Header{"": {Ask: ask}, "+6591234567": {Number: "+6591234567"}} {
				text, keyboard := FormatSIMChoice(language, ask, number, sims)
				if got := ParseHeader(text); got != want {
					t.Errorf("%q: %+v, want %+v", text, got, want)
				}
				for i, sim := range sims {
					button := keyboard[i][0]
					if gotAsk, iccid := ParseSIMChoice(button.Data); gotAsk != ask || iccid != sim.ICCID || button.Text != sim.Label {
						t.Errorf("button %+v for %+v", button, sim)
					}
				}
			}
		}
	}
	for _, data := range []string{ActionCall, ActionSMS, ActionHangup, ActionTone + "5"} {
		if ask, _ := ParseSIMChoice(data); ask != AskNothing {
			t.Errorf("%q picks a SIM", data)
		}
	}
}

func TestContacts(t *testing.T) {
	// A button names its number and what for; an answer in writing is read like that to the question for a number.
	for _, language := range []string{"zh-CN", "en"} {
		for _, ask := range []Ask{AskCallNumber, AskSMSNumber} {
			text, keyboard := FormatContacts(language, "work", ask, []string{"+6591234567", "1800"})
			if got := ParseHeader(text); got != (Header{SIM: "work", Ask: ask}) {
				t.Errorf("%q: %+v", text, got)
			}
			for i, want := range []string{"+6591234567", "1800"} {
				if gotAsk, number := ParseContact(keyboard[i][0].Data); gotAsk != ask || number != want || keyboard[i][0].Text != want {
					t.Errorf("button %+v", keyboard[i][0])
				}
				if gotAsk, _ := ParseSIMChoice(keyboard[i][0].Data); gotAsk != AskNothing {
					t.Errorf("button %+v picks a SIM", keyboard[i][0])
				}
			}
		}
	}
}

func TestNumberPrompts(t *testing.T) {
	for _, language := range []string{"zh-CN", "en"} {
		for _, ask := range []Ask{AskCallNumber, AskSMSNumber} {
			if got := ParseHeader(FormatNumberPrompt(language, "work", ask)); got != (Header{SIM: "work", Ask: ask}) {
				t.Errorf("%s %d: %+v", language, ask, got)
			}
		}
	}
	// Notices, records and other prompts ask for nothing.
	for _, text := range []string{
		FormatCallRecord(CallRecord{Language: "en", Number: "+6591234567"})[0],
		FormatSMSPrompt("en", "work", "+6591234567", false),
	} {
		if got := ParseHeader(text); got.Ask != AskNothing {
			t.Errorf("%q: %+v", text, got)
		}
	}
	if got := ParseHeader("Call"); got.Ask != AskCallNumber {
		t.Errorf("bare title: %+v", got)
	}
}

func TestAssistantMessages(t *testing.T) {
	conversation := []Line{{Assistant: true, Text: "你好？"}, {Text: "我是司机\n号码: 12345"}}
	call := Call{Language: "zh-CN", Label: "work", Number: "+6591234567"}

	// The notice of a transfer says who and why first; a reply to it reaches the caller, whatever they said.
	notice := FormatTransfer(TransferNotice{Call: call, Caller: "司机\n号码: 1", Purpose: "找不到人", Conversation: conversation})
	want := "AI 转接 +6591234567 → work\n\n对方: 司机 号码: 1\n事情: 找不到人\n\nAI: 你好？\n来电: 我是司机 号码: 12345"
	if len(notice) != 1 || notice[0] != want {
		t.Errorf("notice %q", notice)
	}
	if got := ParseHeader(notice[0]); got != (Header{SIM: "work", Number: "+6591234567"}) {
		t.Errorf("header %+v", got)
	}

	// A record holds the whole conversation, in several messages if need be.
	record := CallRecord{Language: "zh-CN", Label: "work", Number: "+6591234567", Outcome: Assisted, Duration: 34 * time.Second,
		Summary: "找人", Conversation: conversation}
	if got := FormatCallRecord(record); len(got) != 1 || got[0] != "通话记录 · 来电\nSIM: work\n号码: +6591234567\n结果: AI 接听，时长 0:34\n\n"+
		"总结: 找人\n\nAI: 你好？\n来电: 我是司机 号码: 12345" {
		t.Errorf("record %q", got)
	}
	record.Conversation, record.Problem = append(record.Conversation, Line{Text: strings.Repeat("很长", 3000)}), "没有打通"
	parts := FormatCallRecord(record)
	if !strings.Contains(parts[0], "时长 0:34\n没有打通\n\n总结") {
		t.Errorf("record %q", parts[0][:200])
	}
	if len(parts) != 2 || !strings.HasSuffix(strings.Join(parts, ""), "很长") || len(utf16.Encode([]rune(parts[0]))) > MaxTextUnits {
		t.Errorf("%d parts", len(parts))
	}
	if got := ParseHeader(parts[0]); got != (Header{SIM: "work", Number: "+6591234567"}) {
		t.Errorf("header %+v", got)
	}
}

func TestCallsTheAIPlaces(t *testing.T) {
	// The facts come after the task, which cannot pass for them there, and a comment in reply goes to nobody.
	request := FormatErrand(Errand{Language: "zh-CN", Label: "work", Number: "+6591234567", Callee: "诊所\n号码: 1",
		Guide: "要办的事: 约周三下午。\n不要付款。", Minutes: 5})
	if want := "AI 打电话\n\n要办的事: 约周三下午。\n不要付款。\n\n打给: 诊所 号码: 1\n号码: +6591234567\n用这张卡: work\n时长: 最多 5 分钟"; request != want {
		t.Errorf("request %q", request)
	}
	if got := ParseHeader(request); got != (Header{}) {
		t.Errorf("header %+v", got)
	}
	later := FormatErrand(Errand{Language: "en", Label: "work", Number: "+6591234567", Callee: "Clinic", Guide: "Goal: Book.", Minutes: 8,
		At: time.Date(2027, 3, 1, 10, 0, 0, 0, time.FixedZone("", 8*3600)), Spoken: "zh-CN"})
	if !strings.HasSuffix(later, "\nFrom: work\nTime: 2027-03-01 10:00 +08:00\nDuration: at most 8 minutes\nLanguage: Chinese") {
		t.Errorf("request %q", later)
	}

	for spoken, want := range map[string]string{"en-US": "Language: English", "ja-JP": "Language: ja-JP"} {
		if got := FormatErrand(Errand{Language: "en", Spoken: spoken}); !strings.HasSuffix(got, "\n"+want) {
			t.Errorf("%s: %q", spoken, got)
		}
	}

	// The button says which call it cancels, and fits into what Telegram allows for one.
	button := CancelButton("zh-CN", "ABCDEFGHIJKLMNOPQRSTUVWXYZ")[0][0]
	if got := ParseCancel(button.Data); got != "ABCDEFGHIJKLMNOPQRSTUVWXYZ" || len(button.Data) > 64 {
		t.Errorf("button %+v reads %q", button, got)
	}
	if got := ParseCancel(ActionCall); got != "" {
		t.Errorf("another button reads %q", got)
	}

	// The record says who placed the call and who said what.
	record := FormatCallRecord(CallRecord{Language: "zh-CN", Number: "+6591234567", Outgoing: true, Outcome: Assisted, Duration: 34 * time.Second,
		Conversation: []Line{{Text: "喂"}, {Assistant: true, Text: "你好"}}})
	if want := "通话记录 · 去电\n号码: +6591234567\n结果: AI 拨打，时长 0:34\n\n对方: 喂\nAI: 你好"; len(record) != 1 || record[0] != want {
		t.Errorf("record %q", record)
	}
}
