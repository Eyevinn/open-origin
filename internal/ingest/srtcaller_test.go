package ingest

import (
	"context"
	"errors"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	srt "github.com/datarhei/gosrt"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
)

// dev-272: what an SRT caller says about a peer that rejected it, and what either
// mode says about the latency its connection negotiated.

// dialRejectionReasons is the closed vocabulary of
// open_origin_ingest_dial_rejections_total's reason label.
var dialRejectionReasons = []string{
	RejectedEncryption, RejectedPassphrase, RejectedRefused, RejectedHandshake,
	RejectedResource, RejectedBusy, RejectedIncompatible, RejectedPeerError, RejectedOther,
}

// TestEveryRejectCodeMapsToAReasonInAClosedSet is MON-12 over the label: every
// code a peer can send, named or not, lands on one of nine values this file
// declares, so no peer can mint a series.
func TestEveryRejectCodeMapsToAReasonInAClosedSet(t *testing.T) {
	t.Parallel()

	for code := range srt.RejectionReason(5000) {
		if reason := describeRejection(code).reason; !slices.Contains(dialRejectionReasons, reason) {
			t.Fatalf("code %d maps to %q, which is not in the declared vocabulary", code, reason)
		}
	}

	// The two the issue was filed on, and the gosrt text they arrive in.
	for text, want := range map[string]struct {
		code   srt.RejectionReason
		reason string
	}{
		"connection rejected: REJECT (vj)":   {srt.REJ_UNSECURE, RejectedEncryption},
		"connection rejected: REJECT (vi)":   {srt.REJ_BADSECRET, RejectedPassphrase},
		"connection rejected: REJECT (1bs)":  {srt.REJX_NOTFOUND, RejectedResource},
		"connection rejected: REJECT (2000)": {2 * 32 * 32 * 32, RejectedOther},
	} {
		code, rejected := dialRejection(errors.New(text))
		if !rejected || code != want.code {
			t.Errorf("dialRejection(%q) = %d, %v, want %d", text, code, rejected, want.code)
			continue
		}
		if got := describeRejection(code).reason; got != want.reason {
			t.Errorf("%q reads as %q, want %q", text, got, want.reason)
		}
	}

	// A dial that failed some other way is not a rejection.
	for _, text := range []string{
		"connection timeout. server didn't respond",
		"unsupported handshake: INDUCTION",
		"connection rejected: REJECT (",
		"connection rejected: REJECT (!!)",
	} {
		if _, rejected := dialRejection(errors.New(text)); rejected {
			t.Errorf("dialRejection(%q) reads a rejection out of a dial that was not rejected", text)
		}
	}
}

// rejectingPeer is an SRT listener that answers every connection with one code,
// which is what a real peer's handshake does and what pins gosrt's rendering of
// the rejection against the library itself.
func rejectingPeer(t *testing.T, code srt.RejectionReason) int {
	t.Helper()

	listener, err := srt.Listen("srt", "127.0.0.1:0", srt.DefaultConfig())
	if err != nil {
		t.Fatalf("binding the rejecting peer: %v", err)
	}
	t.Cleanup(listener.Close)
	go func() {
		for {
			request, err := listener.Accept2()
			if err != nil {
				return
			}
			request.Reject(code)
		}
	}()
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	number, _ := strconv.Atoi(port)
	return number
}

// callerBranch is one SRT caller input dialling 127.0.0.1:port.
func callerBranch(port int, latency time.Duration, report Reporter) *branch {
	return newBranch(CompositeOptions{
		Channel: "ladder",
		Clock:   timing.NewScriptedClock(srtEpoch),
		Report:  report,
	}, InputSpec{
		Name: "hi",
		Address: Address{
			Transport: TransportSRT, Mode: SRTModeCaller, Host: "127.0.0.1", Port: port, Latency: latency,
		},
		Tracks:    []demux.TrackBinding{{ID: "v1080", Kind: demux.KindVideo}},
		Timescale: SourceTimescale(TransportSRT),
	}, nil, dialSRT)
}

// TestACallersRejectedDialIsCountedUnderItsReadableReason is the issue's own
// pilot in-process: a peer that rejects for encryption, for a wrong passphrase
// and for an unknown resource, and each dial counted once under its reason with
// the protocol's name in the error an operator reads.
func TestACallersRejectedDialIsCountedUnderItsReadableReason(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		code   srt.RejectionReason
		reason string
		name   string
	}{
		{srt.REJ_UNSECURE, RejectedEncryption, "SRT_REJ_UNSECURE"},
		{srt.REJ_BADSECRET, RejectedPassphrase, "SRT_REJ_BADSECRET"},
		{srt.REJX_NOTFOUND, RejectedResource, "SRT_REJX_NOTFOUND"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			recorder := &recordingReporter{}
			b := callerBranch(rejectingPeer(t, tc.code), 0, recorder)

			_, err := dialSRTCaller(b)
			if err == nil {
				t.Fatal("a peer that rejects every connection was dialled successfully")
			}
			for _, want := range []string{"rejected the connection for " + tc.reason, tc.name,
				"code " + strconv.Itoa(int(tc.code))} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the dial error does not say %q: %v", want, err)
				}
			}

			recorder.mu.Lock()
			defer recorder.mu.Unlock()
			if got := recorder.rejections["hi"]; len(got) != 1 || got[tc.reason] != 1 {
				t.Errorf("rejected dials = %v, want exactly one under %q", got, tc.reason)
			}
		})
	}
}

// acceptingPeer is an SRT listener at the given latency that accepts every
// connection.
func acceptingPeer(t *testing.T, latency time.Duration) int {
	t.Helper()

	config := srt.DefaultConfig()
	config.Latency = latency
	listener, err := srt.Listen("srt", "127.0.0.1:0", config)
	if err != nil {
		t.Fatalf("binding the accepting peer: %v", err)
	}
	t.Cleanup(listener.Close)
	go func() {
		for {
			request, err := listener.Accept2()
			if err != nil {
				return
			}
			// The connection is closed by listener.Close at cleanup.
			_, _ = request.Accept()
		}
	}()
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	number, _ := strconv.Atoi(port)
	return number
}

// TestACallerReportsTheLatencyItNegotiatedAndNotTheOneItAskedFor is the issue's
// table as a test: SRT settles on the larger end, so a caller left at the
// default against a 500 ms peer runs at 500 ms, and one at 700 ms against the
// same peer runs at 700 ms.
func TestACallerReportsTheLatencyItNegotiatedAndNotTheOneItAskedFor(t *testing.T) {
	t.Parallel()

	const peer = 500 * time.Millisecond
	for _, tc := range []struct {
		caller, want time.Duration
	}{
		{0, peer},
		{700 * time.Millisecond, 700 * time.Millisecond},
	} {
		recorder := &recordingReporter{}
		b := callerBranch(acceptingPeer(t, peer), tc.caller, recorder)

		open, err := dialSRT(context.Background(), b)
		if err != nil {
			t.Fatalf("dialling an accepting peer: %v", err)
		}
		_ = open.close()

		recorder.mu.Lock()
		got, reported := recorder.latency["hi"]
		recorder.mu.Unlock()
		if !reported || got != tc.want {
			t.Errorf("caller at %s against a %s peer reported %s (reported %v), want %s",
				tc.caller, peer, got, reported, tc.want)
		}
	}
}

// TestAListenerInputReportsTheLatencyItsConnectionNegotiated is the other mode:
// the door at 900 ms, a peer at gosrt's own 120 ms, and the branch reporting
// what the handshake settled on.
func TestAListenerInputReportsTheLatencyItsConnectionNegotiated(t *testing.T) {
	const declared = 900 * time.Millisecond

	rig := newSRTRig(t, func(o *SRTDoorOptions) { o.Latency = declared })
	restore := InstallSRT(&SRTSettings{Door: rig.door})
	t.Cleanup(func() { InstallSRT(restore) })

	recorder := &recordingReporter{}
	b := newBranch(CompositeOptions{Channel: "ladder", Clock: rig.clock, Report: recorder}, InputSpec{
		Name:      "hi",
		Address:   Address{Transport: TransportSRT, Mode: SRTModeListener, StreamID: "ladder/hi"},
		Tracks:    []demux.TrackBinding{{ID: "v1080", Kind: demux.KindVideo}},
		Timescale: SourceTimescale(TransportSRT),
	}, nil, dialSRT)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	opened := make(chan error, 1)
	go func() {
		open, err := dialSRT(ctx, b)
		if err == nil {
			_ = open.close()
		}
		opened <- err
	}()

	// The branch registers its route on its own goroutine, so the dial is
	// retried rather than raced.
	deadline := time.Now().Add(testsupport.WaitCap(t))
	for {
		conn, err := rig.dial("ladder/hi", "")
		if err == nil {
			t.Cleanup(func() { _ = conn.Close() })
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the branch never registered its route: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	select {
	case err := <-opened:
		if err != nil {
			t.Fatalf("the listener-mode dial failed: %v", err)
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the listener-mode dial never returned")
	}

	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	if got := recorder.latency["hi"]; got != declared {
		t.Errorf("the listener input reported %s, want the door's %s", got, declared)
	}
}

// encryptingPeer is an SRT listener that demands a key, the way a peer with a
// passphrase does: an unencrypted request is rejected as unsecured and one
// whose key opens is accepted. Every request's streamid is sent on the channel.
func encryptingPeer(t *testing.T, passphrase string) (int, <-chan string) {
	t.Helper()

	listener, err := srt.Listen("srt", "127.0.0.1:0", srt.DefaultConfig())
	if err != nil {
		t.Fatalf("binding the encrypting peer: %v", err)
	}
	t.Cleanup(listener.Close)
	streamIDs := make(chan string, 8)
	go func() {
		for {
			request, err := listener.Accept2()
			if err != nil {
				return
			}
			streamIDs <- request.StreamId()
			if !request.IsEncrypted() {
				request.Reject(srt.REJ_UNSECURE)
				continue
			}
			if err := request.SetPassphrase(passphrase); err != nil {
				request.Reject(srt.REJ_BADSECRET)
				continue
			}
			_, _ = request.Accept()
		}
	}()
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	number, _ := strconv.Atoi(port)
	return number, streamIDs
}

// TestACallerDialsWithItsOwnKeyAndStreamID is what a caller's passphraseRef
// and streamid are for (dev-281): the key the composition root resolved for the
// route encrypts the dial, and the streamid is the one the peer reads.
//
// The unkeyed dial comes first and is the control: it is what a caller that
// dropped its key would send, and the peer refusing it is what makes the keyed
// dial's success a statement about the key.
func TestACallerDialsWithItsOwnKeyAndStreamID(t *testing.T) {
	const passphrase, streamID = "the-callers-own-pre-shared-key", "#!::r=ladder/hi,m=publish"

	port, streamIDs := encryptingPeer(t, passphrase)
	recorder := &recordingReporter{}
	b := callerBranch(port, 0, recorder)
	b.input.Address.StreamID = streamID

	restore := InstallSRT(&SRTSettings{})
	t.Cleanup(func() { InstallSRT(restore) })
	if taken, err := dialSRTCaller(b); err == nil {
		_ = taken.conn.Close()
		t.Fatal("an encrypting peer admitted a dial with no key")
	}
	recorder.mu.Lock()
	unkeyed := recorder.rejections["hi"][RejectedEncryption]
	recorder.mu.Unlock()
	if unkeyed != 1 {
		t.Fatalf("the unkeyed dial counted %d %s rejections, want 1", unkeyed, RejectedEncryption)
	}

	InstallSRT(&SRTSettings{Passphrases: map[SRTRoute][]byte{routeOf(b): []byte(passphrase)}})
	taken, err := dialSRTCaller(b)
	if err != nil {
		t.Fatalf("the caller's own key was refused: %v", err)
	}
	_ = taken.conn.Close()

	for range 2 {
		if got := <-streamIDs; got != streamID {
			t.Errorf("the peer read the streamid %q, want the declared %q", got, streamID)
		}
	}
}
