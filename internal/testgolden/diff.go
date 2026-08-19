package testgolden

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// The renderer is chosen by content, not by the caller: a golden surface that
// starts as text (a config rendering) and later becomes bytes (an fMP4 box) does
// not have to change how it asserts.
const (
	// diffContext is the number of unchanged lines shown around a change.
	diffContext = 3
	// maxDiffCells bounds the O(n*m) line diff. Beyond it the fixture is large
	// enough that a full diff is unreadable anyway, and a summary is more useful
	// than a stalled test.
	maxDiffCells = 4_000_000
	// hexWindow is how many 16-byte rows of context a binary diff prints on each
	// side of the first difference.
	hexWindowRows = 4
)

func render(want, got []byte) string {
	if utf8.Valid(want) && utf8.Valid(got) {
		return unifiedDiff(want, got)
	}
	return hexDiff(want, got)
}

type opKind int

const (
	opEqual opKind = iota
	opDelete
	opInsert
)

type entry struct {
	kind opKind
	text string // the line, trailing "\n" included when the source had one
	a, b int    // 1-based line numbers; 0 when the line is absent from that side
}

func unifiedDiff(want, got []byte) string {
	a, b := splitLines(want), splitLines(got)

	var out strings.Builder
	fmt.Fprintf(&out, "--- want (%d lines)\n+++ got  (%d lines)\n", len(a), len(b))

	entries, ok := diffEntries(a, b)
	if !ok {
		out.WriteString(coarseDiff(a, b))
		return out.String()
	}

	changes := make([]int, 0, len(entries))
	for i, e := range entries {
		if e.kind != opEqual {
			changes = append(changes, i)
		}
	}
	if len(changes) == 0 {
		// Byte-unequal but line-equal: the difference is in line endings or a
		// trailing newline, which the line view cannot show. Fall back to bytes.
		return hexDiff(want, got)
	}

	for _, group := range groupChanges(changes, len(entries)) {
		lo, hi := group[0], group[1]
		writeHunk(&out, entries[lo:hi+1])
	}
	return out.String()
}

// groupChanges turns change indices into inclusive [lo, hi] hunk ranges, merging
// changes that are closer together than twice the context.
func groupChanges(changes []int, n int) [][2]int {
	var groups [][2]int
	start, prev := changes[0], changes[0]
	for _, idx := range changes[1:] {
		if idx-prev > 2*diffContext {
			groups = append(groups, [2]int{max(0, start-diffContext), min(n-1, prev+diffContext)})
			start = idx
		}
		prev = idx
	}
	groups = append(groups, [2]int{max(0, start-diffContext), min(n-1, prev+diffContext)})
	return groups
}

func writeHunk(out *strings.Builder, hunk []entry) {
	aStart, bStart, aLen, bLen := 0, 0, 0, 0
	for _, e := range hunk {
		if e.a != 0 {
			if aStart == 0 {
				aStart = e.a
			}
			aLen++
		}
		if e.b != 0 {
			if bStart == 0 {
				bStart = e.b
			}
			bLen++
		}
	}
	fmt.Fprintf(out, "@@ -%d,%d +%d,%d @@\n", aStart, aLen, bStart, bLen)
	for _, e := range hunk {
		marker := " "
		switch e.kind {
		case opDelete:
			marker = "-"
		case opInsert:
			marker = "+"
		case opEqual:
		}
		text, complete := strings.CutSuffix(e.text, "\n")
		out.WriteString(marker + text + "\n")
		if !complete {
			out.WriteString("\\ No newline at end of file\n")
		}
	}
}

// diffEntries computes a longest-common-subsequence line diff. It reports false
// when the inputs are too large for the O(n*m) table.
func diffEntries(a, b []string) ([]entry, bool) {
	n, m := len(a), len(b)
	if n*m > maxDiffCells {
		return nil, false
	}

	// lcs[i][j] = length of the LCS of a[i:] and b[j:], flattened.
	stride := m + 1
	lcs := make([]int32, (n+1)*stride)
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				lcs[i*stride+j] = lcs[(i+1)*stride+j+1] + 1
			} else {
				lcs[i*stride+j] = max(lcs[(i+1)*stride+j], lcs[i*stride+j+1])
			}
		}
	}

	entries := make([]entry, 0, n+m)
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case a[i] == b[j]:
			entries = append(entries, entry{opEqual, a[i], i + 1, j + 1})
			i++
			j++
		case lcs[(i+1)*stride+j] >= lcs[i*stride+j+1]:
			entries = append(entries, entry{opDelete, a[i], i + 1, 0})
			i++
		default:
			entries = append(entries, entry{opInsert, b[j], 0, j + 1})
			j++
		}
	}
	for ; i < n; i++ {
		entries = append(entries, entry{opDelete, a[i], i + 1, 0})
	}
	for ; j < m; j++ {
		entries = append(entries, entry{opInsert, b[j], 0, j + 1})
	}
	return entries, true
}

// coarseDiff is the fallback for fixtures too large to diff line by line.
func coarseDiff(a, b []string) string {
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return fmt.Sprintf("fixture too large for a full diff; first difference at line %d\n-%s\n+%s\n",
				i+1, strings.TrimSuffix(a[i], "\n"), strings.TrimSuffix(b[i], "\n"))
		}
	}
	return fmt.Sprintf("fixture too large for a full diff; the shorter side is a prefix of the longer (%d vs %d lines)\n",
		len(a), len(b))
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
// aligned window of both sides around it.
func hexDiff(want, got []byte) string {
	off := firstDifference(want, got)

	var out strings.Builder
	fmt.Fprintf(&out, "binary mismatch: want %d bytes, got %d bytes; first difference at offset %d (%#06x)\n",
		len(want), len(got), off, off)

	start := (off / 16) * 16
	if start > hexWindowRows*16 {
		start -= hexWindowRows * 16
	} else {
		start = 0
	}
	end := (off/16)*16 + (hexWindowRows+1)*16

	out.WriteString("want:\n")
	out.WriteString(hexWindow(want, start, end, off))
	out.WriteString("got:\n")
	out.WriteString(hexWindow(got, start, end, off))
	return out.String()
}

func firstDifference(want, got []byte) int {
	for i := range min(len(want), len(got)) {
		if want[i] != got[i] {
			return i
		}
	}
	return min(len(want), len(got))
}

// hexWindow dumps b over [start, end) in 16-byte rows, marking the row that
// holds diffOff.
func hexWindow(b []byte, start, end, diffOff int) string {
	if start >= len(b) {
		return fmt.Sprintf("  %08x  (end of input at %d bytes)\n", len(b), len(b))
	}
	end = min(end, len(b))

	var out strings.Builder
	for off := start; off < end; off += 16 {
		row := b[off:min(off+16, len(b))]
		marker := " "
		if diffOff >= off && diffOff < off+16 {
			marker = ">"
		}
		fmt.Fprintf(&out, "%s %08x  ", marker, off)
		for i := range 16 {
			if i < len(row) {
				fmt.Fprintf(&out, "%02x ", row[i])
			} else {
				out.WriteString("   ")
			}
			if i == 7 {
				out.WriteString(" ")
			}
		}
		out.WriteString(" |")
		for _, c := range row {
			if c < 0x20 || c > 0x7e {
				c = '.'
			}
			out.WriteByte(c)
		}
		out.WriteString("|\n")
	}
	if end == len(b) {
		fmt.Fprintf(&out, "  %08x  (end of input)\n", len(b))
	}
	return out.String()
}
