package store

import (
	"fmt"
	"os"
)

// The offline half of the pack format: reading a pack by path, with no Spill, no
// Retention lookup and no grid. Spill.Get answers "this position" for a live
// node and needs all three to find the file; a tool looking at a segdir a node
// left behind has the file and wants everything in it (hack/packextract, #1538).
//
// It adds no format knowledge. OpenPack is readPackIndex over a read-only handle,
// or for a pack with no footer the start-up sweep's recoverPackIndex, and
// PackReader.Read is segmentFromPack's ReadAt, so a reader of a pack outside
// this package parses it the way the node does and cannot drift from it.

// PackSegment is one segment's place in a committed pack: its grid position and
// where its bytes are in the file.
type PackSegment struct {
	Seg    int64
	Offset int64
	Length int64
}

// PackReader is one committed pack, open for reading.
type PackReader struct {
	file  *os.File
	index []PackSegment
}

// OpenPack opens the pack at path read-only. The bool is "this pack committed".
// A pack with no footer, which is the newest partition of a running node or what
// a crash left, is read as the next start would recover it (#2261): a reader of
// its whole segments, uncommitted, or (nil, false, nil) when it holds none, as a
// FLXPACK2 one does. A pack whose footer is present and does not read back is
// ErrPackCorrupt, wrapped in a *packError that names the path.
func OpenPack(path string) (*PackReader, bool, error) {
	file, err := os.Open(path) //nolint:gosec // the caller names the pack
	if err != nil {
		return nil, false, err
	}
	entries, committed, err := readPackIndex(file)
	if err == nil && !committed {
		entries, _, _, err = recoverPackIndex(file)
	}
	if err != nil || len(entries) == 0 && !committed {
		_ = file.Close()
		if err != nil {
			err = &packError{path: path, err: err}
		}
		return nil, false, err
	}
	index := make([]PackSegment, len(entries))
	for i, entry := range entries {
		index[i] = PackSegment{Seg: entry.seg, Offset: entry.offset, Length: entry.length}
	}
	return &PackReader{file: file, index: index}, committed, nil
}

// Segments is the pack's index in the order the segments were written.
func (p *PackReader) Segments() []PackSegment { return p.index }

// Read returns one segment's bytes.
func (p *PackReader) Read(s PackSegment) ([]byte, error) {
	data := make([]byte, s.Length)
	if _, err := p.file.ReadAt(data, s.Offset); err != nil {
		return nil, fmt.Errorf("store: segment %d at [%d,+%d) of %s: %w: %w",
			s.Seg, s.Offset, s.Length, p.file.Name(), err, ErrPackCorrupt)
	}
	return data, nil
}

// Close releases the pack.
func (p *PackReader) Close() error { return p.file.Close() }

// PackPartition reads a directory entry as a pack file: the partition it holds,
// and whether it is a pack this tier could have written at all (packFileName).
// A partition a resumed run wrote a second pack for appears as two entries.
func PackPartition(entry os.DirEntry) (partition int64, ok bool) {
	partition, _, ok = packFileName(entry)
	return partition, ok
}
