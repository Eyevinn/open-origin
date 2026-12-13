package config

import (
	"strings"
	"testing"
)

// A lossTimeout at or under the transport-stream demux's 1 s arrival-silence
// bound is refused on a channel with a UDP, RTP or SRT input, and only there
// (#2677 row 12): the demux marks a tear only after that silence, so a shorter
// loss timeout declares the input lost first. A CMAF-Ingest, Enhanced RTMP or
// hls-pull input never meets the clause, and its channel loads at 1 s.
func TestALossTimeoutAtTheArrivalSilenceBoundIsRefusedOnlyOnATransportStreamChannel(t *testing.T) {
	const (
		doors = `listeners: {srt: {host: "127.0.0.1", port: 6000}, rtmp: port: 1935, ` +
			`cmafIngest: {host: "127.0.0.1", port: 9000}}` + "\n"
		udp = `address: {transport: "udp", host: "239.0.0.1", port: 5000}
		tracks: [{name: "v1", kind: "video", bandwidth: 2_000_000, pid: 256}]`
	)
	for _, each := range []struct {
		transport, input, loss string
		refused                bool
	}{
		{"udp", udp, "1s", true},
		{"udp", udp, "500ms", true},
		{"udp", udp, "1001ms", false},
		{"rtp", `address: {transport: "rtp", host: "239.0.0.2", port: 5000}
		tracks: [{name: "v1", kind: "video", bandwidth: 2_000_000, pid: 256}]`, "1s", true},
		{"srt", `address: {transport: "srt", mode: "listener", streamid: "c/main"}
		tracks: [{name: "v1", kind: "video", bandwidth: 2_000_000, pid: 256}]`, "1s", true},
		{"cmaf-ingest", `address: {transport: "cmaf-ingest", path: "/live/c"}
		tracks: [{name: "v1", kind: "video", bandwidth: 2_000_000}]`, "1s", false},
		{"ertmp", `address: {transport: "ertmp", app: "live", streamKeyRef: env: "KEY"}
		tracks: [{name: "v1", kind: "video", bandwidth: 2_000_000}]`, "1s", false},
		{"hls-pull", `address: {transport: "hls-pull", url: "https://origin.example/live/master.m3u8"}
		tracks: [{name: "v1", kind: "video", bandwidth: 2_000_000, rendition: "720"}]`, "1s", false},
	} {
		t.Run(each.transport+" at "+each.loss, func(t *testing.T) {
			fields := fieldErrors(t, doors+`channels: c: {
	filler: lossTimeout: "`+each.loss+`"
	inputs: main: {
		`+each.input+`
	}
}`)
			got, refused := fields["channels.c.filler.lossTimeout"]
			switch {
			case refused != each.refused:
				t.Fatalf("lossTimeout %s on a %s input: refused = %t, want %t; the document's refusals: %v",
					each.loss, each.transport, refused, each.refused, fields)
			case !refused && len(fields) != 0:
				t.Errorf("lossTimeout %s on a %s input: want the document to load, got %v",
					each.loss, each.transport, fields)
			case refused && !strings.Contains(got, "must be longer than 1s"):
				t.Errorf("the refusal does not name the 1s bound: %q", got)
			}
		})
	}
}
