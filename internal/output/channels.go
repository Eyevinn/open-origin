package output

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/Eyevinn/open-origin/internal/monitor"
)

// OUT-13: GET /channels on the public listener lists the node's channels for a
// viewer page, each with its id, its state and its schedule's now/next, the
// fields that page reads off /api/streams, and nothing else (dev-2393). The list
// is the composition root's (OriginOptions.Channels): the origin holds neither
// the hub nor the health store, and a route reaching for them would be a
// control read on the delivery port (SEC-1).

// ChannelListing is one row of the channel list.
type ChannelListing struct {
	ID    string `json:"id"`
	State string `json:"state"`

	// Programme is absent where /api/streams' block is: a channel whose
	// schedule has not been read good yet.
	Programme *monitor.NowNext `json:"programme,omitempty"`
}

// serveChannels answers the channel list as of the node's clock. A request's
// ?nowMS is not honoured: state is the node's own, which it keeps no history
// of (see internal/monitor's snapshot).
func (o *Origin) serveChannels(w http.ResponseWriter, _ *http.Request) {
	list := []ChannelListing{}
	if o.channels != nil {
		if listed := o.channels(o.clk.Now()); listed != nil {
			list = listed
		}
	}
	body, _ := json.Marshal(list) // strings and int64 only: it cannot fail
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}
