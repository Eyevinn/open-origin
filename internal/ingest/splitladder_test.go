package ingest

import (
	"slices"
	"testing"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// splitLadder is a pair with two actives, each carrying its own renditions,
// and one standby declaring the whole ladder.
func splitLadder() []InputSpec {
	video := func(ids ...api.TrackID) []demux.TrackBinding {
		var out []demux.TrackBinding
		for _, id := range ids {
			out = append(out, demux.TrackBinding{ID: id, Kind: demux.KindVideo})
		}
		return out
	}
	at := func(port int) Address { return Address{Transport: TransportUDP, Host: "127.0.0.1", Port: port} }
	return []InputSpec{
		{Name: "hi", Address: at(5000), Tracks: video("v1080")},
		{Name: "lo", Address: at(5001), Tracks: video("v540")},
		{Name: "backup", Standby: true, Address: at(5002), Tracks: video("v1080", "v540")},
	}
}

// TestASplitLadderSaysALostActiveWhileItsSiblingCarries is dev-1992 at the relay.
// On a pair with two actives and no healthy standby, dev-1723 said a Lost only
// when no leg carried, so one active's transport Lost while its sibling still
// carried reached the channel as nothing and its tracks filled at the sink's
// loss timeout. The pair now says a Lost naming that active, which the channel
// maps to that active's tracks, and a Reconnected when it is back. With a
// healthy standby the same Lost is still a switch and nothing else.
func TestASplitLadderSaysALostActiveWhileItsSiblingCarries(t *testing.T) {
	said := func(g *group, leg string, kind api.SourceEventKind) api.SourceEvent {
		return api.SourceEvent{Kind: kind, At: g.clock.Now(), Input: leg, Detail: "udp://" + leg}
	}
	type step struct {
		name string
		leg  string
		kind api.SourceEventKind
		want []string
	}
	for _, c := range []struct {
		name string
		// legs are the legs that deliver before the steps: a standby that has
		// never delivered is no healthy standby (firstHealthy).
		legs  []string
		steps []step
	}{
		{"no healthy standby", []string{"hi", "lo"}, []step{
			{"hi is lost while lo carries", "hi", api.SourceLost,
				[]string{"lost hi udp://127.0.0.1:5000 input hi"}},
			{"hi reconnects", "hi", api.SourceReconnected,
				[]string{"reconnected hi udp://127.0.0.1:5000 input hi"}},
			{"lo is lost while hi carries", "lo", api.SourceLost,
				[]string{"lost lo udp://127.0.0.1:5001 input lo"}},
		}},
		{"a healthy standby", []string{"hi", "lo", "backup"}, []step{
			{"hi is lost and the standby takes over", "hi", api.SourceLost,
				[]string{"switched backup from=hi to=backup"}},
			{"the standby is lost too, so no leg carries either active's tracks", "backup", api.SourceLost,
				[]string{"lost hi udp://127.0.0.1:5000 input hi", "lost lo udp://127.0.0.1:5001 input lo"}},
			{"the standby reconnects", "backup", api.SourceReconnected,
				[]string{"reconnected hi udp://127.0.0.1:5000 input hi", "reconnected lo udp://127.0.0.1:5001 input lo"}},
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newColdGroup(t, SwitchBackManual, splitLadder()...)
			for _, leg := range c.legs {
				g.deliver(leg)
			}
			g.run(switchWindow+switchInterval, c.legs...)
			g.switches()
			for _, s := range c.steps {
				if got := g.relay(s.leg, said(g, s.leg, s.kind)); !slices.Equal(got, s.want) {
					t.Fatalf("%s: the channel heard %q, want %q", s.name, got, s.want)
				}
			}
		})
	}
}
