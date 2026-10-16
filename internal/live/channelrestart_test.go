package live

import (
	"strings"
	"testing"
	"time"
)

// encoderReturn reads a restarted channel's node log for when its successor
// took the encoder back, at or after since, and for how many no-init refusals
// the successor answered to the encoder the restart let go: those logged before
// letGo, when that encoder was still running and the return was not.
//
// On every door but CMAF-Ingest the return is the successor's bind. On
// CMAF-Ingest any POST binds the successor, the let-go encoder's next one
// included when the restart lands between two of its uploads, and the successor
// refuses that one for want of its track's header (412, §5.3 item 5c; the
// runbook's `edge="cmaf-ingest"` row). So the return there is the first upload
// the successor accepted, which is a header, since it accepts no fragment before
// one (#1087).
func encoderReturn(log, transport string, since, letGo time.Time) (returned time.Time, strays int, ok bool) {
	marker := "bound the input"
	if transport == "cmaf-ingest" {
		marker = "a cmaf-ingest track declared its format"
	}
	since, letGo = since.Truncate(time.Millisecond), letGo.Truncate(time.Millisecond)
	for line := range strings.SplitSeq(log, "\n") {
		stamp, found := strings.CutPrefix(line, "time=")
		if !found {
			continue
		}
		stamp, _, _ = strings.Cut(stamp, " ")
		at, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil || at.Before(since) {
			continue
		}
		if !ok && strings.Contains(line, marker) {
			returned, ok = at, true
		}
		if at.Before(letGo) && strings.Contains(line, `msg="a cmaf-ingest request was refused"`) &&
			strings.Contains(line, " reason=no-init ") {
			strays++
		}
	}
	return returned, strays, ok
}

// The node log of gate 513d586e's red per-fragment run (#1087): the reload
// landed between two of ffmpeg's uploads, whose next reached the successor 2 ms
// after the rebuild, bound it and was refused for want of its header; ffmpeg ran
// on until its next write failed at 30.061, and the relaunched one's headers
// were accepted from 30.639 on the session the stray POST had bound.
const strayUploadLog = `time=2026-10-15T13:28:26.022Z level=INFO msg="channels reconciled" channels=1 rebuilt=1 updated=0 untouched=0
time=2026-10-15T13:28:26.022Z level=INFO msg="waiting for a cmaf-ingest POST" channel=ladder input=hi address=cmaf-ingest:///live/ladder path=/live/ladder
time=2026-10-15T13:28:26.024Z level=INFO msg="bound the input" channel=ladder input=hi address=cmaf-ingest:///live/ladder
time=2026-10-15T13:28:26.024Z level=INFO msg="channel trace" at=2026-10-15T13:28:26Z channel=ladder kind=source detail=connected
time=2026-10-15T13:28:26.024Z level=WARN msg="a cmaf-ingest request was refused" door=cmafIngest transport=cmaf-ingest reason=no-init status=412 path=/live/ladder/stream1 peer=127.0.0.1 detail="a fragment arrived for a track whose CMAF header has not"
time=2026-10-15T13:28:30.639Z level=INFO msg="a cmaf-ingest track declared its format" channel=ladder input=hi address=cmaf-ingest:///live/ladder track=stream0 timescale=12800 codec=avc grid=0
time=2026-10-15T13:28:30.718Z level=INFO msg="a cmaf-ingest track declared its format" channel=ladder input=hi address=cmaf-ingest:///live/ladder track=stream1 timescale=48000 codec=aac grid=0
`

func TestARestartedCMAFIngestChannelsReturnIsItsEncodersFirstAcceptedUpload(t *testing.T) {
	at := func(stamp string) time.Time {
		parsed, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	reload, letGo := at("2026-10-15T13:28:26.021Z"), at("2026-10-15T13:28:30.061169Z")

	returned, strays, ok := encoderReturn(strayUploadLog, "cmaf-ingest", reload, letGo)
	if want := at("2026-10-15T13:28:30.639Z"); !ok || !returned.Equal(want) {
		t.Errorf("the return read as %s (found: %t), want the first header the successor accepted at %s, "+
			"not the let-go encoder's refused upload", returned.Format(time.RFC3339Nano), ok, want.Format(time.RFC3339Nano))
	}
	if strays != 1 {
		t.Errorf("%d no-init refusal(s) read as answered to the let-go encoder, want the 1 logged before it was let go", strays)
	}

	// A no-init refusal after the let-go is the returning encoder's own
	// fragment ahead of its header, and is not excused.
	if _, strays, _ := encoderReturn(strayUploadLog, "cmaf-ingest", reload, at("2026-10-15T13:28:26.000Z")); strays != 0 {
		t.Errorf("%d refusal(s) logged after the let-go read as the let-go encoder's", strays)
	}

	// Any other door's return is its bind.
	if returned, _, ok := encoderReturn(strayUploadLog, "srt", reload, letGo); !ok ||
		!returned.Equal(at("2026-10-15T13:28:26.024Z")) {
		t.Errorf("an srt return read as %s (found: %t), want its bind", returned.Format(time.RFC3339Nano), ok)
	}
}
