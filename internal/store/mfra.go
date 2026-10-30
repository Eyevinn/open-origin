package store

import (
	"encoding/binary"
	"slices"

	"github.com/Eyevinn/mp4ff/bits"
	"github.com/Eyevinn/mp4ff/mp4"
)

// A committed pack ends in an mfra (ISO/IEC 14496-12 8.8.9 to 8.8.11), the last
// box in the file, so a reader that knows MP4 and nothing of this tier can find
// the sync samples in it: the mfro that closes the file carries the mfra's size,
// and each tfra entry carries a sync sample's presentation time and its moof's
// offset. ADR-0009 asked for a pack indexed by standard boxes, and this is the
// half of that a pack can carry without changing what was already served: a
// sidx has to precede the fragments it indexes, and those went out live before
// the pack existed.
//
// An entry is the first sync sample of each track fragment, the rule 14496-12
// A.11 gives a file built for players that seek through an mfra. For audio that
// is every chunk; for video it is every chunk that opens on an IDR, which is
// each segment's first. A chunk that opens on anything else is not listed,
// because an entry tells a reader decoding can start there. Its range is found
// by walking moof and mdat headers forward from the entry before it.
//
// moof_offset counts from the first byte of the pack. 8.8.10 counts from the
// start of "the file", and the pack is that file: it holds no init, which lives
// in the hot tier's own map and can change version inside a Configuration
// (TIME-6), so no one init's length could be added to it. A reader that makes a
// file by writing an init ahead of a pack adds that init's length to every
// offset, or treats the mfra as the hint 8.8.9 says it is.

const (
	mfraHeaderSize = 8
	mfroSize       = 16
	// tfraHeaderSize and tfraEntrySize are a version 1 tfra with four-byte
	// traf, trun and sample numbers: 64-bit times, because a tfdt counted from
	// the grid's origin passes 2^32 within a day at 90 kHz, and fixed widths so
	// Put can charge the quota for an entry before the pack is encoded.
	tfraHeaderSize = 24
	tfraEntrySize  = 28
	tfraNumberSize = 3 // length_size_of_*_num: the field's bytes minus one
)

// syncSample is one tfra entry and the track it belongs to.
type syncSample struct {
	trackID uint32
	entry   mp4.TfraEntry
}

// syncSamples lists the first sync sample of each track fragment in one
// segment, at offsets counted from the start of the pack the segment begins at.
//
// Bytes that are not a run of boxes yield none (a thumbnail tile is a JPEG), and
// so does a fragment whose sync flags are only in the init's trex, which this
// tier never sees: a flag it cannot read is not one it may claim.
func syncSamples(data []byte, at int64) []syncSample {
	var found []syncSample
	for pos := 0; len(data)-pos >= 8; {
		size, header := uint64(binary.BigEndian.Uint32(data[pos:])), uint64(8)
		switch size {
		case 0:
			size = uint64(len(data) - pos)
		case 1:
			if len(data)-pos < 16 {
				return found
			}
			size, header = binary.BigEndian.Uint64(data[pos+8:]), 16
		}
		if size < header || size > uint64(len(data)-pos) {
			return found
		}
		if string(data[pos+4:pos+8]) == "moof" {
			box, err := mp4.DecodeBoxSR(uint64(at)+uint64(pos), bits.NewFixedSliceReader(data[pos:pos+int(size)]))
			if moof, isMoof := box.(*mp4.MoofBox); err == nil && isMoof {
				found = appendSyncSamples(found, moof, uint64(at)+uint64(pos))
			}
		}
		pos += int(size)
	}
	return found
}

// appendSyncSamples adds one moof's entries: per traf, its first sample that is
// marked sync, timed by the tfdt plus the durations before it plus its
// composition offset.
func appendSyncSamples(found []syncSample, moof *mp4.MoofBox, offset uint64) []syncSample {
	for t, traf := range moof.Trafs {
		if traf.Tfhd == nil || traf.Tfdt == nil {
			continue
		}
		decodeTime := int64(traf.Tfdt.BaseMediaDecodeTime())
	samples:
		for r, trun := range traf.Truns {
			for i, sample := range trun.Samples {
				flags := sample.Flags
				if !trun.HasSampleFlags() && (i > 0 || !trun.HasFirstSampleFlags()) {
					if !traf.Tfhd.HasDefaultSampleFlags() {
						break samples
					}
					flags = traf.Tfhd.DefaultSampleFlags
				}
				if !mp4.DecodeSampleFlags(flags).SampleIsNonSync {
					if presentation := decodeTime + int64(sample.CompositionTimeOffset); presentation >= 0 {
						found = append(found, syncSample{trackID: traf.Tfhd.TrackID, entry: mp4.TfraEntry{
							Time:         uint64(presentation),
							MoofOffset:   offset,
							TrafNumber:   uint32(t + 1),
							TrunNumber:   uint32(r + 1),
							SampleNumber: uint32(i + 1),
						}})
					}
					break samples
				}
				duration := sample.Dur
				if !trun.HasSampleDuration() {
					if !traf.Tfhd.HasDefaultSampleDuration() {
						break samples
					}
					duration = traf.Tfhd.DefaultSampleDuration
				}
				decodeTime += int64(duration)
			}
		}
	}
	return found
}

// mfraTracks is the track of each tfra, in the order its first entry was
// written.
func mfraTracks(syncs []syncSample) []uint32 {
	var tracks []uint32
	for _, sync := range syncs {
		if !slices.Contains(tracks, sync.trackID) {
			tracks = append(tracks, sync.trackID)
		}
	}
	return tracks
}

// mfraSize is the encoded size of encodeMfra(syncs).
func mfraSize(syncs []syncSample) int64 {
	return mfraHeaderSize + mfroSize + int64(len(mfraTracks(syncs)))*tfraHeaderSize + int64(len(syncs))*tfraEntrySize
}

// encodeMfra is the mfra a pack ends in: a tfra per track and the mfro. A pack
// with no sync sample to list still ends in one, holding the mfro alone, so a
// committed pack has one layout whatever it carries.
func encodeMfra(syncs []syncSample) []byte {
	mfra := &mp4.MfraBox{}
	for _, track := range mfraTracks(syncs) {
		tfra := &mp4.TfraBox{
			Version:               1,
			TrackID:               track,
			LengthSizeOfTrafNum:   tfraNumberSize,
			LengthSizeOfTrunNum:   tfraNumberSize,
			LengthSizeOfSampleNum: tfraNumberSize,
		}
		for _, sync := range syncs {
			if sync.trackID == track {
				tfra.Entries = append(tfra.Entries, sync.entry)
			}
		}
		_ = mfra.AddChild(tfra)
	}
	mfro := &mp4.MfroBox{}
	_ = mfra.AddChild(mfro)
	mfro.ParentSize = uint32(mfra.Size())

	sw := bits.NewFixedSliceWriter(int(mfra.Size()))
	_ = mfra.EncodeSW(sw) // a writer sized to the box cannot run short
	return sw.Bytes()
}
