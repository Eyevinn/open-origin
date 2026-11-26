package ingest

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"math"
	"math/big"
	"testing"
	"time"

	"github.com/Eyevinn/hls-m3u8/m3u8"
)

// FuzzHLSPlaylist is ING-12's native target for hls-pull's playlist parser
// (#1248, criterion 4): any bytes, read as a media playlist under a segment
// bound and as a master, must come back parsed or refused by name, never as a
// panic past guard, and a media playlist over the bound is refused before
// hls-m3u8 reads it.
func FuzzHLSPlaylist(f *testing.F) {
	f.Add([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:7\n#EXT-X-MAP:URI=\"init.mp4\"\n" +
		"#EXT-X-PROGRAM-DATE-TIME:2026-10-22T06:40:00.000Z\n#EXTINF:3.2,\n7.m4s\n"))
	f.Add([]byte("#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"a\",URI=\"a.m3u8\"\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=4000000,AUDIO=\"a\"\nv.m3u8\n#EXT-X-I-FRAME-STREAM-INF:URI=\"i.m3u8\"\n"))
	f.Add([]byte("#EXTM3U\n#EXTINF:,\n\n#EXT-X-PROGRAM-DATE-TIME:\nx\n"))
	f.Fuzz(func(t *testing.T, body []byte) {
		const limit = 8
		_, texts, err := parseMedia(body, limit, time.Second)
		if err != nil {
			if _, refused := RefusedReason(err); !refused {
				t.Fatalf("a media playlist came back neither parsed nor refused: %v", err)
			}
			if errors.Is(err, ErrSourcePanic) {
				t.Fatalf("the parser panicked: %v", err)
			}
		} else if len(texts) > limit {
			t.Fatalf("a playlist listing %d segments passed a bound of %d", len(texts), limit)
		}
		if segments := bytes.Count(body, []byte("\n")) + 1; segments <= limit {
			// Too few lines to hold more segments than the bound: the scan's
			// refusal cannot be the answer.
			if hasReason(err, RefusedPlaylistTooLarge) {
				t.Fatalf("%d lines refused as over a bound of %d segments", segments, limit)
			}
		}
		master, err := decodePlaylist(body, m3u8.MASTER)
		if err != nil {
			if _, refused := RefusedReason(err); !refused {
				t.Fatalf("a master came back neither parsed nor refused: %v", err)
			}
			return
		}
		_ = ladderOf(master.(*m3u8.MasterPlaylist))
	})
}

// FuzzHLSPullPlace is the PDT arithmetic's native target, which ADR-0015
// promises beside FuzzHLSPlaylist (#1335). It holds place to the stateless rule
// (behaviour 2, the user's decision of 2026-10-23 on #1314), not to a copy of
// its code: for any PDT, printed resolution, timescale and d, a segment is
// either refused pdt-off-grid, or placed so that its first unit starts at the
// PDT within R (the printed resolution plus one tick) and, on video, on a whole
// d. The oracle is exact rational arithmetic with a half-tick band around each
// boundary, where the code's rounding to whole ticks may fall either side: a
// PDT clearly on the grid must be placed and one clearly off it refused.
func FuzzHLSPullPlace(f *testing.F) {
	// SVT's shape: a millisecond PDT, d = 3.2 s, timescales 90000 and 48000.
	const base = 1761120000 // a multiple of 3.2 s
	for _, pick := range []uint8{0, 1} {
		for _, video := range []bool{true, false} {
			f.Add(int64(base), uint32(0), uint8(3), pick, video, uint16(3199), int64(0))             // on the grid
			f.Add(int64(base+3), uint32(200_000_000), uint8(3), pick, video, uint16(3199), int64(7)) // on the grid, with a fraction
			f.Add(int64(base+3), uint32(201_000_000), uint8(3), pick, video, uint16(3199), int64(0)) // 1 ms off: inside R
			f.Add(int64(base+1), uint32(600_000_000), uint8(3), pick, video, uint16(3199), int64(0)) // half a segment off
			f.Add(int64(base), uint32(5_000_000), uint8(3), pick, video, uint16(3199), int64(0))     // 5 ms off
		}
	}
	f.Add(int64(base), uint32(0), uint8(9), uint8(2), true, uint16(0), int64(0)) // 44100 Hz, d = 1 ms
	// 22 µs is 1.98 ticks off the grid at 90 kHz: just past R (0.09 + 1 ticks).
	f.Add(int64(base), uint32(22000), uint8(6), uint8(0), true, uint16(3199), int64(0))
	// 1 µs is 0.09 tick off a whole one: exactly the printed resolution, so placed.
	f.Add(int64(base), uint32(1000), uint8(6), uint8(0), false, uint16(3199), int64(0))
	// 10 µs off the grid at five digits (#1341 r2's N6): the seed that holds the
	// oracle's band edges on the committed corpus, not only under fuzzing.
	f.Add(int64(base+3), uint32(199990000), uint8(5), uint8(0), true, uint16(3199), int64(0))
	timescales := []int64{90000, 48000, 44100}
	f.Fuzz(func(t *testing.T, sec int64, nano uint32, digits, pick uint8, video bool, ms uint16, tfdt int64) {
		sec = (sec%4_000_000_000 + 4_000_000_000) % 4_000_000_000
		tfdt = (tfdt%1_000_000_000_000 + 1_000_000_000_000) % 1_000_000_000_000
		digits %= 10
		scale := timescales[int(pick)%len(timescales)]
		// A PDT text carries only its printed digits.
		unit := uint32(math.Pow10(9 - int(digits)))
		nano = nano % 1_000_000_000 / unit * unit
		segment := time.Duration(1+int(ms)%10000) * time.Millisecond

		follower := &follower{track: "v", s: &hlsSession{branch: &branch{
			options: CompositeOptions{SegmentDuration: segment, Timescale: 90000},
			input:   InputSpec{Name: "origin"},
			log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
			said:    map[string]bool{},
		}}}
		pdt := time.Unix(sec, int64(nano)).UTC()
		offset, err := follower.place(tfdt, scale, video, pulled{sequence: 1, pdt: pdt, pdtDigits: int(digits)})

		// The oracle, in exact rationals of a tick.
		exact := new(big.Rat).Add(new(big.Rat).SetInt64(sec), new(big.Rat).SetFrac64(int64(nano), 1_000_000_000))
		exact.Mul(exact, big.NewRat(scale, 1)) // the PDT in ticks
		printed := new(big.Rat).SetFrac(big.NewInt(scale), new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(digits)), nil))
		half := big.NewRat(1, 2)
		radius := new(big.Rat).Add(printed, big.NewRat(1, 1)) // R
		distance := func(x *big.Rat, whole int64) *big.Rat {
			d := new(big.Rat).Sub(x, new(big.Rat).SetInt64(whole))
			return d.Abs(d)
		}
		// Within a band of a limit the code's whole-tick rounding may go either way.
		classify := func(gap, limit, slack *big.Rat) (clearlyIn, clearlyOut bool) {
			return gap.Cmp(new(big.Rat).Sub(limit, slack)) <= 0, gap.Cmp(new(big.Rat).Add(limit, slack)) > 0
		}
		// d in this track's ticks, if it is whole.
		dTicks := new(big.Rat).Mul(new(big.Rat).SetFrac64(segment.Nanoseconds(), int64(time.Second)), big.NewRat(scale, 1))
		var d int64
		if dTicks.IsInt() {
			d = dTicks.Num().Int64()
		}

		mustPlace, mustRefuse := true, false
		whole := new(big.Int).Div(new(big.Int).Add(new(big.Int).Mul(exact.Num(), big.NewInt(2)), exact.Denom()),
			new(big.Int).Mul(exact.Denom(), big.NewInt(2))).Int64()
		in, out := classify(distance(exact, whole), printed, new(big.Rat)) // place's tick check is exact
		mustPlace, mustRefuse = mustPlace && in, mustRefuse || out
		if video {
			if d == 0 { // d is not a whole number of this track's ticks
				mustPlace, mustRefuse = false, true
			} else {
				q := new(big.Rat).Quo(exact, new(big.Rat).SetInt64(d))
				n := new(big.Int).Div(q.Num(), q.Denom()).Int64()
				gap := distance(exact, n*d)
				if next := distance(exact, (n+1)*d); next.Cmp(gap) < 0 {
					gap = next
				}
				in, out = classify(gap, radius, half)
				mustPlace, mustRefuse = mustPlace && in, mustRefuse || out
			}
		}

		if err != nil {
			if reason, refused := RefusedReason(err); !refused || reason != RefusedPDTOffGrid {
				t.Fatalf("a placement came back neither placed nor refused pdt-off-grid: %v", err)
			}
			if mustPlace {
				t.Fatalf("PDT %v (%d digits) at %d Hz, video=%v, d=%v is on the grid but was refused: %v",
					pdt, digits, scale, video, segment, err)
			}
			return
		}
		at := offset + tfdt // where the segment's first unit starts
		if mustRefuse {
			t.Fatalf("PDT %v (%d digits) at %d Hz, video=%v, d=%v is off the grid but was placed at %d",
				pdt, digits, scale, video, segment, at)
		}
		if !video && distance(exact, at).Cmp(half) > 0 {
			t.Fatalf("an audio segment placed at %d ticks, more than half a tick from its PDT %v", at, pdt)
		}
		if video && distance(exact, at).Cmp(new(big.Rat).Add(radius, half)) > 0 {
			t.Fatalf("PDT %v placed at %d ticks, further from it than R", pdt, at)
		}
		if video && at%d != 0 {
			t.Fatalf("a video segment placed at %d ticks, not on a whole d of %d", at, d)
		}
	})
}
