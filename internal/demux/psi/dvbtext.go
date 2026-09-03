package psi

import (
	"unicode/utf16"
	"unicode/utf8"
)

// replacement is what a byte that stands for no character becomes.
//
// The alternative a decoder reaches for first is to stop at the bad byte and
// return what it had. That is the failure mode DEMUX-6 cannot afford: a service
// name is shown to an operator as the answer to "am I looking at the channel I
// configured", and a name silently cut short at the first byte outside the
// table — "BBC" for "BBC Ünner" — is a wrong answer that looks like a right one.
// A replacement character is a wrong answer that looks wrong, which is the only
// kind that is safe to put on a screen.
const replacement = '�'

// The control codes EN 300 468 Annex A.1 defines inside 0x80-0x9F, the range
// every character table below reserves rather than filling.
//
// Emphasis is markup: it says how the characters around it should be drawn, not
// which characters they are, so it contributes nothing to a decoded string and
// is dropped rather than replaced. CR/LF is the one code in the range that is
// text, and it becomes the newline a Go string already means by it. Every other
// value in the range is reserved by the specification, so a stream carrying one
// is saying something this decoder has no way to render — replacement, not a
// guess, and not a silent skip.
const (
	emphasisOn  = 0x86
	emphasisOff = 0x87
	crlf        = 0x8A
)

// DecodeText decodes one DVB text field — a service name, a provider name, an
// event name, an event's short description — per EN 300 468 Annex A.
//
// It cannot fail, and that is deliberate. Every caller of this function is
// parsing a section that has already passed its CRC, so the bytes are the ones
// the multiplex sent; a text field that does not decode is a statement about the
// far end's encoder, not about the integrity of the transport. Refusing the
// whole section over it would discard a service ID and a running status that are
// perfectly good in order to punish a mis-encoded name, so an undecodable byte
// costs one character and nothing else (DEMUX-6, MON-5).
//
// The first byte is the character-table selector when it is below 0x20, and is
// the first character of the default table otherwise. Note what that means for a
// name beginning with a character the default table puts below 0x20: there is no
// such character — the range is reserved — so the encoding is unambiguous, which
// is why the specification could spend the low bytes on selectors at all.
func DecodeText(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}

	switch first := raw[0]; {
	case first >= 0x20:
		// No selector at all: the default table, and the first byte is text.
		return decodeISO6937(raw)

	case first >= 0x01 && first <= 0x0B:
		// 0x01 selects ISO 8859-5 and the run continues in step, so the table
		// number is the selector plus four. 0x08 lands on 8859-12, which was
		// abandoned before it was assigned; the lookup below misses and the
		// field degrades, which is what a reserved selector should do.
		return decodeSingleByte(raw[1:], iso8859[first+4])

	case first == 0x10:
		// The three-byte form: 0x10 0x00 nn selects ISO 8859-nn, and exists so
		// that the tables the one-byte selectors do not reach (8859-1 through
		// 8859-4, and 8859-16) are still nameable.
		if len(raw) < 3 || raw[1] != 0x00 {
			return unreadable(raw[min(len(raw), 3):])
		}
		return decodeSingleByte(raw[3:], iso8859[raw[2]])

	case first == 0x11:
		return decodeUTF16BE(raw[1:])

	case first == 0x15:
		return decodeUTF8(raw[1:])

	case first == 0x1F:
		// An encoding described by an encoding_type_id in the second byte,
		// which names a table this package does not carry. Two bytes of
		// selector, then a field nothing here can read.
		return unreadable(raw[min(len(raw), 2):])

	default:
		// Reserved (0x0C-0x0F, 0x16-0x1E), or one of the East Asian multi-byte
		// tables (0x12 KSX1001, 0x13 GB-2312, 0x14 Big5) whose mapping tables
		// are tens of thousands of entries each and which no requirement in
		// this repository asks for. All four cases are the same answer: the
		// selector is understood well enough to know it is not readable here.
		return unreadable(raw[1:])
	}
}

// unreadable renders a field whose character table this package cannot decode.
//
// One replacement character per byte rather than one for the whole field,
// because the length is the last true thing left about it: a UI showing eleven
// replacement characters is showing that something eleven bytes long was there,
// and a UI showing one is indistinguishable from a field that held a single bad
// character. Neither is readable; only one of them is honest about the loss.
func unreadable(body []byte) string {
	out := make([]rune, len(body))
	for i := range out {
		out[i] = replacement
	}
	return string(out)
}

// decodeSingleByte walks a field under one of the ISO 8859 high halves.
//
// A nil table is a selector this package recognised the shape of but holds no
// mapping for; it degrades rather than panicking on the index.
func decodeSingleByte(body []byte, high []rune) string {
	if high == nil {
		return unreadable(body)
	}

	out := make([]rune, 0, len(body))
	for _, c := range body {
		out = appendChar(out, c, high)
	}
	return string(out)
}

// decodeISO6937 walks a field under the default table.
//
// The default table is the one case that is not a byte-for-character mapping:
// 0xC1 through 0xCF are non-spacing diacritical marks that modify the character
// *after* them, which is the reverse of Unicode's order. So a mark is read,
// held, and emitted behind the character it belongs to — "Ǎ" arrives as
// 0xCF 0x41 and leaves as U+0041 U+030C.
//
// The two edges this creates are both handled here rather than left to a caller
// who cannot see them: a mark at the very end of the field has nothing to sit
// on, and three positions in the range (0xC0, 0xC9, 0xCC) are undefined marks.
// Both become one replacement character. Consuming the following byte in the
// undefined case would be worse than useless — it would eat a character the
// stream really did send.
func decodeISO6937(body []byte) string {
	out := make([]rune, 0, len(body))

	for i := 0; i < len(body); i++ {
		c := body[i]

		mark := rune(0)
		if c >= 0xC0 && c <= 0xCF {
			mark = iso6937Marks[c-0xC0]
			if mark == 0 {
				out = append(out, replacement)
				continue
			}
			i++
			if i == len(body) {
				return string(append(out, replacement))
			}
			c = body[i]
		}

		out = appendChar(out, c, iso6937)
		if mark != 0 {
			out = append(out, mark)
		}
	}
	return string(out)
}

// appendChar appends the one character byte c stands for under the high half.
//
// The four ranges are the same for every single-byte table, which is why this is
// one function and not one per table: 0x00-0x1F and 0x80-0x9F are reserved for
// control codes by all of them, 0x20-0x7E is ASCII in all of them, and only
// 0xA0-0xFF differs. 0x7F is DEL and stands for no character anywhere.
func appendChar(out []rune, c byte, high []rune) []rune {
	switch {
	case c >= 0x20 && c < 0x7F:
		return append(out, rune(c))
	case c == emphasisOn, c == emphasisOff:
		return out
	case c == crlf:
		return append(out, '\n')
	case c >= 0xA0:
		return append(out, high[c-0xA0])
	default:
		return append(out, replacement)
	}
}

// decodeUTF8 reads the 0x15 selector's field.
//
// utf8.DecodeRune reports an invalid byte as RuneError with a size of one, and
// that byte is replaced and stepped over rather than ending the walk. A single
// bad byte in the middle of a UTF-8 name must not cost the rest of the name.
func decodeUTF8(body []byte) string {
	out := make([]rune, 0, len(body))
	for len(body) > 0 {
		decoded, size := utf8.DecodeRune(body)
		if decoded == utf8.RuneError && size <= 1 {
			out, body = append(out, replacement), body[1:]
			continue
		}
		out, body = append(out, decoded), body[size:]
	}
	return string(out)
}

// decodeUTF16BE reads the 0x11 selector's field: ISO/IEC 10646 as big-endian
// 16-bit code units.
//
// An odd trailing byte is half a code unit — a truncated field, and the one
// place in this file where the loss is the transport's rather than the encoder's
// — so it is reported as one replacement character rather than dropped.
// utf16.Decode already turns an unpaired surrogate into a replacement itself.
func decodeUTF16BE(body []byte) string {
	units := make([]uint16, 0, len(body)/2)
	for i := 0; i+1 < len(body); i += 2 {
		units = append(units, uint16(body[i])<<8|uint16(body[i+1]))
	}

	out := utf16.Decode(units)
	if len(body)%2 != 0 {
		out = append(out, replacement)
	}
	return string(out)
}

// iso6937Marks is the non-spacing diacritical column of the default table,
// 0xC0 through 0xCF, as the Unicode combining marks they correspond to. A zero
// is an undefined position; decodeISO6937 turns it into a replacement rather
// than into a combining NUL.
var iso6937Marks = [16]rune{
	0,      // 0xC0 undefined
	0x0300, // grave
	0x0301, // acute
	0x0302, // circumflex
	0x0303, // tilde
	0x0304, // macron
	0x0306, // breve
	0x0307, // dot above
	0x0308, // diaeresis
	0,      // 0xC9 undefined
	0x030A, // ring above
	0x0327, // cedilla
	0,      // 0xCC undefined
	0x030B, // double acute
	0x0328, // ogonek
	0x030C, // caron
}

// iso6937 is the high half, 0xA0 through 0xFF, of the default character table:
// ISO/IEC 6937 with the Euro sign at 0xA4, which is the one edit EN 300 468
// Annex A.1 makes to it. The 0xC0 column is left as replacements because
// decodeISO6937 intercepts that range before it ever indexes here.
//
// A "" position is a code the table leaves undefined, spelled with the same
// character the decoder emits for it so that reading the literal and reading the
// output agree.
var iso6937 = []rune(
	"�¡¢£€¥�§¤‘“«←↑→↓" +
		"°±²³×µ¶·÷’”»¼½¾¿" +
		"����������������" +
		"―¹®©™♪¬¦����⅛⅜⅝⅞" +
		"ΩÆĐªĦ�ĲĿŁØŒºÞŦŊŉ" +
		"ĸæđðħıĳŀłøœßþŧŋ\u00ad")

// iso8859 is the high half, 0xA0 through 0xFF, of every ISO 8859 part a DVB
// character-table selector can name, keyed by the part number.
//
// They are written out here rather than taken from a library because the only
// Go library that carries them, golang.org/x/text, is not a dependency of this
// module and two tables' worth of data is not a reason to make it one. There is
// no 8859-12: it was drafted for Devanagari and abandoned, and the gap in this
// map is what makes the 0x08 selector degrade.
//
// Every position a part leaves undefined holds the replacement character, so an
// unassigned code and an undecodable one produce the same output — the stream is
// saying something unrenderable either way, and the distinction is not one an
// operator can act on. The invisible characters (no-break space, soft hyphen,
// the bidirectional marks in part 8, the Arabic and Thai combining marks) are
// escaped rather than pasted, so that a reader can see that a position is filled
// and a diff can show it changing.
var iso8859 = map[byte][]rune{
	1:  []rune("\u00a0¡¢£¤¥¦§¨©ª«¬\u00ad®¯°±²³´µ¶·¸¹º»¼½¾¿ÀÁÂÃÄÅÆÇÈÉÊËÌÍÎÏÐÑÒÓÔÕÖ×ØÙÚÛÜÝÞßàáâãäåæçèéêëìíîïðñòóôõö÷øùúûüýþÿ"),
	2:  []rune("\u00a0Ą˘Ł¤ĽŚ§¨ŠŞŤŹ\u00adŽŻ°ą˛ł´ľśˇ¸šşťź˝žżŔÁÂĂÄĹĆÇČÉĘËĚÍÎĎĐŃŇÓÔŐÖ×ŘŮÚŰÜÝŢßŕáâăäĺćçčéęëěíîďđńňóôőö÷řůúűüýţ˙"),
	3:  []rune("\u00a0Ħ˘£¤�Ĥ§¨İŞĞĴ\u00ad�Ż°ħ²³´µĥ·¸ışğĵ½�żÀÁÂ�ÄĊĈÇÈÉÊËÌÍÎÏ�ÑÒÓÔĠÖ×ĜÙÚÛÜŬŜßàáâ�äċĉçèéêëìíîï�ñòóôġö÷ĝùúûüŭŝ˙"),
	4:  []rune("\u00a0ĄĸŖ¤ĨĻ§¨ŠĒĢŦ\u00adŽ¯°ą˛ŗ´ĩļˇ¸šēģŧŊžŋĀÁÂÃÄÅÆĮČÉĘËĖÍÎĪĐŅŌĶÔÕÖ×ØŲÚÛÜŨŪßāáâãäåæįčéęëėíîīđņōķôõö÷øųúûüũū˙"),
	5:  []rune("\u00a0ЁЂЃЄЅІЇЈЉЊЋЌ\u00adЎЏАБВГДЕЖЗИЙКЛМНОПРСТУФХЦЧШЩЪЫЬЭЮЯабвгдежзийклмнопрстуфхцчшщъыьэюя№ёђѓєѕіїјљњћќ§ўџ"),
	6:  []rune("\u00a0���¤�������،\u00ad�������������؛���؟�ءآأؤإئابةتثجحخدذرزسشصضطظعغ�����ـفقكلمنهوىي\u064b\u064c\u064d\u064e\u064f\u0650\u0651\u0652�������������"),
	7:  []rune("\u00a0‘’£€₯¦§¨©ͺ«¬\u00ad�―°±²³΄΅Ά·ΈΉΊ»Ό½ΎΏΐΑΒΓΔΕΖΗΘΙΚΛΜΝΞΟΠΡ�ΣΤΥΦΧΨΩΪΫάέήίΰαβγδεζηθικλμνξοπρςστυφχψωϊϋόύώ�"),
	8:  []rune("\u00a0�¢£¤¥¦§¨©×«¬\u00ad®¯°±²³´µ¶·¸¹÷»¼½¾��������������������������������‗אבגדהוזחטיךכלםמןנסעףפץצקרשת��\u200e\u200f�"),
	9:  []rune("\u00a0¡¢£¤¥¦§¨©ª«¬\u00ad®¯°±²³´µ¶·¸¹º»¼½¾¿ÀÁÂÃÄÅÆÇÈÉÊËÌÍÎÏĞÑÒÓÔÕÖ×ØÙÚÛÜİŞßàáâãäåæçèéêëìíîïğñòóôõö÷øùúûüışÿ"),
	10: []rune("\u00a0ĄĒĢĪĨĶ§ĻĐŠŦŽ\u00adŪŊ°ąēģīĩķ·ļđšŧž―ūŋĀÁÂÃÄÅÆĮČÉĘËĖÍÎÏÐŅŌÓÔÕÖŨØŲÚÛÜÝÞßāáâãäåæįčéęëėíîïðņōóôõöũøųúûüýþĸ"),
	11: []rune("\u00a0กขฃคฅฆงจฉชซฌญฎฏฐฑฒณดตถทธนบปผฝพฟภมยรฤลฦวศษสหฬอฮฯะ\u0e31าำ\u0e34\u0e35\u0e36\u0e37\u0e38\u0e39\u0e3a����฿เแโใไๅๆ\u0e47\u0e48\u0e49\u0e4a\u0e4b\u0e4c\u0e4d\u0e4e๏๐๑๒๓๔๕๖๗๘๙๚๛����"),
	13: []rune("\u00a0”¢£¤„¦§Ø©Ŗ«¬\u00ad®Æ°±²³“µ¶·ø¹ŗ»¼½¾æĄĮĀĆÄÅĘĒČÉŹĖĢĶĪĻŠŃŅÓŌÕÖ×ŲŁŚŪÜŻŽßąįāćäåęēčéźėģķīļšńņóōõö÷ųłśūüżž’"),
	14: []rune("\u00a0Ḃḃ£ĊċḊ§Ẁ©ẂḋỲ\u00ad®ŸḞḟĠġṀṁ¶ṖẁṗẃṠỳẄẅṡÀÁÂÃÄÅÆÇÈÉÊËÌÍÎÏŴÑÒÓÔÕÖṪØÙÚÛÜÝŶßàáâãäåæçèéêëìíîïŵñòóôõöṫøùúûüýŷÿ"),
	15: []rune("\u00a0¡¢£€¥Š§š©ª«¬\u00ad®¯°±²³Žµ¶·ž¹º»ŒœŸ¿ÀÁÂÃÄÅÆÇÈÉÊËÌÍÎÏÐÑÒÓÔÕÖ×ØÙÚÛÜÝÞßàáâãäåæçèéêëìíîïðñòóôõö÷øùúûüýþÿ"),
	16: []rune("\u00a0ĄąŁ€„Š§š©Ș«Ź\u00adźŻ°±ČłŽ”¶·žčș»ŒœŸżÀÁÂĂÄĆÆÇÈÉÊËÌÍÎÏĐŃÒÓÔŐÖŚŰÙÚÛÜĘȚßàáâăäćæçèéêëìíîïđńòóôőöśűùúûüęțÿ"),
}
