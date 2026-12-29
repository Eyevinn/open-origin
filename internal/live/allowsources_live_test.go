//go:build live

package live

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"testing"
)

// dev-826 (dev-732): a unicast UDP or RTP input with allowSources drops a
// datagram from any other address at the read. Without it, a second sender on
// the port put the channel on slate, cut its own picture into it, or left it
// down (dev-737) — measured live, 2026-10-06.
//
// The input binds every interface and names 127.0.0.1, where the harness's
// relay forwards the real encoder from. The injector sends from a second
// address of this host, colour bars of another coded size, so a picture of its
// own reaching the window would be a format change on the channel's tracks.
// The window carries only the real sender's picture when, across the
// injection and one position after it, the injector's datagrams were counted
// on the door's edge, ts-ingest under track="" (dev-827: ingest-demux is demux
// faults only, and the sweep holds it at zero), and nothing else moved: no
// format change, no filled
// position, no re-anchor, no channel restart, and every advertised position
// serves.
//
// The real encoder is on the sender axis; the injector is the harness's own
// ffmpeg, the one tool every run has, because it is the attacker and not the
// subject.

// allowSourcesInjection is how long the injector sends: ten positions, the
// span over which the measured run left the channel on slate or down.
const allowSourcesInjection = 10 * matrixSegment

func TestAnInputsAllowlistDropsAnInjectorFromAnotherAddress(t *testing.T) {
	t.Parallel()
	second, err := secondLocalAddress()
	if err != nil {
		t.Skipf("the injector needs a second source address on this host: %v", err)
	}
	for _, framing := range matrixFramings("udp") {
		cell := cellShape{transport: "udp", framing: framing}
		runCell(t, "udp-"+framing, cell, false, 1, func(t *testing.T, sender string) {
			r := startMatrix(t, scenarioSpec{Transport: "udp", Framing: framing,
				InputHost: "0.0.0.0", AllowSources: []string{"127.0.0.1"}}, sender)
			r.expectsDiscards("ts-ingest",
				"the injector's datagrams are refused at the read and counted on ts-ingest under track=\"\", which is this lane's subject")
			r.startFeed(defaultMatrixFeed())
			waitForLive(t, r.Harness, r.tracks()...)
			before := ladderTotals(mustScrape(t, r.Harness))

			injector := startProcess(t, "injector "+r.wire(), "ffmpeg", r.injectorArgs(second)...)
			r.WaitFor(allowSourcesInjection+2*matrixSegment, "the injector to send and finish", func() (bool, string, error) {
				return injector.hasExited(), processText(injector), nil
			})
			sent := processText(injector)
			if err := injector.exitStatus(); err != nil || !strings.Contains(sent, "progress=end") {
				t.Fatalf("the injector did not send its %s: %v\n%s", allowSourcesInjection, err, sent)
			}
			// One more position, so the last one the injection overlapped is
			// published and judged.
			r.WaitFor(4*matrixSegment, "a position published after the injection", func() (bool, string, error) {
				now := ladderTotals(mustScrape(t, r.Harness))
				return now.Produced > before.Produced+float64(allowSourcesInjection/matrixSegment),
					fmt.Sprintf("%+v", now), nil
			})
			after := ladderTotals(mustScrape(t, r.Harness))

			if after.Dropped <= before.Dropped {
				t.Errorf("ts-ingest counted %.0f allowlist drops across the injection, want the injector's datagrams: "+
					"none reached the socket, so this run tested nothing\ninjector:\n%s",
					after.Dropped-before.Dropped, sent)
			}
			for _, moved := range []struct {
				name          string
				before, after float64
			}{
				{"open_origin_format_changes_total", before.Formats, after.Formats},
				{"open_origin_segments_filled_total", before.Filled, after.Filled},
				{"open_origin_reanchors_total", before.Reanchors, after.Reanchors},
				{"open_origin_channel_restarts_total", before.Restarts, after.Restarts},
			} {
				if moved.after != moved.before {
					t.Errorf("%s moved %.0f -> %.0f while the injector sent from %s: its datagrams reached the channel",
						moved.name, moved.before, moved.after, second)
				}
			}
			if log := processText(r.node); strings.Contains(log, "the RTP sender on this input changed") {
				t.Errorf("the node followed a second RTP sender:\n%s", log)
			}
			positions, playlist, err := mediaPositions(r.Harness, r.video)
			if err != nil || len(positions) == 0 {
				t.Fatalf("listing the window: %v\n%s", err, playlist)
			}
			report, err := ProbeAvailability(t.Context(), r.public, positions)
			requireCompleteAvailability(t, "allowSources "+r.wire(), positions, report, err)

			dir := r.persistReport("allow-sources-"+framing, map[string]any{
				"sender": sender, "injector": second, "before": before, "after": after, "positions": len(positions),
			})
			t.Logf("%s: %.0f datagrams from %s dropped at the read over %s; nothing else moved; evidence in %s",
				r.wire(), after.Dropped-before.Dropped, second, allowSourcesInjection, dir)
			r.Close()
		})
	}
}

// injectorArgs is a second encoder on the arm's framing, aimed at the input's
// port on the second address and sending from it: another coded size, so its
// picture is a format change if it lands.
func (r *matrixRun) injectorArgs(second string) []string {
	args := []string{"-hide_banner", "-loglevel", "error", "-re",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=25",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-map", "0:v", "-map", "1:a", "-pix_fmt", "yuv420p"}
	args = append(args, r.videoEncoder()...)
	args = append(args, "-g", "50", "-c:a", "aac", "-b:a", "128k", "-ac", "1",
		"-t", strconv.FormatFloat(allowSourcesInjection.Seconds(), 'f', -1, 64))
	target := net.JoinHostPort(second, strconv.Itoa(r.ports.Hi))
	if r.framing == "rtp" {
		return append(args, "-f", "rtp_mpegts",
			fmt.Sprintf("rtp://%s?pkt_size=1328&localaddr=%s", target, second), "-progress", "pipe:1", "-nostats")
	}
	return append(args, "-f", "mpegts",
		fmt.Sprintf("udp://%s?pkt_size=1316&localaddr=%s", target, second), "-progress", "pipe:1", "-nostats")
}

// ladderSeries is the counters the lane compares, summed over the ladder
// channel's series. Exported for the persisted report.
type ladderSeries struct {
	Produced, Dropped, Formats, Filled, Reanchors, Restarts float64
}

func ladderTotals(body []byte) ladderSeries {
	values := ParseMetrics(body)
	sum := func(name, filter string) float64 {
		var total float64
		for key, value := range values {
			if strings.HasPrefix(key, name+"{") && strings.Contains(key, `channel="ladder"`) &&
				strings.Contains(key, filter) {
				total += value
			}
		}
		return total
	}
	return ladderSeries{
		Produced:  sum("open_origin_segments_produced_total", `track="v720"`),
		Dropped:   sum("open_origin_dropped_units_total", `edge="ts-ingest",track=""`),
		Formats:   sum("open_origin_format_changes_total", ""),
		Filled:    sum("open_origin_segments_filled_total", ""),
		Reanchors: sum("open_origin_reanchors_total", ""),
		Restarts:  sum("open_origin_channel_restarts_total", ""),
	}
}

// secondLocalAddress is an IPv4 address of this host other than 127.0.0.1,
// for the injector to send from: the first non-loopback one on an interface
// that is up, or on Linux 127.0.0.2, which every loopback there answers.
func secondLocalAddress() (string, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return "", err
	}
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addresses, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, address := range addresses {
			if prefix, ok := address.(*net.IPNet); ok {
				if ip := prefix.IP.To4(); ip != nil && !ip.IsLinkLocalUnicast() {
					return ip.String(), nil
				}
			}
		}
	}
	if probe, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 2)}); err == nil {
		_ = probe.Close()
		return "127.0.0.2", nil
	}
	return "", fmt.Errorf("no up interface has a non-loopback IPv4 address, and 127.0.0.2 does not bind")
}
