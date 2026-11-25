package packager

import (
	"bytes"
	"path/filepath"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A concern file: the store's start-up recovery pass over packs written in the
// packager's own numbering.

// TestTheStoresRecoveryAdmitsThePackagersOwnNumbering runs the packager's real
// output, video and audio, through the store's crash recovery (#2261). Each
// track's segments are spilled into a pack a crash leaves open, and the reader the
// start-up sweep and hack/packextract share (store.OpenPack) must recover every
// one of them. The recovery checks each segment's first mfhd against its marker's
// position under the stride the pack's segments agree on, and the synthetic
// segments in internal/store's tests number themselves; this is where that check
// meets the numbering sequenceNumber actually writes, at wall-clock positions.
func TestTheStoresRecoveryAdmitsThePackagersOwnNumbering(t *testing.T) {
	written := packageFixture(t)
	dir := t.TempDir()
	spill, err := store.NewSpill(store.SpillOptions{
		Dir: dir,
		Retention: func(api.ChannelID) store.Retention {
			return store.Retention{Window: time.Minute, SegmentDuration: 2 * time.Second}
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, track := range []api.TrackID{"v720", "a-main"} {
		completed := written.completed(track)
		if len(completed) < 3 {
			t.Fatalf("%s completed %v; the recovery needs at least three numbered segments to narrow a stride",
				track, completed)
		}
		ref := api.TrackRef{Channel: "ch", ConfigID: 1, Track: track}
		for _, seg := range completed {
			data, _ := written.segment(track, seg)
			if err = spill.Put(ref, seg, data); err != nil {
				t.Fatalf("Put(%s, %d): %v", track, seg, err)
			}
		}

		packs, globErr := filepath.Glob(filepath.Join(dir, "ch", "1", string(track), "*.pack"))
		if globErr != nil || len(packs) != 1 {
			t.Fatalf("%s's segments %v are in packs %v (%v); the fixture is meant to sit in one partition",
				track, completed, packs, globErr)
		}
		reader, committed, openErr := store.OpenPack(packs[0])
		if openErr != nil || reader == nil || committed {
			t.Fatalf("OpenPack(%s) = %v, committed=%t, %v; want the open pack read as the sweep recovers it",
				packs[0], reader != nil, committed, openErr)
		}
		var recovered []int64
		for _, segment := range reader.Segments() {
			recovered = append(recovered, segment.Seg)
			data, readErr := reader.Read(segment)
			want, _ := written.segment(track, segment.Seg)
			if readErr != nil || !bytes.Equal(data, want) {
				t.Errorf("%s segment %d recovered as %d bytes (%v), want the %d the packager wrote",
					track, segment.Seg, len(data), readErr, len(want))
			}
		}
		_ = reader.Close()
		if !equalInt64Slices(recovered, completed) {
			t.Errorf("%s: recovery kept %v of the packager's %v; a position check that refuses the packager's "+
				"own numbering loses a crash's whole open pack again", track, recovered, completed)
		}
	}
}
