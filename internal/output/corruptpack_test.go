package output

import (
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A corrupt committed spill pack inside a filler span (#783, #746 item 2): a
// position some durable tier held is never regenerated as slate, so a pack
// that committed and no longer reads back answers 404. The pack is broken in
// its index checksum; a truncated one reads as uncommitted and still
// regenerates.

// TestACorruptPackInsideAFillerSpanIs404NotSlate is #783 (#746 item 2, decision
// (a)): only a store that never held a position regenerates it. A filled
// position is refused by every durable tier (AD-6), so a pack that committed
// and then does not read back held real media; a span row that wrongly names
// the track over it must not turn that into an hour of cached slate.
//
// The pack is broken in its index checksum, not by truncation: a pack cut
// short loses its footer magic and reads as uncommitted, which is a miss and
// rightly still regenerates (spill.go readPackIndex).
func TestACorruptPackInsideAFillerSpanIs404NotSlate(t *testing.T) {
	live := fillLive(t)
	ref := api.TrackRef{Channel: "ch-a", ConfigID: 1, Track: live.track}

	retention := func(api.ChannelID) store.Retention {
		return store.Retention{Window: 60 * time.Second, SegmentDuration: 2 * time.Second}
	}
	dir := t.TempDir()
	spill, err := store.NewSpill(store.SpillOptions{Dir: dir, Retention: retention})
	if err != nil {
		t.Fatalf("NewSpill: %v", err)
	}
	media := []byte("real-media-bytes")
	if err = spill.Put(ref, spanFrom, media); err != nil {
		t.Fatalf("Put(%d): %v", spanFrom, err)
	}
	if _, err = spill.CommitOpenPacks(t.Context()); err != nil {
		t.Fatalf("CommitOpenPacks: %v", err)
	}

	origin, err := NewOrigin(OriginOptions{
		Store:    store.NewMemory(store.Options{WriteThrough: spill, Retention: retention}),
		Timeline: live.events,
		Clock:    timing.NewScriptedClock(originEpoch.Add(time.Hour)),
		Window:   func(api.ChannelID) time.Duration { return 60 * time.Second },
		Slate: func(api.ChannelID) SlateSource {
			return SlateSource{Generator: live.generator, Chunk: fillerChunk}
		},
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	segmentPath := func(seg int64) string { return "/channels/ch-a/1/v720/" + decimal(seg) + ".m4s" }

	// The span names the track here and this origin regenerates: a position
	// the pack never held is a miss and goes out as slate. Without this the 404
	// below could be a missing slate source rather than the guard.
	if body, response := get(t, origin, segmentPath(spanFrom+1)); response.Code != http.StatusOK {
		t.Fatalf("GET clean miss %d inside the span = %d: %s, want 200 slate", spanFrom+1, response.Code, body)
	}
	// And the pack reads back while it is whole.
	if body, response := get(t, origin, segmentPath(spanFrom)); response.Code != http.StatusOK ||
		string(body) != string(media) {
		t.Fatalf("GET %d from the whole pack = %d (%q), want 200 %q", spanFrom, response.Code, body, media)
	}

	// The index starts after the one segment's 28-byte marker, its bytes and the
	// 8-byte header of the free box that holds it; flipping its first byte breaks
	// the checksum the footer carries (ErrPackCorrupt).
	pack := onlyPack(t, dir)
	raw, err := os.ReadFile(pack) //nolint:gosec // a path under the test's own TempDir
	if err != nil {
		t.Fatalf("reading %s: %v", pack, err)
	}
	raw[28+len(media)+8] ^= 0xff
	if err = os.WriteFile(pack, raw, 0o600); err != nil {
		t.Fatalf("writing %s: %v", pack, err)
	}

	body, response := get(t, origin, segmentPath(spanFrom))
	if response.Code != http.StatusNotFound {
		t.Fatalf("GET %d from a corrupt pack inside a span naming %s = %d (%d bytes), want 404 — "+
			"the pack held real media, so slate there is wrong", spanFrom, live.track, response.Code, len(body))
	}
}

// onlyPack is the one pack file a spill directory holds.
func onlyPack(t *testing.T, dir string) string {
	t.Helper()

	var packs []string
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr == nil && !entry.IsDir() && strings.HasSuffix(path, ".pack") {
			packs = append(packs, path)
		}
		return walkErr
	})
	if err != nil || len(packs) != 1 {
		t.Fatalf("pack files under %s = %v (%v), want exactly one", dir, packs, err)
	}
	return packs[0]
}
