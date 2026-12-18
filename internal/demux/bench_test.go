package demux

import (
	"os"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/packager"
	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// What the media path allocates, per committed capture. Every byte of media
// passes through the demux and the packager once, so their allocation is a
// multiple of the channel's bitrate and is paid by the garbage collector for as
// long as the channel runs. B/op is the number to read: it is stable from run to
// run where ns/op is not.
//
//	go test ./internal/demux -run '^$' -bench . -benchtime 50x
//
// The demux benchmarks feed a capture's transport packets through a Session.
// BenchmarkPackageCapture pushes capture.ts's units, already on the grid, through
// a packager into a writer that keeps nothing, so the store's own copy of each
// chunk is not in it.
//
// Reference reading, Apple M4 Pro / Go 1.26 / mp4ff v0.59.0, for 6 s of 720p AVC
// with AAC (capture.ts, 0.87 MB of payload in 30 chunks) and 6 s of HEVC:
//
//	BenchmarkDemuxCapture       1.24 MB/op   3270 allocs/op
//	BenchmarkDemuxHEVCCapture   0.92 MB/op   1907 allocs/op
//	BenchmarkPackageCapture     0.17 MB/op    652 allocs/op

func BenchmarkDemuxCapture(b *testing.B) {
	benchmarkDemux(b, capturePath, TrackBinding{ID: videoTrack, Kind: KindVideo},
		TrackBinding{ID: audioTrack, Kind: KindAudio})
}

func BenchmarkDemuxHEVCCapture(b *testing.B) {
	benchmarkDemux(b, hevcCapturePath, TrackBinding{ID: videoTrack, Kind: KindVideo})
}

func benchmarkDemux(b *testing.B, path string, tracks ...TrackBinding) {
	packets := benchPackets(b, path)
	b.SetBytes(int64(len(packets) * PacketSize))
	b.ReportAllocs()
	var units []api.MediaUnit
	for b.Loop() {
		units = benchDemux(b, packets, tracks, units)
	}
}

func BenchmarkPackageCapture(b *testing.B) {
	placed, specs := benchPlacedUnits(b)
	var payload int64
	for _, gu := range placed {
		payload += int64(len(gu.Unit.Payload))
	}
	b.SetBytes(payload)
	b.ReportAllocs()
	for b.Loop() {
		media, err := packager.New(packager.Options{
			Writer: discardWriter{}, Tracks: specs, Clock: captureClock{at: codecCaptureEpoch},
		})
		if err != nil {
			b.Fatal(err)
		}
		for _, gu := range placed {
			if err := media.Push(gu); err != nil {
				b.Fatal(err)
			}
		}
		if err := media.Close(); err != nil {
			b.Fatal(err)
		}
	}
}

// benchPackets reads a capture as the transport packets a datagram carries.
func benchPackets(b *testing.B, path string) [][]byte {
	b.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		b.Fatal(err)
	}
	packets := make([][]byte, 0, len(raw)/PacketSize)
	for off := 0; off+PacketSize <= len(raw); off += PacketSize {
		packets = append(packets, raw[off:off+PacketSize])
	}
	return packets
}

// benchDemux runs one capture through a fresh Session, appending to units.
func benchDemux(b *testing.B, packets [][]byte, tracks []TrackBinding, units []api.MediaUnit) []api.MediaUnit {
	b.Helper()
	session, err := New(Options{Input: "bench", Tracks: tracks})
	if err != nil {
		b.Fatal(err)
	}
	units = units[:0]
	for _, pkt := range packets {
		if err := session.Feed(pkt, codecCaptureEpoch, &units); err != nil {
			b.Fatal(err)
		}
	}
	if err := session.Flush(&units); err != nil {
		b.Fatal(err)
	}
	return units
}

// benchPlacedUnits demuxes capture.ts and places it on the grid through the real
// anchoring stage, once, so that the packaging benchmark measures packaging.
func benchPlacedUnits(b *testing.B) ([]timing.GridUnit, []packager.TrackSpec) {
	b.Helper()
	units := benchDemux(b, benchPackets(b, capturePath), []TrackBinding{
		{ID: videoTrack, Kind: KindVideo}, {ID: audioTrack, Kind: KindAudio},
	}, nil)

	base := units[0].DTS
	var specs []packager.TrackSpec
	for i, unit := range units {
		units[i].ArrivalTS = codecCaptureEpoch.Add(time.Duration(unit.DTS-base) * time.Second / sourceTimescale)
		if unit.ParamSets == nil || len(specs) == 2 {
			continue
		}
		spec := packager.TrackSpec{ID: unit.TrackID, ParamSets: *unit.ParamSets,
			Kind: paramsets.KindVideo, Timescale: timing.VideoTimescale}
		if unit.TrackID == audioTrack {
			spec.Kind, spec.Timescale = paramsets.KindAudio, timing.AudioTimescale
		}
		specs = append(specs, spec)
	}

	in := make(chan api.MediaUnit)
	out, err := timing.Stage(b.Context(), in, timing.StageOptions{
		Classification:    api.ClassificationPolicy{JudgeFrames: 1},
		SegmentDuration:   2 * timing.VideoTimescale,
		Timescale:         timing.VideoTimescale,
		ChunkDuration:     500 * time.Millisecond,
		AvailabilityStart: timing.Epoch(),
		Tracks: map[api.TrackID]timing.Track{
			videoTrack: {Timescale: timing.VideoTimescale, Video: true},
			audioTrack: {Timescale: timing.AudioTimescale},
		},
	})
	if err != nil {
		b.Fatal(err)
	}
	go func() {
		defer close(in)
		for _, unit := range units {
			in <- unit
		}
	}()
	var placed []timing.GridUnit
	for gu := range out {
		placed = append(placed, gu)
	}
	return placed, specs
}

// discardWriter is an api.OutputWriter and api.SegmentWriter that keeps nothing.
type discardWriter struct{}

func (discardWriter) WriteInit(api.TrackID, int, []byte) error                     { return nil }
func (w discardWriter) BeginSegment(api.TrackID, int64) (api.SegmentWriter, error) { return w, nil }
func (discardWriter) StartInterval(api.IntervalBoundary) error                     { return nil }
func (discardWriter) RemoveSegment(api.TrackID, int64) error                       { return nil }
func (discardWriter) Manifest(api.Protocol, int64) ([]byte, string, error)         { return nil, "", nil }
func (discardWriter) Close() error                                                 { return nil }
func (discardWriter) Append([]byte) error                                          { return nil }
func (discardWriter) Complete() error                                              { return nil }
