package ingest

import (
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	srt "github.com/datarhei/gosrt"

	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
)

// One rule for the refusal lines of the SRT, eRTMP and CMAF-Ingest doors
// (dev-1153, ING-Q2): the first refusal of each (reason, declared route or
// "undeclared") pair is logged, then a reason speaks at most once a minute,
// carrying sinceLast and total, and the counter counts every refusal.
//
// Before it the three doors disagreed: SRT named each reason once for the
// door's life, so a second misconfigured encoder was never named, and eRTMP and
// CMAF-Ingest logged every refusal, so a scan of the port wrote a line per
// probe. Each test below drives one door through the same script, on the door's
// own injected clock: refusals on route A, A, B, a burst of three on A, then a
// minute later A and A again.

// refusalScript runs the script against refuse, which makes one refusal on the
// route it is given and returns once the door has finished with it, and asserts
// the lines it left in lines and the count counted() reports.
func refusalScript(
	t *testing.T, clock *timing.ScriptedClock, lines *ertmpLogCapture, message string,
	refuse func(route string), counted func() int,
) {
	t.Helper()
	said := func() []string {
		var out []string
		for line := range strings.SplitSeq(lines.text(), "\n") {
			if strings.Contains(line, `msg="`+message+`"`) {
				out = append(out, line)
			}
		}
		return out
	}
	step := func(name, route string, want int) {
		t.Helper()
		refuse(route)
		if got := said(); len(got) != want {
			t.Fatalf("%s: the door logged %d line(s), want %d:\n%s", name, len(got), want, strings.Join(got, "\n"))
		}
	}

	step("the first refusal on route A", "A", 1)
	step("a second refusal on route A", "A", 1)
	step("the first refusal on route B", "B", 2)
	for range 3 {
		step("a burst on route A within the minute", "A", 2)
	}
	clock.Advance(refusalLogEvery)
	step("a refusal on route A a minute later", "A", 3)
	step("the next refusal on route A", "A", 3)

	// Since route B's line: the burst of three and the refusal that spoke.
	if last := said()[2]; !strings.Contains(last, " sinceLast=4 ") || !strings.Contains(last, " total=7") {
		t.Errorf("the minute's line does not carry sinceLast=4 and total=7:\n%s", last)
	}
	if got := counted(); got != 8 {
		t.Errorf("the counter counted %d refusals, want all 8", got)
	}
}

func TestTheSRTDoorLogsARefusalUnderTheOneRule(t *testing.T) {
	lines := &ertmpLogCapture{}
	clock := timing.NewScriptedClock(srtEpoch)
	report := newRecordingDoor()
	// Both routes are declared SRT inputs whose channel is not running, so
	// each is refused as stopped under its own declared route.
	door, err := NewSRTDoor(SRTDoorOptions{
		Host: "127.0.0.1", Clock: clock, Report: report, Logger: slog.New(lines.handler()),
		Declares: func(string, string) RouteDeclaration { return RouteDeclaredSRT },
	})
	if err != nil {
		t.Fatalf("binding the srt door: %v", err)
	}
	t.Cleanup(func() { _ = door.Close() })

	refuse := func(route string) {
		t.Helper()
		dialed := make(chan error, 1)
		go func() {
			config := srt.DefaultConfig()
			config.StreamId = route + "/hi"
			conn, err := srt.Dial("srt", door.Addr(), config)
			if err == nil {
				_ = conn.Close()
			}
			dialed <- err
		}()
		// The admission is driven from here rather than from Serve, so it has
		// logged by the time this returns.
		request, err := door.listener.Accept2()
		if err != nil {
			t.Fatalf("accepting the dial: %v", err)
		}
		door.serveOne(request)
		if err := <-dialed; err == nil {
			t.Fatal("the dial to a stopped channel was admitted")
		}
	}
	refusalScript(t, clock, lines, "an srt connection was refused", refuse,
		func() int { return report.count(TransportSRT, RefusedStopped) })
}

func TestTheERTMPDoorLogsARefusalUnderTheOneRule(t *testing.T) {
	lines := &ertmpLogCapture{}
	// The door hangs a connection up after it has logged and answered, so a
	// closed connection is the door having finished with it.
	closed := make(chan struct{}, 16)
	rig := newERTMPRigWith(t, ertmpRigOptions{
		app: "A", key: "the-key", republish: "refuse", capture: lines,
		keys: func() []ERTMPKey {
			return []ERTMPKey{
				{Channel: "one", Input: "main", App: "A", Digest: CredentialDigest([]byte("the-key"))},
				{Channel: "two", Input: "main", App: "B", Digest: CredentialDigest([]byte("the-key"))},
			}
		},
		wrap: func(listener net.Listener) net.Listener { return &signalledListener{listener, closed} },
	})

	refuse := func(app string) {
		t.Helper()
		_ = publishERTMP(t, rig.listener.Addr(), app, "a-guess", ertmpFeed{frames: 1, stepMS: 40})
		select {
		case <-closed:
		case <-time.After(testsupport.WaitCap(t)):
			t.Fatal("the door never hung up the refused publish")
		}
	}
	refusalScript(t, rig.clock, lines, "the rtmp door refused a publish whose stream key matches no input on this app",
		refuse, func() int {
			n := 0
			for _, reason := range rig.refusals.counted() {
				if reason == TransportERTMP+"/"+RefusedStreamKey {
					n++
				}
			}
			return n
		})
}

func TestTheCMAFIngestDoorLogsARefusalUnderTheOneRule(t *testing.T) {
	lines := &ertmpLogCapture{}
	clock := timing.NewScriptedClock(srtEpoch)
	refusals := &recordingRefusals{}
	door, err := NewCMAFIngestDoor(CMAFIngestOptions{
		Auth: CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Clock: clock, Report: refusals,
		Logger: slog.New(lines.handler()),
	})
	if err != nil {
		t.Fatalf("building the door: %v", err)
	}
	t.Cleanup(func() { _ = door.Close() })
	rig := &cmafCanaryRig{door: door, refusals: refusals, clock: clock, lines: lines}
	rig.bind(t, "/live/A", TransportCMAFIngest, false)
	rig.bind(t, "/live/B", TransportCMAFIngest, false)

	refuse := func(route string) {
		t.Helper()
		if status := rig.send(t, http.MethodGet, "/live/"+route+"/video", nil, nil, false); status !=
			http.StatusMethodNotAllowed {
			t.Fatalf("a GET was answered %d, want %d", status, http.StatusMethodNotAllowed)
		}
	}
	refusalScript(t, clock, lines, "a cmaf-ingest request was refused", refuse,
		func() int { return refusals.count(TransportCMAFIngest, RefusedMethod) })
}

// signalledListener hands out connections that say when they are closed.
type signalledListener struct {
	net.Listener
	closed chan struct{}
}

func (l *signalledListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &signalledConn{Conn: conn, closed: l.closed}, nil
}

type signalledConn struct {
	net.Conn
	closed chan struct{}
	once   sync.Once
}

func (c *signalledConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() { c.closed <- struct{}{} })
	return err
}
