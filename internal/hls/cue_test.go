package hls

import (
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// Sections built by TSDuck 3.46: a 30 s break out of the network, its return, its
// cancellation, one time_signal that starts a 60 s break and the 30 s placement in
// it, one that ends that placement and starts the next, and a program start, which
// is neither end of a break.
const (
	cueOut    = "FC302500000000000000FFF01405000012347FEFFE000DBBA0FE002932E0000100000000FEF4F623"
	cueIn     = "FC302000000000000000FFF00F05000012347F4FFE0036EE8000010000000042BAAD92"
	cueCancel = "FC301600000000000000FFF0050500001234FF00001945FF60"
	cueNested = "FC305700000000000000FFF00506FE000DBBA00041021443554549000000077FFF00005265C00000220101022943" +
		"554549000000087FFF00002932E00F1368747470733A2F2F612E6578616D706C652F3134010100006C7C2470"
	cueNext = "FC303F00000000000000FFF00506FE0036EE800029020F43554549000000087FBF00003501010216435545490000" +
		"00097FFF00001499700000340101000082BB2203"
	cueStart = "FC302700000000000000FFF00506FE000DBBA00011020F43554549000000097FBF0000100101018030DC"
)

// withCue logs a cue announced and splicing that long after renderEpoch.
func withCue(t *testing.T, in api.ManifestInput, section string, announced, splice time.Duration) api.ManifestInput {
	t.Helper()
	raw, err := hex.DecodeString(section)
	if err != nil {
		t.Fatalf("the test's own section is not hex: %v", err)
	}
	in.Events = append(in.Events[:len(in.Events):len(in.Events)],
		api.SpliceCue{Section: raw, Announced: renderEpoch.Add(announced), Splice: renderEpoch.Add(splice)})
	return in
}

// placed is a playlist's date ranges, each with the segment that follows it, or
// "end" after the last.
func placed(body string) []string {
	var ranges []string
	lines := strings.Split(body, "\n")
	for i, line := range lines {
		if !strings.HasPrefix(line, "#EXT-X-DATERANGE:") {
			continue
		}
		before := "end"
		for _, later := range lines[i+1:] {
			if later != "" && !strings.HasPrefix(later, "#") {
				before = later[strings.LastIndex(later, "/")+1:]
				break
			}
		}
		ranges = append(ranges, before+" "+strings.TrimPrefix(line, "#EXT-X-DATERANGE:"))
	}
	return ranges
}

func assertPlaced(t *testing.T, body string, want ...string) {
	t.Helper()
	if got := strings.Join(placed(body), "\n"); got != strings.Join(want, "\n") {
		t.Errorf("the playlist states\n%s\nwant\n%s\nin\n%s", got, strings.Join(want, "\n"), body)
	}
}

func TestABreakIsADateRange(t *testing.T) {
	const second = time.Second
	at := func(after time.Duration) string { return renderEpoch.Add(after).UTC().Format(time.RFC3339Nano) }
	segment := func(n int) string { return decimal(int(firstSegment)+n) + ".m4s" }
	id := func(start time.Duration) string {
		return `ID="splice-00001234-insert-` + decimal(int(renderEpoch.Add(start).UnixMilli())) + `"`
	}
	const planned = ",PLANNED-DURATION=30.000,SCTE35-OUT=0x" + cueOut
	in := oneTrack(renderEpoch.Add(6*second), "v720")

	t.Run("announced ahead of the live edge", func(t *testing.T) {
		assertPlaced(t, mustRender(t, withCue(t, in, cueOut, second, 10*second)),
			"end "+id(10*second)+`,START-DATE="`+at(10*second)+`"`+planned)
	})
	t.Run("on a segment boundary it stands before that segment", func(t *testing.T) {
		assertPlaced(t, mustRender(t, withCue(t, in, cueOut, second, 2*second)),
			segment(1)+" "+id(2*second)+`,START-DATE="`+at(2*second)+`"`+planned)
	})
	t.Run("inside a segment it stands before the one that holds it, at its own time", func(t *testing.T) {
		assertPlaced(t, mustRender(t, withCue(t, in, cueOut, second, 2400*time.Millisecond)),
			segment(1)+" "+id(2400*time.Millisecond)+`,START-DATE="`+at(2400*time.Millisecond)+`"`+planned)
	})
	t.Run("the return adds to the range and changes nothing in it", func(t *testing.T) {
		both := withCue(t, withCue(t, in, cueOut, second, 2*second), cueIn, 3*second, 4*second)
		assertPlaced(t, mustRender(t, both),
			segment(1)+" "+id(2*second)+`,START-DATE="`+at(2*second)+`"`+planned,
			segment(2)+" "+id(2*second)+`,START-DATE="`+at(2*second)+`",DURATION=2.000,SCTE35-IN=0x`+cueIn)
	})
	t.Run("a break running over the playlist's start is still stated", func(t *testing.T) {
		later := oneTrack(renderEpoch.Add(20*second), "v720")
		later.Window.From = renderEpoch.Add(10 * second)
		body := mustRender(t, withCue(t, later, cueOut, second, 2*second))
		if got := placed(body); len(got) != 1 || !strings.Contains(got[0], id(2*second)) {
			t.Errorf("the playlist states %q, want the running break", got)
		}
	})
	t.Run("a finished break leaves with its media", func(t *testing.T) {
		later := oneTrack(renderEpoch.Add(60*second), "v720")
		later.Window.From = renderEpoch.Add(40 * second)
		assertPlaced(t, mustRender(t, withCue(t, withCue(t, later, cueOut, second, 2*second), cueIn, 3*second, 4*second)))
	})
	t.Run("a cancelled splice is not stated", func(t *testing.T) {
		assertPlaced(t, mustRender(t, withCue(t, withCue(t, in, cueOut, second, 10*second), cueCancel, 2*second, 2*second)))
	})
	t.Run("each descriptor of a section is a range of its own, with the whole section", func(t *testing.T) {
		named := func(event, kind string, start time.Duration) string {
			return `ID="splice-` + event + "-" + kind + "-" + decimal(int(renderEpoch.Add(start).UnixMilli())) +
				`",START-DATE="` + at(start) + `"`
		}
		both := withCue(t, withCue(t, in, cueNested, 0, 2*second), cueNext, second, 4*second)
		assertPlaced(t, mustRender(t, both),
			segment(1)+" "+named("00000007", "22", 2*second)+",PLANNED-DURATION=60.000,SCTE35-OUT=0x"+cueNested,
			segment(1)+" "+named("00000008", "34", 2*second)+",PLANNED-DURATION=30.000,SCTE35-OUT=0x"+cueNested,
			segment(2)+" "+named("00000008", "34", 2*second)+",DURATION=2.000,SCTE35-IN=0x"+cueNext,
			segment(2)+" "+named("00000009", "34", 4*second)+",PLANNED-DURATION=15.000,SCTE35-OUT=0x"+cueNext)
	})
	t.Run("a cue that is no break is a command", func(t *testing.T) {
		assertPlaced(t, mustRender(t, withCue(t, in, cueStart, second, 4*second)),
			segment(2)+` ID="splice-00000009-10-`+decimal(int(renderEpoch.Add(4*second).UnixMilli()))+
				`",START-DATE="`+at(4*second)+`",SCTE35-CMD=0x`+cueStart)
	})
	t.Run("a cue announced after the view instant is not known yet", func(t *testing.T) {
		assertPlaced(t, mustRender(t, withCue(t, in, cueOut, 7*second, 10*second)))
	})
}
