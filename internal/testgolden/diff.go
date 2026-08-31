package testgolden

import (
	"encoding/hex"
	"fmt"
	"strings"
	"unicode/utf8"
)

// The renderer is chosen by content, not by the caller: a golden surface that
// starts as text (a config rendering) and later becomes bytes (an fMP4 box) does
// not have to change how it asserts.
const (
	// diffContext is the number of unchanged lines shown before the difference.
	diffContext = 3
	// hexWindowRows is how many 16-byte rows of context a binary diff prints on
	// each side of the first difference.
	hexWindowRows = 4
)

func render(want, got []byte) string {
	if utf8.Valid(want) && utf8.Valid(got) {
		return textDiff(want, got)
	}
	return hexDiff(want, got)
}

// textDiff points at the first differing line, with a little context before it.
// A failure message only has to say where the outputs part ways; the full change
// is reviewed with -update and `git diff`, which is the committed-golden
// discipline anyway.
func textDiff(want, got []byte) string {
	a, b := splitLines(want), splitLines(got)

	var out strings.Builder
	fmt.Fprintf(&out, "--- want (%d lines)\n+++ got  (%d lines)\n", len(a), len(b))

	line := len(a)
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			line = i
			break
		}
	}
	if line >= min(len(a), len(b)) && len(a) == len(b) {
		// Byte-unequal but line-equal: the difference is in line endings or a
		// trailing newline, which the line view cannot show. Fall back to bytes.
		return hexDiff(want, got)
	}

	fmt.Fprintf(&out, "first difference at line %d\n", line+1)
	for i := max(0, line-diffContext); i < line; i++ {
		out.WriteString("  " + strings.TrimSuffix(a[i], "\n") + "\n")
	}
	if line < len(a) {
		out.WriteString("-" + strings.TrimSuffix(a[line], "\n") + "\n")
	}
	if line < len(b) {
		out.WriteString("+" + strings.TrimSuffix(b[line], "\n") + "\n")
	}
	return out.String()
}

func splitLines(b []byte) []string {
	if len(b) == 0 {
		return nil
	}
	lines := strings.SplitAfter(string(b), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// hexDiff renders the byte view: lengths, the first differing offset, and an
// aligned hex.Dump window of both sides around it.
func hexDiff(want, got []byte) string {
	off := firstDifference(want, got)
	start := max(0, (off/16-hexWindowRows)*16)
	end := (off/16 + hexWindowRows + 1) * 16

	var out strings.Builder
	fmt.Fprintf(&out, "binary mismatch: want %d bytes, got %d bytes; first difference at offset %d (%#06x)\n",
		len(want), len(got), off, off)
	if start > 0 {
		fmt.Fprintf(&out, "both windows start at offset %d (%#06x)\n", start, start)
	}
	out.WriteString("want:\n" + window(want, start, end))
	out.WriteString("got:\n" + window(got, start, end))
	return out.String()
}

func window(b []byte, start, end int) string {
	if start >= len(b) {
		return fmt.Sprintf("  (end of input at %d bytes)\n", len(b))
	}
	return hex.Dump(b[start:min(end, len(b))])
}

func firstDifference(want, got []byte) int {
	for i := range min(len(want), len(got)) {
		if want[i] != got[i] {
			return i
		}
	}
	return min(len(want), len(got))
}
