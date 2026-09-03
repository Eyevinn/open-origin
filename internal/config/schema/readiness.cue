// What /readyz means on this node (MON-14). The readiness question has no single
// right answer — it depends on what is in front of the node — so the answer is
// configuration rather than a constant, and the three readings a load balancer
// can want are named here rather than left to a fork of the handler.
package schema

#Readiness: {
	// policy is which reading of "ready" this node answers under. It is PRD
	// assumption A-1, and it is configurable because the assumption is about a
	// deployment and not about a packager.
	//
	// node is the default and the one A-1 argues for: a node with any channel
	// live and on the grid is a node worth sending traffic to. The literal
	// per-channel reading was rejected as the default because one flaky input
	// among five would steer traffic off a node that is serving the other four,
	// and because on a single-channel node it would pull delivery off the exact
	// node whose slate is covering the outage — the node the viewer needs most.
	//
	// strict is that rejected reading, kept reachable: every admitted channel
	// live and on the grid. It is the right answer for a node whose channels are
	// not interchangeable, where a neighbour can serve the one this node lost.
	//
	// freshness reads only the grid and not the state: every admitted channel is
	// publishing segments, whatever is in them. It is the delivery-shaped
	// question — a player asks whether bytes are arriving, not whether they came
	// from the encoder — and it is the one policy under which a channel on slate
	// is ready, because slate is bytes on the grid.
	policy: *"node" | "strict" | "freshness"

	// freshnessBound is how long a track may go without completing a segment
	// before readiness stops counting its channel as on-grid. Every policy reads
	// it: the channel state alone cannot see a channel wedged in LIVE while
	// producing nothing, which is precisely the failure MON-14 exists to catch.
	//
	// It is node-scoped while segmentDuration is per channel, so the loader
	// requires it to exceed every channel's segment duration (see
	// checkReadiness): a bound below the grid is one no channel can ever satisfy,
	// and a node that can never be ready is a rolling deploy that never
	// completes.
	freshnessBound: #Duration
}
