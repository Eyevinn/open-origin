package psi

import "testing"

// TestEveryCharacterTableCoversItsWholeHighHalf is the guard the tables
// themselves cannot carry. They are written as string literals, so one dropped
// character shifts every position after it by one and turns a service name into
// a plausible-looking wrong one — the failure DecodeText exists to make visible
// would instead be invisible, because a shifted table produces letters. Only the
// length says so.
func TestEveryCharacterTableCoversItsWholeHighHalf(t *testing.T) {
	if len(iso6937) != 96 {
		t.Errorf("the default table holds %d characters, want the 96 of 0xA0-0xFF", len(iso6937))
	}
	for part, table := range iso8859 {
		if len(table) != 96 {
			t.Errorf("ISO 8859-%d holds %d characters, want the 96 of 0xA0-0xFF", part, len(table))
		}
	}
	if _, ok := iso8859[12]; ok {
		t.Error("ISO 8859-12 was never assigned; a mapping for it makes the 0x08 selector decode")
	}
}

func TestTheDefaultTableDecodesWithoutASelector(t *testing.T) {
	for name, decode := range map[string]struct {
		raw  []byte
		want string
	}{
		"plain ASCII": {[]byte("BBC ONE"), "BBC ONE"},
		// The one edit EN 300 468 makes to ISO 6937: 0xA4 is the Euro sign,
		// not the currency sign ISO 6937 puts there (which moves to 0xA8).
		"the Euro sign at 0xA4":       {[]byte{'E', 'U', 'R', 0xA4}, "EUR€"},
		"the currency sign at 0xA8":   {[]byte{0xA8}, "¤"},
		"a ligature in the high half": {[]byte{0xE1, 0xFB}, "Æß"},
	} {
		if got := DecodeText(decode.raw); got != decode.want {
			t.Errorf("%s: decoded %q, want %q", name, got, decode.want)
		}
	}
}

// TestANonSpacingMarkIsEmittedBehindItsCharacter is the default table's one
// structural difference from every other: the mark precedes the character it
// modifies, and Unicode puts it after. A decoder that copies the bytes through
// in order produces a combining acute floating on the character before, which
// renders as a different word.
func TestANonSpacingMarkIsEmittedBehindItsCharacter(t *testing.T) {
	if got, want := DecodeText([]byte{'T', 0xC2, 'e', 'l', 'e'}), "Téle"; got != want {
		t.Errorf("decoded %q (% x), want %q", got, got, want)
	}
}

// TestAMarkWithNothingToSitOnDegrades covers both edges of the mark column: a
// mark at the very end of the field, and the three positions in it the
// specification leaves undefined. The undefined case must not swallow the
// following byte — that byte is a character the stream really sent.
func TestAMarkWithNothingToSitOnDegrades(t *testing.T) {
	if got, want := DecodeText([]byte{'A', 0xC2}), "A�"; got != want {
		t.Errorf("a trailing mark decoded %q, want %q", got, want)
	}
	if got, want := DecodeText([]byte{0xC0, 'A'}), "�A"; got != want {
		t.Errorf("an undefined mark decoded %q, want %q — the character after it was eaten", got, want)
	}
}

// TestTheControlCodesAreTheThreeAnnexADefines pins the whole 0x80-0x9F range,
// not just the three: a reserved control code is a statement this decoder cannot
// render, and rendering it as nothing would silently shorten the name.
// TestTheMarkColumnDecodesToWhatTSDucksDecoderReads is the only third-party
// check the default table's diacritical column can have here, and it is a weaker
// one than the sections in eit_test.go and sdt_test.go get. It is worth saying
// why rather than leaving the asymmetry to be noticed.
//
// TSDuck will not *encode* ISO 6937 with non-spacing marks. Forced to the table
// it drops the accented character silently — "Kanal Ä" comes back six bytes long
// — and left to choose it picks a shorter table and writes a selector. So no
// third-party section carrying these bytes can be produced on this machine, and
// the bytes below are this repository's. Its decoder reads them correctly, and
// that is where the expected string comes from:
//
//	tscharset -d 'C171C271C371C471C571C671C771C871CA71CB71CD71CE71CF71'
//	q̀q́q̂q̃q̄q̆q̇q̈q̊q̧q̋q̨q̌
//
// Thirteen mark-plus-'q' pairs, one for each defined position of the 0xC0
// column. The base letter is 'q' on purpose: it forms no precomposed character
// with any of the thirteen, so TSDuck emits base-plus-combining-mark exactly as
// this package does and the two are comparable byte for byte. Over a base that
// does have one — 0xC1 0x41 — TSDuck prints the precomposed À where this package
// emits A U+0300: the same text under Unicode canonical equivalence, not the
// same string, and so not something to assert. The escapes below are transcribed
// from that command's output bytes (71 cc 80 is q U+0300, and so on).
func TestTheMarkColumnDecodesToWhatTSDucksDecoderReads(t *testing.T) {
	marks := []byte{0xC1, 0xC2, 0xC3, 0xC4, 0xC5, 0xC6, 0xC7, 0xC8, 0xCA, 0xCB, 0xCD, 0xCE, 0xCF}
	raw := make([]byte, 0, 2*len(marks))
	for _, mark := range marks {
		raw = append(raw, mark, 'q')
	}

	const tsduck = "q\u0300q\u0301q\u0302q\u0303q\u0304q\u0306q\u0307q\u0308" +
		"q\u030Aq\u0327q\u030Bq\u0328q\u030C"
	if got := DecodeText(raw); got != tsduck {
		t.Errorf("the mark column decoded to % x, want % x", got, tsduck)
	}
}

func TestTheControlCodesAreTheThreeAnnexADefines(t *testing.T) {
	for name, decode := range map[string]struct {
		raw  []byte
		want string
	}{
		"emphasis is markup and leaves no character": {[]byte{'a', 0x86, 'b', 0x87, 'c'}, "abc"},
		"CR/LF is the one code that is text":         {[]byte{'a', 0x8A, 'b'}, "a\nb"},
		"a reserved control code is replaced":        {[]byte{'a', 0x80, 'b'}, "a�b"},
		"so is one below the printable range":        {[]byte{'a', 0x1F, 'b'}, "a�b"},
	} {
		if got := DecodeText(decode.raw); got != decode.want {
			t.Errorf("%s: decoded %q, want %q", name, got, decode.want)
		}
	}
}

// TestACharacterTableSelectorPicksTheTableItNames walks the three selector
// forms. The expectations are facts about the ISO parts themselves — 8859-5 puts
// А at 0xB0, 8859-9 is 8859-1 with the Turkish letters swapped in at 0xDD and
// 0xF0, 8859-15 puts the Euro at 0xA4 — so a table written down one position out
// fails here rather than producing a different plausible letter.
func TestACharacterTableSelectorPicksTheTableItNames(t *testing.T) {
	for name, decode := range map[string]struct {
		raw  []byte
		want string
	}{
		"0x01 selects ISO 8859-5":           {[]byte{0x01, 0xB0, 0xB1, 0xB2}, "АБВ"},
		"0x05 selects ISO 8859-9":           {[]byte{0x05, 0xDD, 0xF0}, "İğ"},
		"0x0B selects ISO 8859-15":          {[]byte{0x0B, 0xA4, 0xBC}, "€Œ"},
		"0x10 0x00 0x01 selects 8859-1":     {[]byte{0x10, 0x00, 0x01, 0xE9}, "é"},
		"0x10 0x00 0x10 selects 8859-16":    {[]byte{0x10, 0x00, 0x10, 0xA4}, "€"},
		"the selector is not text":          {[]byte{0x01, 'H', 'i'}, "Hi"},
		"and neither is the three-byte one": {[]byte{0x10, 0x00, 0x01, 'H', 'i'}, "Hi"},
	} {
		if got := DecodeText(decode.raw); got != decode.want {
			t.Errorf("%s: decoded %q, want %q", name, got, decode.want)
		}
	}
}

func TestUnicodeSelectorsDecodeTheirOwnEncodings(t *testing.T) {
	for name, decode := range map[string]struct {
		raw  []byte
		want string
	}{
		"0x15 is UTF-8":                       {append([]byte{0x15}, []byte("Kanál Ω")...), "Kanál Ω"},
		"0x11 is UTF-16BE":                    {[]byte{0x11, 0x00, 0x4B, 0x03, 0xA9}, "KΩ"},
		"a bad UTF-8 byte is one character":   {[]byte{0x15, 'a', 0xFF, 'b'}, "a�b"},
		"half a UTF-16 unit is one character": {[]byte{0x11, 0x00, 0x4B, 0x03}, "K�"},
	} {
		if got := DecodeText(decode.raw); got != decode.want {
			t.Errorf("%s: decoded %q, want %q", name, got, decode.want)
		}
	}
}

// TestAnUnreadableTableCostsACharacterPerByteAndNoMore is the acceptance
// criterion's "never a silently truncated string" stated as an equality: the
// output of a field this decoder cannot read still says how long the field was.
func TestAnUnreadableTableCostsACharacterPerByteAndNoMore(t *testing.T) {
	for name, decode := range map[string]struct {
		raw  []byte
		want string
	}{
		// 0x08 would be ISO 8859-12, which was abandoned before assignment.
		"a reserved single-byte selector": {[]byte{0x08, 'a', 'b', 'c'}, "���"},
		// 0x13 is GB-2312, a table this package deliberately does not carry.
		"a multi-byte table": {[]byte{0x13, 0xB0, 0xA1}, "��"},
		// 0x1F's selector is two bytes: the tag and an encoding_type_id.
		"a described encoding":            {[]byte{0x1F, 0x01, 'a', 'b'}, "��"},
		"a truncated three-byte selector": {[]byte{0x10, 0x00}, ""},
		"a malformed three-byte selector": {[]byte{0x10, 0x01, 0x0F, 'a'}, "�"},
		"a part number nothing assigns":   {[]byte{0x10, 0x00, 0x63, 'a', 'b'}, "��"},
	} {
		if got := DecodeText(decode.raw); got != decode.want {
			t.Errorf("%s: decoded %q, want %q", name, got, decode.want)
		}
	}
}

func TestAnEmptyFieldDecodesToAnEmptyString(t *testing.T) {
	if got := DecodeText(nil); got != "" {
		t.Errorf("an absent field decoded to %q", got)
	}
	if got := DecodeText([]byte{}); got != "" {
		t.Errorf("an empty field decoded to %q", got)
	}
}

// TestANameOfAllOnesKeepsItsLength is one of the hostile cases: 0xFF is the
// byte a stuffed or half-written descriptor is padded with. The default table
// really does define it — it is a soft hyphen — so this is not a decode failure
// at all, and the point of pinning it is that the decoder does not quietly
// shorten the field: an empty service name and a service name of four
// unrenderable characters are different faults, and a consumer has to be able to
// tell them apart (MON-5).
func TestANameOfAllOnesKeepsItsLength(t *testing.T) {
	if got, want := DecodeText([]byte{0xFF, 0xFF, 0xFF, 0xFF}), "\u00ad\u00ad\u00ad\u00ad"; got != want {
		t.Errorf("four bytes of 0xFF decoded to %q (%d characters), want four soft hyphens",
			got, len([]rune(got)))
	}
}

func FuzzDecodeText(f *testing.F) {
	f.Add([]byte("BBC ONE"))
	f.Add([]byte{0x01, 0xB0, 0xB1})
	f.Add([]byte{0x10, 0x00, 0x01, 0xE9})
	f.Add([]byte{0x11, 0x00, 0x4B, 0x03})
	f.Add([]byte{0x15, 0xFF})
	f.Add([]byte{'A', 0xC2})
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, raw []byte) {
		decoded := DecodeText(raw)

		// The decoder's whole contract in one property: it always terminates,
		// never panics, and never invents length. Every byte becomes at most one
		// character plus at most one combining mark, so a field can never
		// amplify — a name field bounded by a section length must stay bounded.
		if got := len([]rune(decoded)); got > 2*len(raw) {
			t.Fatalf("%d bytes decoded to %d characters", len(raw), got)
		}
	})
}
