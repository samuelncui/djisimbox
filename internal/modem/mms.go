package modem

import (
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/korean"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
	"golang.org/x/text/encoding/unicode"
)

// MMSNotice is the metadata an MMS notification carries. The content itself stays on the carrier's
// server and can only be retrieved over the SIM's cellular data, which this service never uses.
type MMSNotice struct {
	Subject string
	// SubjectUndisplayable marks a subject that was sent in a charset this program cannot decode.
	SubjectUndisplayable bool
	Size                 int64
	// Expiry is RFC 3339; empty when absent or not computable.
	Expiry string
}

const (
	wspPush            = 0x06
	wspMMSContentType  = 0x3e
	mmsContentType     = "application/vnd.wap.mms-message"
	mmsMessageType     = 0x8c
	mmsNotificationInd = 0x82
	mmsFrom            = 0x89
	mmsSubject         = 0x96
	mmsSize            = 0x8e
	mmsExpiry          = 0x88
	mmsAddressPresent  = 0x80
	mmsAbsoluteTime    = 0x80
	mmsRelativeTime    = 0x81
	mmsQuote           = 0x7f
)

// Character sets by their IANA MIBenum numbers.
const (
	charsetASCII   = 3
	charsetLatin1  = 4
	charsetSJIS    = 17
	charsetEUCKR   = 38
	charsetUTF8    = 106
	charsetGBK     = 113
	charsetGB18030 = 114
	charsetUCS2    = 1000
	charsetUTF16BE = 1013
	charsetUTF16LE = 1014
	charsetUTF16   = 1015
	charsetGB2312  = 2025
	charsetBig5    = 2026
)

// mmsCharsets decodes the header text of a notification. ASCII and UTF-8 pass through and are validated.
// GB2312 is sent in its EUC form, which GBK covers. UCS-2 and UTF-16 are big-endian unless a byte order
// mark says otherwise.
var mmsCharsets = map[int64]encoding.Encoding{
	charsetASCII:   encoding.Nop,
	charsetUTF8:    encoding.Nop,
	charsetLatin1:  charmap.ISO8859_1,
	charsetSJIS:    japanese.ShiftJIS,
	charsetEUCKR:   korean.EUCKR,
	charsetGBK:     simplifiedchinese.GBK,
	charsetGB2312:  simplifiedchinese.GBK,
	charsetGB18030: simplifiedchinese.GB18030,
	charsetBig5:    traditionalchinese.Big5,
	charsetUCS2:    unicode.UTF16(unicode.BigEndian, unicode.UseBOM),
	charsetUTF16:   unicode.UTF16(unicode.BigEndian, unicode.UseBOM),
	charsetUTF16BE: unicode.UTF16(unicode.BigEndian, unicode.IgnoreBOM),
	charsetUTF16LE: unicode.UTF16(unicode.LittleEndian, unicode.IgnoreBOM),
}

// parseMMSNotification decodes a WAP Push SMS carrying an MMS M-Notification.ind. It returns the
// sender from the MMS From field (empty when absent) and false for any other or malformed payload.
func parseMMSNotification(data []byte, received time.Time) (string, MMSNotice, bool) {
	// The WSP push header must declare the MMS content type.
	push := wspReader{data: data}
	if _, ok := push.next(); !ok {
		return "", MMSNotice{}, false
	}
	if kind, ok := push.next(); !ok || kind != wspPush {
		return "", MMSNotice{}, false
	}
	length, ok := push.uintvar()
	if !ok {
		return "", MMSNotice{}, false
	}
	headers, ok := push.take(length)
	if !ok || !isMMSContentType(headers) {
		return "", MMSNotice{}, false
	}

	// Read the MMS header fields; any malformed field rejects the whole notification.
	body := wspReader{data: push.rest()}
	var sender string
	var notice MMSNotice
	notification := false
	for !body.done() {
		field, _ := body.next()
		switch field {
		case mmsMessageType:
			value, ok := body.next()
			if !ok || value != mmsNotificationInd {
				return "", MMSNotice{}, false
			}
			notification = true
		case mmsFrom:
			value, ok := body.valueField()
			if !ok {
				return "", MMSNotice{}, false
			}
			if len(value) > 0 && value[0] == mmsAddressPresent {
				address := wspReader{data: value[1:]}
				// An address in an unknown charset reads as absent.
				text, _, ok := address.encodedString()
				if !ok {
					return "", MMSNotice{}, false
				}
				sender, _, _ = strings.Cut(text, "/TYPE=")
			}
		case mmsSubject:
			text, displayable, ok := body.encodedString()
			if !ok {
				return "", MMSNotice{}, false
			}
			notice.Subject, notice.SubjectUndisplayable = text, !displayable
		case mmsSize:
			size, ok := body.longInteger()
			if !ok {
				return "", MMSNotice{}, false
			}
			notice.Size = size
		case mmsExpiry:
			value, ok := body.valueField()
			if !ok || len(value) == 0 {
				return "", MMSNotice{}, false
			}
			seconds := wspReader{data: value[1:]}
			delta, ok := seconds.integer()
			if !ok {
				return "", MMSNotice{}, false
			}
			notice.Expiry = expiryTime(value[0], delta, received)
		default:
			// Skip fields this notice does not display, including text-named extension headers.
			if field < 0x80 {
				if _, ok := body.text(); !ok {
					return "", MMSNotice{}, false
				}
			}
			if !body.skipValue() {
				return "", MMSNotice{}, false
			}
		}
	}
	return sender, notice, notification
}

func isMMSContentType(headers []byte) bool {
	// The content type is the first push header: well-known short integer, text, or general form.
	r := wspReader{data: headers}
	first, ok := r.peek()
	if !ok {
		return false
	}
	if first < 0x20 {
		length, ok := r.valueLength()
		if !ok {
			return false
		}
		media, ok := r.take(length)
		if !ok {
			return false
		}
		r = wspReader{data: media}
		if first, ok = r.peek(); !ok {
			return false
		}
	}
	if first >= 0x80 {
		return first&0x7f == wspMMSContentType
	}
	text, ok := r.text()
	return ok && text == mmsContentType
}

func expiryTime(token byte, value int64, received time.Time) string {
	// Absolute expiry is seconds since the epoch; relative expiry counts from the SMS timestamp.
	switch token {
	case mmsAbsoluteTime:
		zone := time.UTC
		if !received.IsZero() {
			zone = received.Location()
		}
		return time.Unix(value, 0).In(zone).Format(time.RFC3339)
	case mmsRelativeTime:
		if received.IsZero() {
			return ""
		}
		return received.Add(time.Duration(value) * time.Second).Format(time.RFC3339)
	default:
		return ""
	}
}

// parseSMSTime reads ModemManager's time of an SMS, whose UTC offset may be shortened to hours;
// zero when there is none.
func parseSMSTime(value string) time.Time {
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05-07", "2006-01-02T15:04:05-0700"} {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed
		}
	}
	return time.Time{}
}

// wspReader decodes WAP binary (WSP/MMS) values with bounds checks on every read.
type wspReader struct {
	data []byte
	pos  int
}

func (r *wspReader) done() bool { return r.pos >= len(r.data) }

func (r *wspReader) rest() []byte { return r.data[r.pos:] }

func (r *wspReader) peek() (byte, bool) {
	if r.done() {
		return 0, false
	}
	return r.data[r.pos], true
}

func (r *wspReader) next() (byte, bool) {
	value, ok := r.peek()
	if ok {
		r.pos++
	}
	return value, ok
}

func (r *wspReader) take(n int) ([]byte, bool) {
	if n < 0 || n > len(r.data)-r.pos {
		return nil, false
	}
	value := r.data[r.pos : r.pos+n]
	r.pos += n
	return value, true
}

func (r *wspReader) uintvar() (int, bool) {
	// At most five bytes encode a 32-bit unsigned value.
	value := 0
	for range 5 {
		b, ok := r.next()
		if !ok {
			return 0, false
		}
		value = value<<7 | int(b&0x7f)
		if b&0x80 == 0 {
			return value, true
		}
	}
	return 0, false
}

func (r *wspReader) valueLength() (int, bool) {
	first, ok := r.next()
	switch {
	case !ok:
		return 0, false
	case first < 31:
		return int(first), true
	case first == 31:
		return r.uintvar()
	default:
		return 0, false
	}
}

// valueField returns the bytes of a length-prefixed value.
func (r *wspReader) valueField() ([]byte, bool) {
	length, ok := r.valueLength()
	if !ok {
		return nil, false
	}
	return r.take(length)
}

func (r *wspReader) text() (string, bool) {
	// A text string ends at NUL; a leading quote byte only escapes the first character.
	end := -1
	for i := r.pos; i < len(r.data); i++ {
		if r.data[i] == 0 {
			end = i
			break
		}
	}
	if end < 0 {
		return "", false
	}
	value := r.data[r.pos:end]
	r.pos = end + 1
	if len(value) > 0 && (value[0] == mmsQuote || value[0] == '"') {
		value = value[1:]
	}
	return string(value), true
}

// encodedString reads plain UTF-8 text or a length-prefixed charset and text. displayable is false, and the
// text empty, when the charset is unknown or the bytes do not form UTF-8.
func (r *wspReader) encodedString() (text string, displayable, ok bool) {
	first, ok := r.peek()
	if !ok {
		return "", false, false
	}
	if first > 31 {
		text, ok = r.text()
		if !ok || !utf8.ValidString(text) {
			return "", false, ok
		}
		return text, true, true
	}

	// The charset decides where the text ends, so read the whole value first.
	value, ok := r.valueField()
	if !ok {
		return "", false, false
	}
	source := wspReader{data: value}
	charset, ok := source.integer()
	if !ok {
		return "", false, false
	}
	var raw []byte
	switch charset {
	case charsetUCS2, charsetUTF16, charsetUTF16BE, charsetUTF16LE:
		raw, ok = source.wideText()
	default:
		var narrow string
		narrow, ok = source.text()
		raw = []byte(narrow)
	}
	decoder, known := mmsCharsets[charset]
	if !ok || !known {
		return "", false, true // The value's length is known, so the notice itself stays readable.
	}
	decoded, err := decoder.NewDecoder().Bytes(raw)
	if err != nil || !utf8.Valid(decoded) {
		return "", false, true
	}
	return string(decoded), true, true
}

// wideText returns UTF-16 text, which holds NUL bytes itself: it runs to the end of its value, less the
// terminator of one NUL byte or one NUL code unit.
func (r *wspReader) wideText() ([]byte, bool) {
	// The quote byte precedes only a first byte of 128 or above; it must go before the length is judged.
	value := r.rest()
	if len(value) > 1 && value[0] == mmsQuote && value[1] >= 0x80 {
		value = value[1:]
	}

	// An odd length leaves one NUL byte to drop, an even one a NUL code unit.
	n := len(value)
	switch {
	case n == 0 || value[n-1] != 0:
		return nil, false
	case n%2 == 1:
		return value[:n-1], true
	case value[n-2] == 0:
		return value[:n-2], true
	default:
		return nil, false
	}
}

// integer reads an Integer-value: a short integer or a long integer.
func (r *wspReader) integer() (int64, bool) {
	first, ok := r.peek()
	if !ok {
		return 0, false
	}
	if first >= 0x80 {
		r.pos++
		return int64(first & 0x7f), true
	}
	return r.longInteger()
}

func (r *wspReader) longInteger() (int64, bool) {
	length, ok := r.next()
	if !ok || length == 0 || length > 8 {
		return 0, false
	}
	value, ok := r.take(int(length))
	if !ok {
		return 0, false
	}
	var result int64
	for _, b := range value {
		result = result<<8 | int64(b)
	}
	return result, result >= 0
}

func (r *wspReader) skipValue() bool {
	// Every WSP value is a length-prefixed block, a NUL-terminated text, or one short-integer byte.
	first, ok := r.peek()
	if !ok {
		return false
	}
	switch {
	case first <= 31:
		_, ok := r.valueField()
		return ok
	case first < 0x80:
		_, ok := r.text()
		return ok
	default:
		r.pos++
		return true
	}
}
