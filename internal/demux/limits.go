package demux

// Limits is what makes ING-12's "bounded allocations on every length field"
// testable rather than aspirational.
//
// Every number in a transport stream that says how much to allocate is a number
// an attacker on the segment chose. A PMT can claim a section_length it does not
// carry, a PES header can claim a packet length of 64 KiB and never send it, and
// a NAL can run to the end of a frame that never ends. None of those are unusual
// enough to be treated as impossible: multicast has no session, so anyone who can
// reach the group can say any of them.
//
// The values are fields of Limits rather than hard-coded so a fuzz target can set
// them to a few kilobytes. That is the difference between a test that proves a
// lying length field is refused and a test that proves it is refused eventually,
// after tens of megabytes: the first one fails loudly on a machine with plenty
// of memory, the second one only fails in production. Nothing configures them
// in production: the channel passes DefaultLimits.
type Limits struct {
	// MaxSectionLen bounds one reassembled PAT, PMT or SDT section. 1021 is the
	// spec's own ceiling for those tables (section_length is ten meaningful
	// bits), so a section claiming more than this is malformed by definition
	// rather than merely large.
	MaxSectionLen int

	// MaxEITSectionLen bounds one reassembled EIT section. EN 300 468 allows an
	// EIT section up to 4093 bytes, so the PAT/PMT/SDT bound would refuse a
	// legal section.
	MaxEITSectionLen int

	// MaxCueSectionLen bounds one reassembled SCTE-35 section, whose
	// section_length may reach 4093.
	MaxCueSectionLen int

	// MaxPESFrame bounds one reassembled PES packet — an access unit for video,
	// a run of audio frames for audio. A video PES packet routinely declares
	// length 0 and is delimited by the next payload-unit start, so this is the
	// only bound that exists on it.
	MaxPESFrame int

	// MaxNALU bounds one NAL unit inside an access unit. It is separate from
	// MaxPESFrame because a frame within bounds can still declare a NAL that is
	// not, and the allocation the elementary-stream parser makes is per NAL.
	MaxNALU int

	// MaxPIDsPerProgram bounds how many elementary streams one PMT can introduce.
	// A PID flood is the cheapest amplification in the format: one section can
	// name hundreds of PIDs, and a demuxer that allocates per-PID state for each
	// one has been told how much memory to use by the stream.
	MaxPIDsPerProgram int
}

// The defaults. Each one is a real ceiling rather than a round number: the
// section bound is the format's, the frame bound is several times the largest
// access unit a 100 Mbps feed can produce in a segment, and the PID bound is
// generous against a full DVB multiplex's worth of one program.
const (
	defaultMaxSectionLen     = 1021
	defaultMaxEITSectionLen  = 4093
	defaultMaxCueSectionLen  = 4093
	defaultMaxPESFrame       = 8 << 20
	defaultMaxNALU           = 8 << 20
	defaultMaxPIDsPerProgram = 64
)

// DefaultLimits is the bound set a channel gets when configuration says nothing.
func DefaultLimits() Limits {
	return Limits{
		MaxSectionLen:     defaultMaxSectionLen,
		MaxEITSectionLen:  defaultMaxEITSectionLen,
		MaxCueSectionLen:  defaultMaxCueSectionLen,
		MaxPESFrame:       defaultMaxPESFrame,
		MaxNALU:           defaultMaxNALU,
		MaxPIDsPerProgram: defaultMaxPIDsPerProgram,
	}
}

// WithDefaults fills the zero fields, so a caller can set the one bound it cares
// about — which is what a fuzz target does — without restating the rest.
func (l Limits) WithDefaults() Limits {
	defaults := DefaultLimits()
	if l.MaxSectionLen <= 0 {
		l.MaxSectionLen = defaults.MaxSectionLen
	}
	if l.MaxEITSectionLen <= 0 {
		l.MaxEITSectionLen = defaults.MaxEITSectionLen
	}
	if l.MaxCueSectionLen <= 0 {
		l.MaxCueSectionLen = defaults.MaxCueSectionLen
	}
	if l.MaxPESFrame <= 0 {
		l.MaxPESFrame = defaults.MaxPESFrame
	}
	if l.MaxNALU <= 0 {
		l.MaxNALU = defaults.MaxNALU
	}
	if l.MaxPIDsPerProgram <= 0 {
		l.MaxPIDsPerProgram = defaults.MaxPIDsPerProgram
	}
	return l
}
