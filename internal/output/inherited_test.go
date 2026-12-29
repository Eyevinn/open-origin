package output

import (
	"net/http"
	"os"
	"testing"
)

// A concern file: listeners that take the sockets of the node they replace in
// place of binding (ADR-0017, dev-2263).

// TestABindTakesThePassedListenersAndBindsNone is dev-2263's TCP half (ADR-0017): a
// node given the listening sockets of the node it takes over, by SocketKey,
// takes each one, the pair and a contribution door alike, and binds no port of
// its own; the ports the running node holds would refuse a second bind.
func TestABindTakesThePassedListenersAndBindsNone(t *testing.T) {
	cfg := loopback(t)
	cfg.Public.Port, cfg.Control.Port = freePort(t), freePort(t)
	door := doorListener(t)
	door.Port = freePort(t)
	options := BindOptions{
		Listeners: cfg,
		Control:   http.NewServeMux(),
		Public:    http.NewServeMux(),
		Ingest:    []IngestDoor{{Name: "rtmp", Listener: door}},
	}
	running, err := Bind(options)
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	defer func() { _ = running.close() }()

	passed := running.Sockets()
	if len(passed) != 3 {
		t.Fatalf("Sockets = %v, want the control, public and rtmp listeners", passed)
	}
	options.Inherited = func(key string) *os.File {
		file := passed[key]
		delete(passed, key)
		return file
	}
	taker, err := Bind(options)
	if err != nil {
		t.Fatalf("Bind with the passed sockets: %v", err)
	}
	defer func() { _ = taker.close() }()
	if len(passed) != 0 {
		t.Errorf("Bind left %v untaken", passed)
	}
	for name, got := range map[string][2]string{
		"control": {taker.ControlAddr(), running.ControlAddr()},
		"public":  {taker.PublicAddr(), running.PublicAddr()},
		"rtmp":    {taker.IngestAddrs()[0].Addr, running.IngestAddrs()[0].Addr},
	} {
		if got[0] != got[1] {
			t.Errorf("the %s listener is on %s, not the passed one on %s", name, got[0], got[1])
		}
	}
}
