package preview

import (
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// IDR is one channel's most recent random-access access unit, as the media path
// handed it over: the parameter-set epoch in force for its track, the sample
// bytes themselves, and a sequence number that names *these* bytes.
//
// Seq is what makes MON-4's skip-on-error rule expressible. "The same access unit
// is never decoded again" needs an identity for an access unit, and comparing
// payloads would mean hashing a hundred kilobytes on every request to answer a
// question a counter answers exactly. It is per cell and starts at one, so zero
// is "no decode has ever been attempted here" rather than a real access unit.
//
// Everything in it is owned by the cell. The bytes are cloned on the way in
// because the cell outlives the unit that carried them by up to a cadence period,
// and what the packager does with its own copy afterwards is not this package's
// to reason about.
type IDR struct {
	Seq     uint64
	Codec   api.CodecID
	Records [][]byte
	Payload []byte

	// At is when the media path delivered these bytes, on the channel's own
	// clock. It is carried so the handler can say how old the picture is
	// without a second clock reading that would disagree with the first.
	At time.Time
}

// Cell is one channel's single slot for the latest IDR.
//
// Single-slot and lossy by design: the newest access unit replaces the previous
// one, whether or not anybody read it. A preview is a picture of *now*, so a
// queue would only serve pictures of the past more slowly, and a queue is also
// the shape that can fill up — at which point the writer is the media path.
//
// The write is one atomic pointer store and nothing else. That is the assertion
// rather than the implementation detail: `Put` has no lock to contend, no channel
// to fill, and no branch that waits, so `deliver` cannot be stalled by a slow
// reader, by a decode in flight, or by a hundred simultaneous requests. See
// TestAFullCellOverwritesAndNeverBlocksDeliver, which holds a reader inside the
// decoder for the length of the test and still requires the writer to complete.
type Cell struct {
	latest atomic.Pointer[IDR]
	seq    atomic.Uint64

	// dropped counts the access units this cell replaced. It counts every
	// replacement and not only the unread ones, which is the honest thing to
	// count: the cell has no idea whether a reader looked, and a counter that
	// tried to guess would be a second piece of state on the write path. What it
	// measures is the lossiness — with an IDR every two seconds and a read every
	// ten, four in five are thrown away, which is the throttle working rather
	// than media being lost.
	dropped atomic.Uint64
}

// Put stores an access unit as the channel's latest, discarding whatever was
// there. It never blocks and never fails.
//
// One writer per cell. A channel's sink drains on a single goroutine and calls
// this from deliver, so the sequence number and the slot cannot be written out of
// order — the counter and the pointer are two atomics rather than one, and two
// writers could interleave them into a cell whose Seq belonged to bytes it does
// not hold. Nothing else in the tree writes a cell, and nothing should: the tap is
// a property of the media path, not an API.
//
// The records are cloned along with the payload. A parameter-set epoch is
// long-lived and shared, and holding a reference to the sink's copy would tie the
// cell's lifetime to a Configuration's — including through the reconfiguration
// that replaces it.
func (c *Cell) Put(codec api.CodecID, records [][]byte, payload []byte, at time.Time) {
	next := &IDR{
		Seq:     c.seq.Add(1),
		Codec:   codec,
		Records: cloneRecords(records),
		Payload: slices.Clone(payload),
		At:      at,
	}
	if previous := c.latest.Swap(next); previous != nil {
		c.dropped.Add(1)
	}
}

// Latest returns the newest access unit, or nil when the channel has not
// produced one yet. The returned value is never mutated by the cell, so a reader
// may hold it across a decode that takes a second.
func (c *Cell) Latest() *IDR { return c.latest.Load() }

// Dropped reports how many access units were overwritten unread.
func (c *Cell) Dropped() uint64 { return c.dropped.Load() }

func cloneRecords(records [][]byte) [][]byte {
	if len(records) == 0 {
		return nil
	}
	out := make([][]byte, len(records))
	for i, record := range records {
		out[i] = slices.Clone(record)
	}
	return out
}

// Cells is the node's table of preview cells, one per channel.
//
// The map is locked and the cell is not, which is the split that matters: a
// channel resolves its own cell once, when its sink is built, and the media path
// then writes through a bare pointer. Nothing on the hot path takes this lock —
// only channel construction and the HTTP reader do.
type Cells struct {
	mu    sync.RWMutex
	cells map[api.ChannelID]*Cell
}

// NewCells returns an empty table.
func NewCells() *Cells { return &Cells{cells: map[api.ChannelID]*Cell{}} }

// For returns the channel's cell, creating it if this is the first ask. It is
// the writer's call, made once per channel generation rather than per unit.
//
// A nil table returns a nil cell rather than panicking: a caller with no preview
// configured passes nothing, and `Cell.Put` is never reached because the sink
// checks for the nil (see internal/channel's deliver).
func (c *Cells) For(channel api.ChannelID) *Cell {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if cell, known := c.cells[channel]; known {
		return cell
	}
	cell := &Cell{}
	c.cells[channel] = cell
	return cell
}

// Latest is the reader's call: the channel's newest access unit, or nil when the
// channel is unknown or has produced none.
//
// A channel that restarts keeps its cell, which is deliberate — the cell is a
// property of the channel id and not of one run, so a preview does not go blank
// for the length of a supervised restart it is the operator's best tool for
// diagnosing.
func (c *Cells) Latest(channel api.ChannelID) *IDR {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	cell := c.cells[channel]
	c.mu.RUnlock()
	if cell == nil {
		return nil
	}
	return cell.Latest()
}
