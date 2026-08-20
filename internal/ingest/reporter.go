package ingest

// Reporter is the slice of monitoring this package needs: how much was dropped on
// an edge, and how deep that edge is.
//
// It is declared here rather than imported from internal/monitor, and that is now
// the convention rather than an accident. internal/monitor reads internal/hub's
// channel snapshots and internal/hub builds this package's stages, so importing
// monitor from here would close a cycle. Declaring the consumer's half of the
// interface also keeps the dependency honest: this interface *is* the documentation
// of what ingest reports, and it grows only when ingest reports something new.
//
// The edge is a plain string, and the string itself comes from the caller rather
// than from a constant in this package. internal/channel is the one package that
// imports both this one and internal/monitor, so it is the one place that can hand
// down a label both agree on — which is one vocabulary instead of two that have to
// be kept equal by eye. It also asserts, with a var _, that monitor.Reporter
// satisfies this interface, so drift fails by name.
type Reporter interface {
	// Dropped reports units lost on an edge. This is the only edge in the
	// pipeline where loss is permitted: the ingest-to-demux edge has a bounded
	// window and drops with gap accounting rather than blocking the read
	// (ING-11, NFR-3).
	Dropped(edge string, n int)

	// QueueDepth reports how much an edge is currently holding.
	QueueDepth(edge string, depth int)
}

// report is a Reporter that may be absent, so no call site needs a nil check.
type report struct{ to Reporter }

func (r report) Dropped(edge string, n int) {
	if r.to != nil && n > 0 {
		r.to.Dropped(edge, n)
	}
}

func (r report) QueueDepth(edge string, depth int) {
	if r.to != nil {
		r.to.QueueDepth(edge, depth)
	}
}
