package output

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// Concern file: NS NFR-2 (dev-424), "a TLS handshake failure never touches a
// running channel", asserted beside a channel that is running. tls_test.go
// drives the same refusals at a listener with no channel behind it, which proves
// the refusal and nothing about what it leaves alone.
//
// The property holds by construction: tls.NewListener's Accept hands back a
// connection that has not handshaken, and http.Server runs the handshake on
// that connection's own goroutine, where a failure is logged and the
// connection closed. What would break it is a handshake moved into Accept —
// http.Server.Serve returns on the first non-temporary Accept error, so
// Listeners.Serve returns, and the composition root (cmd/open-origin's
// supervise) ends the node on that return. The test wires the same reaction:
// a Serve that returns stops the hub.

// TestAFailedTLSHandshakeLeavesARunningChannelAlone serves the fixture's
// channel on a public listener terminating TLS the way Bind terminates it,
// while a supervised hub channel keeps writing segments through the fixture's
// writer. Three handshakes fail against it: a client offering only TLS 1.1, a
// client offering only an RSA key exchange, and a ClientHello cut off mid-record
// over a raw TCP connection. Afterwards the channel is still running with no
// restarts, it has written more segments, the newest one is served over TLS,
// and Serve has not returned.
func TestAFailedTLSHandshakeLeavesARunningChannelAlone(t *testing.T) {
	// RSA, because an ECDSA certificate refuses an RSA key exchange whatever
	// the policy says (see cipherPolicy).
	termination, roots := staticTerminationFor(t, rsaKey(t))
	origin, written := fixture(t)

	var completed atomic.Int64
	completed.Store(firstSegment + 2) // the fixture wrote three
	channels := hub.New(hub.Options{
		Config: channelConfig(t),
		Clock:  timing.SystemClock{},
		Logger: slog.New(slog.DiscardHandler),
		Stages: writingStages(written.writer, &completed),
	})
	ctx, cancel := context.WithCancel(t.Context())
	channels.Start(ctx)
	t.Cleanup(func() {
		stop, release := context.WithTimeout(context.Background(), testsupport.WaitCap(t))
		defer release()
		_ = channels.Stop(stop)
		cancel()
	})

	cfg := loopback(t)
	cfg.Public.TLS = termination
	listeners, err := Bind(BindOptions{Listeners: cfg, Control: controlRoutes(), Public: origin})
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- listeners.Serve() }()
	// supervise's reaction to a Serve that returns: the node, and every
	// channel in it, ends.
	returned, watched := make(chan error, 1), make(chan struct{})
	go func() {
		defer close(watched)
		returned <- <-served
		stop, release := context.WithTimeout(context.Background(), testsupport.WaitCap(t))
		defer release()
		_ = channels.Stop(stop)
	}()
	t.Cleanup(func() {
		drain, release := context.WithTimeout(context.Background(), testsupport.WaitCap(t))
		defer release()
		_ = drainBoth(drain, listeners)
		<-watched
	})
	addr := listeners.PublicAddr()

	before, ok := segmentsPast(t, &completed, firstSegment+2)
	if !ok {
		t.Fatalf("the channel completed no segment by the test's deadline after starting (last %d)", before)
	}
	requireSegmentOverTLS(t, addr, roots, before)

	// A client offering only TLS 1.1, refused by the server's version floor.
	if conn, err := tls.Dial("tcp", addr, &tls.Config{
		RootCAs: roots, MinVersion: tls.VersionTLS10, MaxVersion: tls.VersionTLS11,
	}); err == nil {
		_ = conn.Close()
		t.Error("a client offering only TLS 1.1 completed a handshake")
	} else if !strings.Contains(err.Error(), "remote error") {
		t.Errorf("the TLS 1.1 handshake failed with %v, which is not a refusal by the server", err)
	}

	// A client offering only an RSA key exchange, refused by Go's default suites.
	if conn, err := tls.Dial("tcp", addr, &tls.Config{
		RootCAs: roots, MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12,
		CipherSuites: []uint16{tls.TLS_RSA_WITH_AES_128_GCM_SHA256},
	}); err == nil {
		_ = conn.Close()
		t.Error("a client offering only TLS_RSA_WITH_AES_128_GCM_SHA256 completed a handshake")
	} else if !strings.Contains(err.Error(), "remote error") {
		t.Errorf("the RSA key exchange handshake failed with %v, which is not a refusal by the server", err)
	}

	// A ClientHello cut off mid-record.
	requireTruncatedHelloIsDropped(t, addr)

	// Past the next two positions before any verdict, so a channel that is
	// going to be stopped has had the time to be.
	if after, ok := segmentsPast(t, &completed, before); !ok {
		t.Errorf("the channel completed no segment past %d by the test's deadline after the failed handshakes (last %d)",
			before, after)
	} else {
		requireSegmentOverTLS(t, addr, roots, after)
	}
	select {
	case err := <-returned:
		t.Errorf("Serve returned (%v) after failed handshakes; a handshake failure reached the "+
			"listener's accept loop, and the node ends on that return", err)
	default:
	}

	states := channels.Snapshot()
	if len(states) != 1 {
		t.Fatalf("the hub holds %d channels, want 1", len(states))
	}
	if got := states[0].Lifecycle; got != hub.LifecycleRunning {
		t.Errorf("the channel is %s after failed handshakes, want %s", got, hub.LifecycleRunning)
	}
	if got := states[0].Restarts; got != 0 {
		t.Errorf("the channel restarted %d times across failed handshakes, want 0", got)
	}
}

// writingStages is a topology whose sink writes one segment per track through
// the fixture's writer every 20 ms, and records the last position it
// completed. A write that fails fails the sink, which the hub counts as a
// restart.
func writingStages(writer *Writer, completed *atomic.Int64) hub.Stages {
	return func(o hub.StageOptions) (hub.Source, hub.Sink) {
		source := func(ctx context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error) {
			media, events := make(chan api.MediaUnit), make(chan api.SourceEvent)
			go func() {
				<-ctx.Done()
				close(media)
				close(events)
			}()
			return media, events, nil
		}
		sink := func(ctx context.Context, _ <-chan api.MediaUnit, _ <-chan api.SourceEvent) error {
			ticker := o.Clock.NewTicker(20 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return nil
				case <-o.Graceful:
					return nil
				case <-ticker.Ticks():
				}
				next := completed.Load() + 1
				for _, track := range []api.TrackID{"a-main", "v720"} {
					segment, err := writer.BeginSegment(track, next)
					if err != nil {
						return err
					}
					if err := segment.Append([]byte("later-segment-bytes")); err != nil {
						return err
					}
					if err := segment.Complete(); err != nil {
						return err
					}
				}
				completed.Store(next)
			}
		}
		return source, sink
	}
}

// channelConfig is a node running the fixture's one channel.
func channelConfig(t *testing.T) *config.Config {
	t.Helper()

	cfg, err := config.Load(config.FromBytes("config.cue", []byte(`channels: {"ch-a": {}}`+"\n")))
	if err != nil {
		t.Fatalf("loading the channel configuration: %v", err)
	}
	return cfg
}

// segmentsPast polls, up to testsupport.WaitCap(t), until the channel has completed at least
// two positions past from, so a boundary was crossed rather than merely
// reached. It returns the last position completed and whether that happened.
func segmentsPast(t *testing.T, completed *atomic.Int64, from int64) (int64, bool) {
	t.Helper()
	deadline := time.Now().Add(testsupport.WaitCap(t))
	for time.Now().Before(deadline) {
		if got := completed.Load(); got >= from+2 {
			return got, true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return completed.Load(), false
}

// requireSegmentOverTLS fetches one completed segment through the listener
// with a client that handshakes properly, and checks it is the bytes the
// channel wrote.
func requireSegmentOverTLS(t *testing.T, addr string, roots *x509.CertPool, seg int64) {
	t.Helper()

	resp, err := httpsClient(roots).Get("https://" + addr + "/channels/ch-a/1/v720/" + decimal(seg) + ".m4s")
	if err != nil {
		t.Errorf("GET segment %d over TLS: %v", seg, err)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading segment %d: %v", seg, err)
	}
	if resp.StatusCode != http.StatusOK || string(body) != "later-segment-bytes" {
		t.Errorf("GET segment %d over TLS = %d %q, want 200 with the bytes the channel wrote",
			seg, resp.StatusCode, body)
	}
}

// requireTruncatedHelloIsDropped writes a handshake record header announcing
// 512 bytes and the first four of a ClientHello over raw TCP, closes the write
// side, and requires the server to close the connection rather than hold it.
func requireTruncatedHelloIsDropped(t *testing.T, addr string) {
	t.Helper()

	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Errorf("dialing the TLS listener over raw TCP: %v", err)
		return
	}
	defer func() { _ = conn.Close() }()
	hello := []byte{0x16, 0x03, 0x01, 0x02, 0x00, 0x01, 0x00, 0x01, 0xfc}
	if _, err := conn.Write(hello); err != nil {
		t.Fatalf("writing the truncated ClientHello: %v", err)
	}
	if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatalf("closing the write side: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err = io.ReadAll(conn)
	var timeout net.Error
	if errors.As(err, &timeout) && timeout.Timeout() {
		t.Error("the server held a truncated ClientHello open for 5s instead of dropping it")
	}
}
