package ads

import (
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// The sections, built by TSDuck 3.46's tstabcomp so that no encoder of ours is
// checked against its own reading.
const (
	insertOut         = "FC302500000000000000FFF01405000012347FEFFE000DBBA0FE002932E0000100000000FEF4F623"
	insertOutAdjusted = "FC30250001FFFFFFFF00FFF01405000012347FEFFE000DBBA0FE002932E00001000000001ED04A1D"
	insertIn          = "FC302000000000000000FFF00F05000012347F4FFE0036EE8000010000000042BAAD92"
	insertImmediate   = "FC301B00000000000000FFF00A05000012347FDF000100000000891BDF0A"
	insertCancel      = "FC301600000000000000FFF0050500001234FF00001945FF60"
	spliceNull        = "FC301100000000000000FFF0000000007A4FBFFF"
	signalCancel      = "FC301D00000000000000FFF001067F000B02094355454900000008FFE957460C"
	bareSignal        = "FC301600000000000000FFF00506FE000DBBA00000AC9B2D19"
	nestedOut         = "FC305700000000000000FFF00506FE000DBBA00041021443554549000000077FFF00005265C00000220101022943554549000000087FFF00002932E00F1368747470733A2F2F612E6578616D706C652F3134010100006C7C2470"
	placementIn       = "FC302700000000000000FFF00506FE0036EE800011020F43554549000000087FBF000035010161ED0AAA"
	programStart      = "FC302700000000000000FFF00506FE000DBBA00011020F43554549000000097FBF0000100101018030DC"
)

func raw(t testing.TB, text string) []byte {
	t.Helper()
	b, err := hex.DecodeString(text)
	if err != nil {
		t.Fatalf("the test's own section is not hex: %v", err)
	}
	return b
}

func TestASectionIsReadAsItsEncoderWroteIt(t *testing.T) {
	const outID, breakID, placementID, programID = 0x1234, 7, 8, 9
	cases := []struct {
		name, section string
		want          Section
	}{
		{"splice_insert out", insertOut, Section{Timed: true, PTS: 900000,
			Cues: []Cue{{Kind: Out, EventID: outID, Insert: true, Duration: 30 * time.Second}}}},
		{"pts_adjustment wraps", insertOutAdjusted, Section{Timed: true, PTS: 899999,
			Cues: []Cue{{Kind: Out, EventID: outID, Insert: true, Duration: 30 * time.Second}}}},
		{"splice_insert in", insertIn, Section{Timed: true, PTS: 3600000,
			Cues: []Cue{{Kind: In, EventID: outID, Insert: true}}}},
		{"splice_immediate", insertImmediate, Section{Cues: []Cue{{Kind: Out, EventID: outID, Insert: true}}}},
		{"splice_insert cancelled", insertCancel, Section{Cues: []Cue{{Cancel: true, EventID: outID, Insert: true}}}},
		{"splice_null", spliceNull, Section{}},
		{"a break around a placement", nestedOut, Section{Timed: true, PTS: 900000, Cues: []Cue{
			{Kind: Out, EventID: breakID, TypeID: 0x22, Duration: time.Minute},
			{Kind: Out, EventID: placementID, TypeID: 0x34, Duration: 30 * time.Second}}}},
		{"placement end", placementIn, Section{Timed: true, PTS: 3600000,
			Cues: []Cue{{Kind: In, EventID: placementID, TypeID: 0x35}}}},
		{"program start", programStart, Section{Timed: true, PTS: 900000,
			Cues: []Cue{{EventID: programID, TypeID: 0x10}}}},
		{"segmentation cancelled", signalCancel, Section{Cues: []Cue{{Cancel: true, EventID: placementID}}}},
		{"no descriptor", bareSignal, Section{Timed: true, PTS: 900000, Cues: []Cue{{}}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := Parse(raw(t, c.section))
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if got.PTS != c.want.PTS || got.Timed != c.want.Timed || !slices.Equal(got.Cues, c.want.Cues) {
				t.Errorf("read %+v, want %+v", got, c.want)
			}
		})
	}
}

// TestASectionThatLiesAboutItsLengthsIsRefused cuts one byte at a time off the
// inside of each section, keeping its last four as the CRC's place: a section the
// demuxer's CRC check passes can still be built that way (ING-12).
func TestASectionThatLiesAboutItsLengthsIsRefused(t *testing.T) {
	for _, text := range []string{insertOut, insertIn, nestedOut, placementIn, bareSignal} {
		section := raw(t, text)
		for keep := 0; keep < len(section)-crcLen; keep++ {
			cut := append(slices.Clone(section[:keep]), section[len(section)-crcLen:]...)
			if got, err := Parse(cut); err == nil && len(got.Cues) > 0 {
				t.Errorf("%d bytes of %s… were read as %+v", keep, text[:28], got)
			}
		}
	}
	encrypted := raw(t, insertOut)
	encrypted[4] |= 0x80
	if _, err := Parse(encrypted); !errors.Is(err, ErrEncrypted) {
		t.Errorf("an encrypted section gave %v, want ErrEncrypted", err)
	}
}

func FuzzParse(f *testing.F) {
	for _, text := range []string{insertOut, insertImmediate, insertCancel, nestedOut, signalCancel, bareSignal} {
		f.Add(raw(f, text))
	}
	f.Fuzz(func(t *testing.T, section []byte) {
		parsed, err := Parse(section)
		if err != nil {
			return
		}
		if parsed.PTS < 0 || parsed.PTS >= PTSWrap {
			t.Errorf("a splice time of %d is off the 33-bit clock", parsed.PTS)
		}
		for _, cue := range parsed.Cues {
			if cue.Duration < 0 {
				t.Errorf("a duration of %s", cue.Duration)
			}
		}
	})
}

var epoch = time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

// at builds a log: each cue is its section, when it was announced and where it
// splices, both in seconds.
type at struct {
	section           string
	announced, splice int
}

func logOf(t testing.TB, cues []at) []api.TimelineEvent {
	t.Helper()
	events := make([]api.TimelineEvent, 0, len(cues))
	for _, c := range cues {
		events = append(events, cueAt(t, c))
	}
	return events
}

func cueAt(t testing.TB, c at) api.SpliceCue {
	t.Helper()
	return api.SpliceCue{Section: raw(t, c.section), Announced: second(c.announced), Splice: second(c.splice)}
}

func second(n int) time.Time { return epoch.Add(time.Duration(n) * time.Second) }

// told is a break as a line: start, end, planned seconds and which cues it has.
func told(breaks []Break) string {
	lines := make([]string, 0, len(breaks))
	for _, b := range breaks {
		line := b.Start.Sub(epoch).String()
		if !b.End.IsZero() {
			line += "→" + b.End.Sub(epoch).String()
		}
		if b.Planned > 0 {
			line += "+" + b.Planned.String()
		}
		for _, has := range []struct {
			name    string
			section []byte
		}{{" out", b.Out}, {" in", b.In}, {" cmd", b.Command}, {" cancelled", b.Cancelled}} {
			if has.section != nil {
				line += has.name
			}
		}
		if b.First != b.ID {
			line += " moved"
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "; ")
}

func TestTheCuesOfALogAreItsBreaks(t *testing.T) {
	cases := []struct {
		name string
		cues []at
		now  int
		want string
	}{
		{"a break is paired by its event ID",
			[]at{{insertOut, 4, 10}, {insertIn, 34, 40}}, 60, "10s→40s+30s out in"},
		{"a cue is stated from the instant it was announced, before its splice point",
			[]at{{insertOut, 4, 10}, {insertIn, 34, 40}}, 4, "10s+30s out"},
		{"and not an instant earlier",
			[]at{{insertOut, 4, 10}}, 3, ""},
		{"a repeat says nothing new",
			[]at{{insertOut, 4, 10}, {insertOut, 5, 10}, {insertOut, 6, 10}}, 60, "10s+30s out"},
		{"an event ID used again after its splice point is a new break",
			[]at{{insertOut, 4, 10}, {insertOut, 604, 610}}, 700, "10s+30s out; 610s+30s out"},
		{"a splice point moved while it is ahead replaces the first",
			[]at{{insertOut, 4, 10}, {insertOut, 6, 12}}, 60, "12s+30s out moved"},
		{"a cancelled splice says so",
			[]at{{insertOut, 4, 10}, {insertCancel, 6, 6}}, 60, "10s+30s out cancelled"},
		{"an event ID used again after a cancellation is a new break",
			[]at{{insertOut, 4, 10}, {insertCancel, 6, 6}, {insertOut, 7, 12}}, 60, "10s+30s out cancelled; 12s+30s out"},
		{"a cancellation after the splice point is too late",
			[]at{{insertOut, 4, 10}, {insertCancel, 11, 11}}, 60, "10s+30s out"},
		{"a cancellation withdraws an in point still ahead and leaves the break",
			[]at{{insertOut, 4, 10}, {insertIn, 20, 30}, {insertCancel, 25, 25}}, 60, "10s+30s out"},
		{"a segmentation cancellation reaches its event ID, not the break around it",
			[]at{{nestedOut, 4, 10}, {signalCancel, 6, 6}}, 60, "10s+1m0s out; 10s+30s out cancelled"},
		{"each descriptor of a section is a break",
			[]at{{nestedOut, 4, 10}, {placementIn, 34, 40}}, 60, "10s+1m0s out; 10s→40s+30s out in"},
		{"an immediate cue repeated in its break says nothing new",
			[]at{{insertImmediate, 4, 4}, {insertImmediate, 5, 5}}, 60, "4s out"},
		{"an immediate cue after the in point is the next break",
			[]at{{insertImmediate, 4, 4}, {insertIn, 14, 20}, {insertImmediate, 60, 60}}, 90, "4s→20s out in; 1m0s out"},
		{"an in point nobody announced an out point for stands alone",
			[]at{{insertIn, 34, 40}}, 60, "40s→40s in"},
		{"a program start is a command",
			[]at{{programStart, 4, 10}}, 60, "10s cmd"},
		{"a splice_null is nothing",
			[]at{{spliceNull, 4, 4}}, 60, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := told(Breaks(logOf(t, c.cues), second(c.now))); got != strings.ReplaceAll(strings.ReplaceAll(c.want, "610s", "10m10s"), "60s", "1m0s") {
				t.Errorf("stated %q, want %q", got, c.want)
			}
		})
	}
}

// TestALostInPointDoesNotRunForEver: an out point with neither a duration nor an
// in point would otherwise be in every manifest from then on, one for each in
// point a feed ever lost.
func TestALostInPointDoesNotRunForEver(t *testing.T) {
	other := raw(t, insertImmediate)
	other[17] ^= 0x01 // the event ID's last byte
	events := append(logOf(t, []at{{insertImmediate, 4, 4}}),
		api.SpliceCue{Section: other, Announced: second(300), Splice: second(300)})

	breaks := Breaks(events, second(1000))
	if got, want := told(breaks), "4s→5m0s out; 5m0s out"; got != want {
		t.Fatalf("stated %q, want %q", got, want)
	}
	if breaks[0].within(second(900), time.Time{}) || !breaks[1].within(second(900), time.Time{}) {
		t.Error("a window past the second out point must hold that break alone")
	}
}

// TestTheSameCueOnEveryLegIsOneBreak: the legs of a ladder place one picture a
// rounding step apart, which is no moved splice point.
func TestTheSameCueOnEveryLegIsOneBreak(t *testing.T) {
	leg := func(section string, splice int, off time.Duration) api.SpliceCue {
		cue := cueAt(t, at{section, splice - 6, splice})
		cue.Splice = cue.Splice.Add(off)
		return cue
	}
	logged := []api.SpliceCue{leg(insertOut, 10, 0), leg(insertIn, 40, 0)}
	for _, cue := range []api.SpliceCue{leg(insertOut, 10, 4167), leg(insertOut, 10, -4*time.Millisecond)} {
		if Adds(logged[:1], cue) {
			t.Errorf("the out point %s from the first adds a row", cue.Splice.Sub(logged[0].Splice))
		}
	}
	if cue := leg(insertIn, 40, 4167); Adds(logged, cue) {
		t.Errorf("the in point %s from the first adds a row", cue.Splice.Sub(logged[1].Splice))
	}
	if cue := leg(insertOut, 10, 40*time.Millisecond); !Adds(logged[:1], cue) {
		t.Error("an out point moved by a frame at 25 fps adds no row")
	}
}

// TestAStartMovedPastItsReturnLosesIt: the return was announced for the old start,
// and kept, the break would end before it starts.
func TestAStartMovedPastItsReturnLosesIt(t *testing.T) {
	moved := func(to int) Break {
		breaks := Breaks(logOf(t, []at{{insertOut, 2, 20}, {insertIn, 3, 40}, {insertOut, 4, to}}), second(5))
		if len(breaks) != 1 {
			t.Fatalf("moved to %d s: %d breaks, want 1", to, len(breaks))
		}
		return breaks[0]
	}
	if b := moved(30); b.In == nil || !b.End.Equal(second(40)) {
		t.Errorf("a start moved to before its return lost it: end %s", b.End)
	}
	if b := moved(50); b.In != nil || !b.End.IsZero() {
		t.Errorf("a break starting at %s ends at %s", b.Start, b.End)
	}
}

func TestABreakIsStatedWhileAnyOfItIsInTheWindow(t *testing.T) {
	whole := Breaks(logOf(t, []at{{insertOut, 4, 10}, {insertIn, 34, 40}}), second(60))[0]
	cases := []struct {
		name     string
		from, to int
		want     bool
	}{
		{"ahead of the live edge", 0, 0, true},
		{"running over the window's start", 20, 0, true},
		{"over at the window's start, where its in point still is", 40, 0, true},
		{"over before the window", 41, 0, false},
		{"starting at a programme's end", 0, 10, false},
		{"starting inside a programme", 0, 11, true},
	}
	for _, c := range cases {
		to := time.Time{}
		if c.to > 0 {
			to = second(c.to)
		}
		if got := whole.within(second(c.from), to); got != c.want {
			t.Errorf("%s: %t, want %t", c.name, got, c.want)
		}
	}

	early := Breaks(logOf(t, []at{{insertOut, 4, 10}, {insertIn, 14, 20}}), second(60))[0]
	if !early.within(second(39), time.Time{}) || early.within(second(41), time.Time{}) {
		t.Error("a break that returned after 10 s of a planned 30 must be stated until the planned end, and no longer")
	}
}

func TestOnlyACueThatChangesAManifestAdds(t *testing.T) {
	var logged []api.SpliceCue
	for i, c := range []struct {
		cue  at
		want bool
	}{
		{at{spliceNull, 1, 1}, false},
		{at{insertCancel, 2, 2}, false},
		{at{insertOut, 4, 10}, true},
		{at{insertOut, 5, 10}, false},
		{at{insertIn, 34, 40}, true},
		{at{insertIn, 35, 40}, false},
		{at{insertCancel, 36, 36}, true},
		{at{insertCancel, 37, 37}, false},
	} {
		cue := cueAt(t, c.cue)
		if got := Adds(logged, cue); got != c.want {
			t.Errorf("cue %d adds: %t, want %t", i, got, c.want)
		}
		if c.want {
			logged = append(logged, cue)
		}
	}
}

// BenchmarkStated is a month of a channel with a break every four minutes, which a
// manifest request reads whole.
func BenchmarkStated(b *testing.B) {
	var cues []at
	for i := range 30 * 24 * 15 {
		cues = append(cues, at{insertOut, i*240 + 4, i*240 + 10}, at{insertIn, i*240 + 34, i*240 + 40})
	}
	events := logOf(b, cues)
	end := second(30 * 24 * 3600)
	in := api.ManifestInput{Events: events, NowMS: end.UnixMilli()}
	b.ReportAllocs()
	for b.Loop() {
		if got := len(Stated(in, end.Add(-time.Hour))); got != 15 {
			b.Fatalf("%d breaks in an hour, want 15", got)
		}
	}
}
