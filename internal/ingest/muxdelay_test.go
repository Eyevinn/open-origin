package ingest

import (
	"context"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"testing"
	"time"

	srt "github.com/datarhei/gosrt"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestEachVideoFramesMuxDelayReachesTheReporterUnderItsInput is MON-17's wire
// (dev-1662): the demux keeps what it measured and takes no reporter, so a sample
// reaches monitoring only if the branch drains the session after each datagram.
// The committed capture, fed as a muxer would send it, reports one delay per
// video frame it opens, under the input's name, each where the demux's own test
// measured the capture: above 0.60 s and at most 0.75 s.
func TestEachVideoFramesMuxDelayReachesTheReporterUnderItsInput(t *testing.T) {
	reporter := &recordingReporter{}
	b := &branch{
		input: InputSpec{
			Name:    "main",
			Address: Address{Transport: TransportUDP},
			Tracks: []demux.TrackBinding{
				{ID: videoTrack, Kind: demux.KindVideo},
				{ID: audioTrack, Kind: demux.KindAudio},
			},
		},
		report:                report{to: reporter},
		log:                   slog.New(slog.DiscardHandler),
		said:                  map[string]bool{},
		reportedFormatChanges: map[api.TrackID]int{},
	}
	session, err := demux.New(demux.Options{Input: b.input.Name, Tracks: b.input.Tracks})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}

	var units []api.MediaUnit
	for _, datagram := range captureDatagrams(t) {
		b.demuxDatagram(session, datagram, time.Unix(0, 0).UTC(), &units)
	}

	got := reporter.muxDelays[b.input.Name]
	if len(reporter.muxDelays) != 1 || len(got) == 0 {
		t.Fatalf("mux delays reported per input: %v, want samples under %q alone", reporter.muxDelays, b.input.Name)
	}
	// Every video unit out was opened by a PES start the session measured, and
	// the frame still open at the end was measured too.
	video := 0
	for _, unit := range units {
		if unit.TrackID == videoTrack {
			video++
		}
	}
	if len(got) != video+1 {
		t.Errorf("reported %d mux delays for %d video units out and one still open, want one per frame",
			len(got), video)
	}
	for i, delay := range got {
		if delay <= 600*time.Millisecond || delay > 750*time.Millisecond {
			t.Errorf("mux delay %d is %v, outside the capture's (0.60 s, 0.75 s]", i, delay)
		}
	}
}

// TestAnRTPAndAnSRTInputEachReportTheMuxDelayUnderItsName is MON-17's family
// on the two transports the test above does not dial (dev-2242). Neither has a mux
// delay wire of its own: dialRTP and dialSRT each hand their reader to
// b.tsSession, whose produce drains the session after each datagram, as UDP's
// does. So each arm is the real dial over loopback, the capture's first
// sentDatagrams sent through it, and every sample a bare demux session measures
// on those bytes reported under the input's name, in order: what it guards is
// that each transport reaches the shared session.
func TestAnRTPAndAnSRTInputEachReportTheMuxDelayUnderItsName(t *testing.T) {
	datagrams := captureDatagrams(t)[:sentDatagrams]

	t.Run("rtp", func(t *testing.T) {
		recorder := &recordingReporter{}
		b := newBranch(CompositeOptions{Clock: timing.NewScriptedClock(epoch), Edge: edge, Report: recorder},
			InputSpec{
				Name:    "main",
				Address: Address{Transport: TransportRTP, Host: "127.0.0.1", Port: freePort(t)},
				Tracks: []demux.TrackBinding{
					{ID: videoTrack, Kind: demux.KindVideo},
					{ID: audioTrack, Kind: demux.KindAudio},
				},
			}, slog.New(slog.DiscardHandler), dialRTP)
		ctx, cancel := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
		defer cancel()
		open, err := dialRTP(ctx, b)
		if err != nil {
			t.Fatalf("dialling RTP: %v", err)
		}
		defer func() { _ = open.close() }()

		sender, err := net.Dial("udp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(b.input.Address.Port)))
		if err != nil {
			t.Fatalf("dialling the input: %v", err)
		}
		defer func() { _ = sender.Close() }()
		// Sent one at a time, each just before it is read: the kernel drops what a
		// burst puts past a small receive buffer, and RTP does not send it again.
		send := func(i int) error {
			_, err := sender.Write(rtpDatagram(uint16(i), datagrams[i]))
			return err
		}
		assertTheMuxDelaysOfReported(ctx, t, b, open, recorder, datagrams, send)
	})

	t.Run("srt", func(t *testing.T) {
		recorder := &recordingReporter{}
		b := callerBranch(sendingPeer(t, datagrams), 0, recorder)
		ctx, cancel := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
		defer cancel()
		open, err := dialSRT(ctx, b)
		if err != nil {
			t.Fatalf("dialling SRT: %v", err)
		}
		defer func() { _ = open.close() }()
		sent := func(int) error { return nil } // sendingPeer sends them all
		assertTheMuxDelaysOfReported(ctx, t, b, open, recorder, datagrams, sent)
	})
}

// assertTheMuxDelaysOfReported calls send with each datagram's index and then runs
// open once, which reads one, and says whether b's input reported every mux delay a
// bare demux session measures on datagrams, in order, under its name alone.
func assertTheMuxDelaysOfReported(
	ctx context.Context, t *testing.T, b *branch, open session, recorder *recordingReporter, datagrams [][]byte,
	send func(i int) error,
) {
	t.Helper()
	want := muxDelaysMeasuredOn(t, b.input, datagrams)
	if len(want) == 0 {
		t.Fatal("the datagrams sent hold no measured video frame, so nothing here is tested")
	}
	var units []api.MediaUnit
	for read := range datagrams {
		if err := send(read); err != nil {
			t.Fatalf("sending datagram %d of %d: %v", read+1, len(datagrams), err)
		}
		units = units[:0]
		if err := open.produce(ctx, &units); err != nil || ctx.Err() != nil {
			t.Fatalf("after %d of the %d datagrams sent, the session stopped: %v", read, len(datagrams), err)
		}
	}
	recorder.mu.Lock()
	got, inputs := recorder.muxDelays[b.input.Name], len(recorder.muxDelays)
	recorder.mu.Unlock()
	if !slices.Equal(got, want) || inputs > 1 {
		t.Errorf("mux delays reported under %q (of %d inputs reporting) are not those the demux measures on the bytes sent:\n got %v\nwant %v",
			b.input.Name, inputs, got, want)
	}
}

// muxDelaysMeasuredOn is every mux delay a demux session for input measures on
// datagrams, fed at one instant as a scripted clock stamps them.
func muxDelaysMeasuredOn(t *testing.T, input InputSpec, datagrams [][]byte) []time.Duration {
	t.Helper()
	session, err := demux.New(demux.Options{Input: input.Name, Tracks: input.Tracks})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	var units []api.MediaUnit
	for _, datagram := range datagrams {
		for off := 0; off < len(datagram); off += demux.PacketSize {
			_ = session.Feed(datagram[off:off+demux.PacketSize], epoch, &units)
		}
	}
	return session.MuxDelays(nil)
}

// sendingPeer is an SRT listener that writes datagrams, one message each, to
// every connection it accepts.
func sendingPeer(t *testing.T, datagrams [][]byte) int {
	t.Helper()

	listener, err := srt.Listen("srt", "127.0.0.1:0", srt.DefaultConfig())
	if err != nil {
		t.Fatalf("binding the sending peer: %v", err)
	}
	t.Cleanup(listener.Close)
	go func() {
		for {
			request, err := listener.Accept2()
			if err != nil {
				return
			}
			// The connection is closed by listener.Close at cleanup.
			conn, err := request.Accept()
			if err != nil {
				continue
			}
			go func() {
				for _, datagram := range datagrams {
					if _, err := conn.Write(datagram); err != nil {
						return
					}
				}
			}()
		}
	}()
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	number, _ := strconv.Atoi(port)
	return number
}
