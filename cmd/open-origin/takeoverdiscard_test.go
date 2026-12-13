//go:build unix

package main

import (
	"log/slog"
	"net"
	"regexp"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestTheUntakeableEndSizesWhatItDiscards is #2689's decision at the node (the
// user, 2026-12-10): the ERROR a taker that answered but stopped reading after
// the seal costs names the datagrams this node read and could not send, and
// their bytes. The rig is TestATakerThatStopsReadingAfterItAnswersIsSaidOnceAndTheNodeExits's.
func TestTheUntakeableEndSizesWhatItDiscards(t *testing.T) {
	if !aloneInAProcess(t) { // End stops this process's reads for good
		return
	}
	cfg := handoffConfig(t, "news")
	senders := udpBranches(t, 1)
	health := monitor.NewHealth(timing.SystemClock{})
	health.Open("news", []api.TrackID{newsTrack.Track}, []string{"in", "backup"}, false).InputActive("in", false)
	tier, connected := newHeldTier(), make(chan *net.UnixConn, 1)
	buffer := make([]byte, 64<<20)
	tier.sealing = func() { // the hand-off's header and its sockets, read
		taker := <-connected
		for queuedOn(t, taker, buffer) > 0 {
			oob := make([]byte, syscall.CmsgSpace(64*4))
			_, oobn, _, _, err := taker.ReadMsgUnix(buffer, oob)
			if err != nil {
				t.Error(err)
				return
			}
			messages, _ := syscall.ParseSocketControlMessage(oob[:oobn])
			for _, message := range messages {
				fds, _ := syscall.ParseUnixRights(&message)
				for _, fd := range fds {
					_ = syscall.Close(fd)
				}
			}
		}
	}
	logs := &lockedLog{}
	_, done := runningNodeWith(t, cfg, tier, nil, health, slog.New(slog.NewTextHandler(logs, nil)))
	taker := stoppedTaker(t, cfg)
	connected <- taker
	for deadline := time.Now().Add(testsupport.WaitCap(t)); queuedOn(t, taker, buffer) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the running node never told the seal:\n%s", logs)
		}
	}
	if err := sendUntilStalled(t, senders[0], taker, buffer); err != nil {
		t.Fatalf("%v:\n%s", err, logs)
	}
	if _, err := taker.Write([]byte{'A'}); err != nil { // the answer, as Taking.Answer writes it
		t.Fatal(err)
	}
	if err := loopResult(t, done); err != nil {
		t.Fatalf("the running node's loop returned %v after the taker answered, want nil:\n%s", err, logs)
	}

	sized := regexp.MustCompile(`level=ERROR msg="the process taking this node over answered but had not read ` +
		`what this node forwarded[^"]*" datagrams=(\d+) bytes=(\d+) `).FindStringSubmatch(logs.String())
	if sized == nil {
		t.Fatalf("want the untakeable end's ERROR naming the datagrams and bytes discarded:\n%s", logs)
	}
	datagrams, _ := strconv.Atoi(sized[1])
	size, _ := strconv.Atoi(sized[2])
	t.Logf("%s", sized[0])
	// The taker reads nothing after the seal, so End sends nothing: at least
	// the datagram the stall cut is discarded, every one of nullPackets' size.
	if datagrams < 1 || size != datagrams*len(nullPackets()) {
		t.Errorf("the ERROR names %d datagrams of %d bytes, want at least one, of %d bytes each",
			datagrams, size, len(nullPackets()))
	}
	ended(t, taker)
}
