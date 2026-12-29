package preview

import (
	"bytes"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

var epoch = time.Date(2026, time.September, 3, 12, 0, 0, 0, time.UTC)

func TestTheCellHoldsTheNewestAccessUnitAndOwnsItsBytes(t *testing.T) {
	cell := &Cell{}
	if cell.Latest() != nil {
		t.Fatal("a cell nothing was written to holds an access unit")
	}

	payload := []byte{1, 2, 3}
	records := [][]byte{{0x67, 0x42}}
	cell.Put(api.CodecAVC, records, payload, epoch)

	// The caller's buffers are reused by the media path the moment deliver
	// returns; a cell that aliased them would show whatever landed there next.
	payload[0], records[0][0] = 9, 9

	held := cell.Latest()
	if !bytes.Equal(held.Payload, []byte{1, 2, 3}) {
		t.Errorf("the cell's payload is %v; it aliased the caller's buffer", held.Payload)
	}
	if !bytes.Equal(held.Records[0], []byte{0x67, 0x42}) {
		t.Errorf("the cell's parameter sets are %v; it aliased the caller's records", held.Records[0])
	}
	if held.Seq != 1 {
		t.Errorf("the first access unit is sequence %d, want 1 — zero has to mean 'never tried'", held.Seq)
	}
	if !held.At.Equal(epoch) {
		t.Errorf("the cell stamped %v, want the arrival stamp %v", held.At, epoch)
	}
}

func TestEachChannelGetsItsOwnCellAndKeepsItAcrossARestart(t *testing.T) {
	cells := NewCells()

	first := cells.For("ch-a")
	if second := cells.For("ch-a"); second != first {
		t.Fatal("asking twice for one channel's cell produced two cells; a restart would blank the preview")
	}
	if other := cells.For("ch-b"); other == first {
		t.Fatal("two channels share one cell")
	}

	first.Put(api.CodecAVC, nil, []byte{1}, epoch)
	if cells.Latest("ch-b") != nil {
		t.Error("writing ch-a's cell filled ch-b's")
	}
	if cells.Latest("ch-unknown") != nil {
		t.Error("a channel that was never opened has a picture")
	}
	if cells.Latest("ch-a") == nil {
		t.Error("ch-a's access unit is not readable through the table")
	}
}

// A nil table is what a node with no preview configured hands the sink, and a nil
// cell is what the sink then checks for. Both have to be ordinary values rather
// than a panic waiting for the first channel to start.
func TestANilTableTapsNothing(t *testing.T) {
	var cells *Cells
	if cells.For("ch-a") != nil {
		t.Error("a nil table produced a cell")
	}
	if cells.Latest("ch-a") != nil {
		t.Error("a nil table produced an access unit")
	}
}

// A channel the hub removed is forgotten with its cell, so re-adding it under
// the same id serves no picture until its own first IDR (dev-572) — and that IDR
// carries a Seq the decoder has not already tried for the id, or the decoder
// would answer it with the removed channel's cached picture.
func TestAForgottenChannelReAddedHasNoPictureUntilItsFirstIDR(t *testing.T) {
	cells := NewCells()
	old := cells.For("ch-a")
	old.Put(api.CodecAVC, nil, []byte{1}, epoch)
	old.Put(api.CodecAVC, nil, []byte{2}, epoch)
	seen := cells.Latest("ch-a").Seq

	cells.Forget("ch-a")
	if cells.Latest("ch-a") != nil {
		t.Fatal("a forgotten channel still serves its last picture")
	}
	fresh := cells.For("ch-a")
	if fresh == old {
		t.Fatal("the re-added channel was handed the forgotten cell")
	}
	if cells.Latest("ch-a") != nil {
		t.Fatal("a re-added channel serves a picture before its first IDR")
	}
	fresh.Put(api.CodecAVC, nil, []byte{3}, epoch)
	if got := cells.Latest("ch-a"); got == nil || got.Seq <= seen {
		t.Errorf("the re-added channel's first IDR is %+v, want a Seq past the forgotten cell's %d", got, seen)
	}
	cells.Forget("ch-unknown") // forgetting what was never opened is a no-op
	var none *Cells
	none.Forget("ch-a")
}
