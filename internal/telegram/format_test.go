package telegram

import (
	"strings"
	"testing"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

func TestFormatCallMetadata(t *testing.T) {
	// Display only observed metadata, with an explicit fallback for an absent caller number.
	for _, test := range []struct {
		name string
		call Call
		want string
	}{
		{
			name: "known metadata",
			call: Call{Label: "测试 SIM 😀", Number: "+123", ObservedAt: "2026-10-22T12:00:00+08:00"},
			want: "来电通知\nSIM: 测试 SIM 😀\n号码: +123\n时间: 2026-10-22T12:00:00+08:00",
		},
		{
			name: "unknown number",
			call: Call{Label: "测试 SIM", ObservedAt: "2026-10-22T12:00:00+08:00"},
			want: "来电通知\nSIM: 测试 SIM\n号码: 未知号码\n时间: 2026-10-22T12:00:00+08:00",
		},
		{
			name: "whitespace number",
			call: Call{Number: " \t\n\u3000"},
			want: "来电通知\n号码: 未知号码",
		},
		{
			name: "unknown time",
			call: Call{Label: "测试 SIM", Number: "+123"},
			want: "来电通知\nSIM: 测试 SIM\n号码: +123",
		},
		{
			name: "unknown optional metadata",
			call: Call{Label: " \n", Number: "+123", ObservedAt: "\t\u3000"},
			want: "来电通知\n号码: +123",
		},
		{
			name: "single line fields",
			call: Call{Label: " SIM\n二\r", Number: " \t+123\n456\r ", ObservedAt: "time\u2028next\tline"},
			want: "来电通知\nSIM: SIM 二\n号码: +123 456\n时间: time next line",
		},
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
			mms: MMS{Label: "+8613800000001", Sender: "10690000000", Timestamp: "2026-01-07T12:00:00+08",
				Subject: "账单", Size: 675840, Expiry: "2026-01-10T12:00:00+08:00"},
			want: "彩信通知\nSIM: +8613800000001\n号码: 10690000000\n时间: 2026-01-07T12:00:00+08\n\n" +
				"主题: 账单\n大小: 660 KB\n有效期至: 2026-01-10T12:00:00+08:00\n内容未下载：彩信内容需要通过这张卡的蜂窝数据获取。",
		},
		{
			name: "unknown optional metadata",
			mms:  MMS{Sender: "10690000000", Subject: " \n"},
			want: "彩信通知\n号码: 10690000000\n\n内容未下载：彩信内容需要通过这张卡的蜂窝数据获取。",
		},
		{
			name: "subject in an unknown charset",
			mms:  MMS{Size: 900, SubjectUndisplayable: true},
			want: "彩信通知\n\n主题: （无法显示）\n大小: 900 B\n内容未下载：彩信内容需要通过这张卡的蜂窝数据获取。",
		},
		{
			name: "small and large sizes",
			mms:  MMS{Size: 900, Subject: "a\nb"},
			want: "彩信通知\n\n主题: a b\n大小: 900 B\n内容未下载：彩信内容需要通过这张卡的蜂窝数据获取。",
		},
		{
			name: "megabytes",
			mms:  MMS{Size: 3 * 1024 * 1024 / 2},
			want: "彩信通知\n\n大小: 1.5 MB\n内容未下载：彩信内容需要通过这张卡的蜂窝数据获取。",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := FormatMMS(test.mms); got != test.want {
				t.Fatalf("FormatMMS() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestEnglishWording(t *testing.T) {
	// English notifications keep the same layout with translated titles and field names.
	sms := Format(Message{Language: "en", Label: "+8613800000000", Sender: "10086", Timestamp: "t", Text: "body"})
	if len(sms) != 1 || sms[0] != "SMS\nSIM: +8613800000000\nFrom: 10086\nTime: t\n\nbody" {
		t.Fatalf("English SMS = %q", sms)
	}
	if got := FormatCall(Call{Language: "en", Label: "SIM"}); got != "Incoming call\nSIM: SIM\nFrom: Unknown number" {
		t.Fatalf("English call = %q", got)
	}
	got := FormatMMS(MMS{Language: "en", Sender: "1069", Size: 2048, Expiry: "e"})
	want := "MMS\nFrom: 1069\n\nSize: 2 KB\nExpires: e\n" +
		"Content not downloaded: MMS content can only be fetched over this SIM's cellular data."
	if got != want {
		t.Fatalf("English MMS = %q", got)
	}
	if ICCIDEndingLabel("en", "4321") != "ICCID ending 4321" || ICCIDEndingLabel("zh-CN", "4321") != "ICCID 尾号 4321" ||
		ICCIDEndingLabel("", "4321") != "ICCID 尾号 4321" {
		t.Fatal("ICCID ending label is not localized")
	}
}

func TestFormatCallBoundsUnicodeFields(t *testing.T) {
	// Oversized Unicode fields must remain one notification with three metadata lines.
	text := FormatCall(Call{
		Label:      strings.Repeat("😀", 10000),
		Number:     strings.Repeat("☎️", 10000),
		ObservedAt: strings.Repeat("日😀", 10000),
	})
	if !utf8.ValidString(text) {
		t.Fatal("call notification split a UTF-8 rune")
	}
	if size := len(utf16.Encode([]rune(text))); size > 4096 {
		t.Fatalf("call notification has %d UTF-16 units", size)
	}
	lines := strings.Split(text, "\n")
	if len(lines) != 4 || lines[0] != "来电通知" {
		t.Fatalf("call notification line boundaries changed: %q", lines)
	}

	// Independently count each field's UTF-16 units and require visible truncation.
	for index, prefix := range []string{"SIM: ", "号码: ", "时间: "} {
		field, found := strings.CutPrefix(lines[index+1], prefix)
		if !found {
			t.Fatalf("call metadata line %d lacks its label", index+1)
		}
		if size := len(utf16.Encode([]rune(field))); size > 256 || !strings.HasSuffix(field, "…") {
			t.Errorf("call metadata field %d not bounded: %d units", index+1, size)
		}
	}
}

func TestFormatMetadata(t *testing.T) {
	// A normal notification must include readable metadata and unmodified plain text.
	message := Message{
		Label:     "测试 SIM 😀",
		Sender:    "+86123456",
		Timestamp: "2026-10-22T12:34:56+08:00",
		Text:      "【起点】验证码 123456。<b>原文</b>\n第二行",
	}
	parts := Format(message)
	want := "短信通知\nSIM: 测试 SIM 😀\n号码: +86123456\n时间: 2026-10-22T12:34:56+08:00\n\n" + message.Text
	if len(parts) != 1 || parts[0] != want {
		t.Fatalf("formatted notification = %q, want %q", parts, want)
	}

	// Unknown metadata remains absent so the sender or date is never invented.
	parts = Format(Message{Text: "body"})
	if len(parts) != 1 || parts[0] != "短信通知\n\nbody" {
		t.Errorf("absent metadata was filled: %q", parts)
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
			if got := strings.Join(parts, ""); got != "短信通知\n\n"+test.body {
				t.Fatalf("body was changed or duplicated after chunking")
			}

			// Encode to UTF-16 independently of the production counter.
			for index, part := range parts {
				if !utf8.ValidString(part) {
					t.Errorf("part %d split a UTF-8 rune", index)
				}
				if size := len(utf16.Encode([]rune(part))); size > 4096 || size == 0 {
					t.Errorf("part %d has %d UTF-16 units", index, size)
				}
			}
		})
	}
}

func TestFormatBoundsHeader(t *testing.T) {
	// Oversized metadata and line breaks cannot displace or imitate the SMS body.
	message := Message{
		Label:     strings.Repeat("😀", 10000),
		Sender:    "  sender\nnew line\tvalue\r  ",
		Timestamp: strings.Repeat("日", 10000),
		Text:      "ORIGINAL BODY\nunchanged",
	}
	parts := Format(message)
	joined := strings.Join(parts, "")
	separator := strings.Index(joined, "\n\n")
	if separator < 0 || joined[separator+2:] != message.Text {
		t.Fatalf("metadata obscured or changed the SMS body")
	}

	// Each field stays on one bounded line and visibly records truncation.
	lines := strings.Split(joined[:separator], "\n")
	if len(lines) != 4 || lines[2] != "号码: sender new line value" {
		t.Fatalf("metadata line boundaries changed: %q", lines)
	}
	for _, line := range []string{strings.TrimPrefix(lines[1], "SIM: "), strings.TrimPrefix(lines[3], "时间: ")} {
		if size := len(utf16.Encode([]rune(line))); size > 256 || !strings.HasSuffix(line, "…") {
			t.Errorf("header field not bounded: %d units", size)
		}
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
		if got := FormatCallRecord(test.record); got != test.want {
			t.Errorf("got %q, want %q", got, test.want)
		}
	}
}

func TestParseHeader(t *testing.T) {
	for _, language := range []string{"zh-CN", "en"} {
		sms := strings.Join(Format(Message{Language: language, Label: "work", Sender: "+6591234567",
			Timestamp: "2026-12-12 10:00", Text: "号码: 12345\nFrom: 12345\nSIM: other"}), "")
		call := FormatCall(Call{Language: language, Label: "5678", Number: "91234567", ObservedAt: "10:00"})
		record := FormatCallRecord(CallRecord{Language: language, Label: "ICCID 尾号 5678", Number: "+6581234567",
			Outgoing: true, Outcome: Answered, Duration: time.Minute})
		unknown := FormatCall(Call{Language: language, Label: "work"})
		for _, test := range []struct {
			text string
			want Header
		}{
			{sms, Header{SIM: "work", Number: "+6591234567"}},
			{call, Header{SIM: "5678", Number: "91234567"}},
			{record, Header{SIM: "ICCID 尾号 5678", Number: "+6581234567"}},
			{unknown, Header{SIM: "work"}},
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
		FormatCallRecord(CallRecord{Language: "en", Number: "+6591234567"}),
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
