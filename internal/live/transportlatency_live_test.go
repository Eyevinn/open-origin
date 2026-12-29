//go:build live

package live

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestTransportLatencyIsExportedWhereTheTransportCarriesIt is MON-17's
// transport latency on a running node (dev-1663), one arm per transport that
// carries it and one per transport that can but was not asked to:
//
//   - SRT exports the connection's round trip and its receiver's drop and loss
//     counters, read at the scrape, and no one-way latency.
//   - RTP with its RTCP on the media port (ffmpeg's rtcpport) exports arrival
//     less the sender report's NTP time under source rtcp-sr; with RFC 3550's
//     default port above, it exports nothing.
//   - CMAF-Ingest with ffmpeg's prft (write_prft, which ffmpeg's dash muxer
//     writes only with both a utc_timing_url and -streaming 1, the latter set
//     by the CMAF base feed) exports arrival less the prft's NTP time under
//     source prft; without it, nothing.
//
// The sender is ffmpeg on every arm: the stamps are its options. Sender and
// node share this host's clock, so a reading at or above one segment of the
// grid is a units or epoch mistake, not a transit.
func TestTransportLatencyIsExportedWhereTheTransportCarriesIt(t *testing.T) {
	t.Parallel()
	for _, arm := range []struct {
		name, transport, framing string
		stamped                  bool
		want                     []string // the families that must hold a reading in (0, matrixSegment)
		counters                 []string // the families that must be exported
		absent                   string   // the family that must not be exported
	}{
		{name: "srt", transport: "srt",
			want:     []string{"open_origin_ingest_srt_rtt_seconds"},
			counters: []string{"open_origin_ingest_srt_recv_dropped_total", "open_origin_ingest_srt_recv_lost_total"},
			absent:   "open_origin_ingest_oneway_latency_seconds"},
		{name: "udp-rtp-sr", transport: "udp", framing: "rtp", stamped: true,
			want: []string{`open_origin_ingest_oneway_latency_seconds{source="rtcp-sr"}`}},
		{name: "udp-rtp", transport: "udp", framing: "rtp",
			absent: "open_origin_ingest_oneway_latency_seconds"},
		{name: "cmaf-ingest-prft", transport: "cmaf-ingest", stamped: true,
			want: []string{`open_origin_ingest_oneway_latency_seconds{source="prft"}`}},
		{name: "cmaf-ingest", transport: "cmaf-ingest",
			absent: "open_origin_ingest_oneway_latency_seconds"},
	} {
		t.Run(arm.name, func(t *testing.T) {
			t.Parallel()
			r := startMatrix(t, scenarioSpec{Transport: arm.transport, Framing: arm.framing}, "ffmpeg")
			args := r.feedArgs(defaultMatrixFeed())
			if arm.stamped {
				args = stampedFeedArgs(r, args)
			}
			r.waitForDoor()
			r.feed = startProcess(t, "ffmpeg "+r.wire(), "ffmpeg", args...)
			r.WaitFor(60*time.Second, r.wire()+" feed progress", func() (bool, string, error) {
				log := processText(r.feed)
				return strings.Contains(log, "frame="), log, nil
			})
			waitForLive(t, r.Harness, r.tracks()...)

			// Two segments past LIVE, and up to 20 s more: ffmpeg writes a prft
			// before every fragment but sends an RTCP sender report with its
			// first packet and then about every 5 s, so an absent family has
			// had its chance.
			settled := time.Now().Add(2 * matrixSegment)
			r.WaitFor(20*time.Second, "each reading in (0, "+matrixSegment.String()+")", func() (bool, string, error) {
				body := mustScrape(t, r.Harness)
				values := ParseMetrics(body)
				ready := time.Now().After(settled)
				for _, family := range arm.want {
					readings := readingsOf(values, family)
					ready = ready && len(readings) > 0
					for _, v := range readings {
						ready = ready && v > 0 && v < matrixSegment.Seconds()
					}
				}
				for _, family := range arm.counters {
					ready = ready && len(readingsOf(values, family)) > 0
				}
				return ready, string(body), nil
			})
			if arm.absent != "" {
				if readings := readingsOf(ParseMetrics(mustScrape(t, r.Harness)), arm.absent); len(readings) > 0 {
					t.Errorf("%s exports %s %v, want none: the sender sent no clock", arm.name, arm.absent, readings)
				}
			}
			r.Close()
		})
	}
}

// stampedFeedArgs asks ffmpeg to send its wall clock: on RTP, its RTCP on the
// media port (RFC 5761) instead of the port above; on the DASH muxer, a prft
// per fragment, which it writes only beside a UTCTiming URL that it puts in
// the manifest and never fetches, and only with -streaming 1, which this
// function does not add: the CMAF base feed already sets it
// (harness_live_test.go, matrix_live_test.go).
func stampedFeedArgs(r *matrixRun, args []string) []string {
	r.t.Helper()
	at := slices.Index(args, "-progress") - 1 // the output URL
	switch {
	case r.framing == "rtp":
		args[at] += fmt.Sprintf("&rtcpport=%d", r.ports.RelayHi)
	case r.transport == "cmaf-ingest":
		args = slices.Insert(args, at, "-write_prft", "1", "-utc_timing_url", "http://127.0.0.1/utc")
	default:
		r.t.Fatalf("no sender clock to ask for on %s", r.wire())
	}
	return args
}

// readingsOf is every value of family in values, whatever its labels; a
// family written with labels, {source="prft"}, keeps the values carrying them.
func readingsOf(values map[string]float64, family string) []float64 {
	name, want, _ := strings.Cut(family, "{")
	want = strings.TrimSuffix(want, "}")
	var readings []float64
	for key, v := range values {
		if strings.HasPrefix(key, name+"{") && strings.Contains(key, want) {
			readings = append(readings, v)
		}
	}
	return readings
}
