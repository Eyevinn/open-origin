// MON-4's decode budget, as configuration. `/preview.jpg` decodes an
// attacker-controlled bitstream on the operator's own machine, so what it is
// allowed to cost is an operator's decision and not a constant compiled in — a
// node running 4K channels and a node running a hundred SD ones want different
// answers, and neither should have to rebuild to say so.
//
// There is no field here that switches the hardening off. Every value is a
// bound, and a document that leaves one out gets the built-in bound rather than
// none: the three knobs move the limits, they do not remove them.
//
// A reload applies all three (dev-534): each generation's install sets them on the
// node's one decoder, and a decode already running finishes under the bounds it
// started with.
package schema

#Preview: {
	// cadence is how often one channel's preview may cost a decode. A request
	// inside the window is served the cached picture and provokes no decode at
	// all, so the node's decode load is a function of the channel count and this
	// number — never of how many operators, dashboards or scrapers are pointed
	// at the endpoint (MON-4, ADR-0010's "~10 s").
	//
	// The loader bounds it positive (checkDurations): zero would make every
	// request a decode, which is the abuse case rather than a fast refresh.
	cadence: #Duration

	// deadline bounds one decode end to end — admit, reconstruct, encode — on
	// the wall clock. A decode that overruns is abandoned by the request and
	// counted against the budget reason; the decoding goroutine keeps the
	// channel's decode permit until it genuinely stops, so an overrun costs this
	// channel's previews and tiles and never a second concurrent decode.
	//
	// The default is stated as a multiple of a measured 1080p decode rather than
	// picked: see internal/preview/budget.go, which carries the measurement and
	// the benchmarks that reproduce it.
	deadline: #Duration

	// maxPixels bounds the coded picture the bitstream's sequence parameter set
	// may ask for, in luma samples, and it is read *before* any slice is
	// decoded. A frame costs 1.5 bytes per luma sample across its three planes,
	// so this is the allocation bound in the unit the bitstream states it in.
	//
	// Bounded above as well as below, because the whole point of it is to be
	// smaller than what a crafted parameter set can name: the ceiling is 16384
	// squared, past every AVC level that exists.
	maxPixels: int & >=(64 * 64) & <=(16384 * 16384)
}
