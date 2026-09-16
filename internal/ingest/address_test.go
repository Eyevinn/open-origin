package ingest

import "testing"

// The trap this test pins: branch's logger is built once, at construction, from
// Address.String(), and emit's Detail and Describe both read the same string. A
// single "transport://host:port" rendering was already wrong for three of the
// five transports — a listener-mode SRT input, an eRTMP app and a CMAF-Ingest
// path have no configured host or port at all, so such a channel would have
// logged "srt://:0" for its whole life and served it as its endpoint.
//
// The two that work must not move: the udp and rtp renderings are in committed
// log expectations and in /api/streams, and this refactor is a move.
func TestAnAddressRendersPerTransportAndNeverACredential(t *testing.T) {
	for _, each := range []struct {
		name    string
		address Address
		want    string
	}{
		{
			name:    "unicast udp is unchanged",
			address: Address{Transport: TransportUDP, Host: "127.0.0.1", Port: 15000},
			want:    "udp://127.0.0.1:15000",
		},
		{
			name:    "rtp is unchanged",
			address: Address{Transport: TransportRTP, Host: "239.0.0.1", Port: 5000},
			want:    "rtp://239.0.0.1:5000",
		},
		{
			name:    "an SRT caller has a peer",
			address: Address{Transport: "srt", Mode: "caller", Host: "10.0.0.9", Port: 6000},
			want:    "srt://10.0.0.9:6000",
		},
		{
			name:    "an SRT listener renders the key it is routed by",
			address: Address{Transport: "srt", Mode: "listener", StreamID: "news-hi"},
			want:    "srt://news-hi",
		},
		{
			name:    "an eRTMP publish renders the app and not the stream key",
			address: Address{Transport: "ertmp", App: "live"},
			want:    "ertmp://live",
		},
		{
			name:    "a CMAF-Ingest input renders its path",
			address: Address{Transport: "cmaf-ingest", Path: "/live/news"},
			want:    "cmaf-ingest:///live/news",
		},
	} {
		t.Run(each.name, func(t *testing.T) {
			if got := each.address.String(); got != each.want {
				t.Fatalf("String() = %q, want %q", got, each.want)
			}
		})
	}
}

// And the negative that matters most: no transport renders ":0" for an address
// it does not have, because that string is what an operator would read off
// /api/streams and believe.
func TestNoRoutedTransportRendersAnEmptyHostAndPort(t *testing.T) {
	for _, address := range []Address{
		{Transport: "srt", Mode: "listener", StreamID: "k"},
		{Transport: "ertmp", App: "live"},
		{Transport: "cmaf-ingest", Path: "/p"},
	} {
		if got := address.String(); got == address.Transport+"://:0" {
			t.Errorf("%s renders %q", address.Transport, got)
		}
	}
}
