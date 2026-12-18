package config

import (
	"errors"
	"strings"
	"testing"
)

// This file owns spilling's control-plane half: parsing and rendering the
// Bytes quota scalar, keeping it agreed with the schema's regexp, and
// refusing a segdir/segdirQuota document where an operator declared only one
// half of the decision. None of it touches disk — internal/store's
// spill_test.go (same basename) is the runtime half, proving the parsed
// quota is actually enforced against bytes written to a real spill tier.

// TestBytesRoundTripsEveryUnit is the scalar's own table. The round trip is the
// property that matters rather than the parse: config.Bytes is written back into
// the effective rendering, so a size that parsed correctly and rendered in a
// smaller unit would show an operator a number they did not write.
func TestBytesRoundTripsEveryUnit(t *testing.T) {
	cases := []struct {
		text  string
		bytes int64
	}{
		{"1B", 1},
		{"512B", 512},
		{"1KiB", 1 << 10},
		{"512MiB", 512 << 20},
		{"50GiB", 50 << 30},
		{"2TiB", 2 << 40},
		// 1025 KiB is not a whole MiB, so the largest exact unit is KiB and the
		// round trip has to keep it there rather than rendering 1MiB.
		{"1025KiB", 1025 << 10},
	}
	for _, tc := range cases {
		t.Run(tc.text, func(t *testing.T) {
			parsed, err := ParseBytes(tc.text)
			if err != nil {
				t.Fatalf("ParseBytes(%q): %v", tc.text, err)
			}
			if parsed.Int64() != tc.bytes {
				t.Errorf("ParseBytes(%q) = %d bytes, want %d", tc.text, parsed.Int64(), tc.bytes)
			}
			if got := parsed.String(); got != tc.text {
				t.Errorf("round trip of %q rendered %q", tc.text, got)
			}
		})
	}
}

// TestBytesRefusesWhatTheSchemaRefuses: the regexp in config.cue and ParseBytes
// are two statements of one grammar, so the parser must not accept a form the
// schema would reject. Decimal units are the case that matters — an operator who
// writes GB and is silently given GiB has been handed 7% more than they asked
// for, on the one number where that difference is the whole point.
func TestBytesRefusesWhatTheSchemaRefuses(t *testing.T) {
	for _, text := range []string{
		"",           // nothing
		"50",         // no unit; a bare byte count is a number nobody checks
		"50G",        // ambiguous between two vendors' readings
		"50GB",       // decimal, deliberately not converted
		"0GiB",       // a zero quota is "no spill tier" said in the wrong place
		"-1GiB",      // the schema's regexp has no sign
		"1.5GiB",     // integers only, so the arithmetic stays exact
		"GiB",        // a unit with no count
		"50 GiB",     // the schema permits no space
		"9999999TiB", // larger than any volume this can address
	} {
		if parsed, err := ParseBytes(text); err == nil {
			t.Errorf("ParseBytes(%q) = %s, want an error", text, parsed)
		}
	}
}

// TestTheBytesSchemaAndTheParserAgree closes the drift the two forms can create,
// the way TestNodeRolesMatchTheSchema does for the role list: a unit added to
// byteUnits and not to the regexp validates nothing, and one added to the regexp
// and not to byteUnits validates and then fails to decode — which surfaces as
// "decoding a validated document", a programming error phrased as if the
// operator had done something.
//
// It drives both through Load rather than through the CUE API, because the two
// statements only have to agree where they are actually composed.
func TestTheBytesSchemaAndTheParserAgree(t *testing.T) {
	for _, unit := range byteUnits {
		t.Run(unit.suffix, func(t *testing.T) {
			document := "node: {\n\tsegdir: \"/tmp/packs\"\n\tsegdirQuota: \"1" +
				unit.suffix + "\"\n}\n"
			cfg, err := Load(FromBytes("config.cue", []byte(document)))
			if err != nil {
				t.Fatalf("the parser accepts the unit %q but the schema does not: %v", unit.suffix, err)
			}
			if got := cfg.Node.SegDirQuota.Int64(); got != unit.scale {
				t.Errorf("1%s decoded as %d bytes, want %d", unit.suffix, got, unit.scale)
			}
		})
	}
}

// TestSegdirAndItsQuotaAreOneDecision: either field alone is a document whose
// author believes something the node will not do, so the loader refuses both
// halves by name rather than defaulting one from the other.
func TestSegdirAndItsQuotaAreOneDecision(t *testing.T) {
	cases := map[string]struct {
		document string
		wantPath string
	}{
		"a directory with no ceiling": {
			document: "node: segdir: \"/var/lib/open-origin/segments\"\n",
			wantPath: "node.segdirQuota",
		},
		"a ceiling with nothing to bound": {
			document: "node: segdirQuota: \"50GiB\"\n",
			wantPath: "node.segdir",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Load(FromBytes("config.cue", []byte(tc.document)))

			var invalid *Error
			if !errors.As(err, &invalid) {
				t.Fatalf("err = %v (%T), want *config.Error", err, err)
			}
			if len(invalid.Fields) != 1 {
				t.Fatalf("Fields = %+v, want exactly one", invalid.Fields)
			}
			if got := invalid.Fields[0].Path; got != tc.wantPath {
				t.Errorf("path = %q, want %q", got, tc.wantPath)
			}
		})
	}
}

// TestBothTogetherLoadAndReportSpilling is the accepted half, and it asserts
// Spills() rather than the two fields: every caller asks the one question, and a
// node that decoded both fields and answered false would be a RAM-only node with
// a spill directory configured.
func TestBothTogetherLoadAndReportSpilling(t *testing.T) {
	cfg, err := Load(FromBytes("config.cue", []byte(
		"node: {\n\tsegdir: \"/var/lib/open-origin/segments\"\n\tsegdirQuota: \"50GiB\"\n}\n")))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.Node.Spills() {
		t.Error("a node with both fields set does not report itself as spilling")
	}
	if got, want := cfg.Node.SegDirQuota.Int64(), int64(50)<<30; got != want {
		t.Errorf("segdirQuota = %d bytes, want %d", got, want)
	}

	ramOnly, err := Load(FromBytes("config.cue", []byte("node: role: \"packager\"\n")))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if ramOnly.Node.Spills() {
		t.Error("a node with neither field set reports itself as spilling")
	}
	if !strings.Contains(string(ramOnly.Effective()), "role:") {
		t.Error("the effective rendering lost the node block")
	}
}

// TestProjectedWindowBytesSumsTheDeclaredLadder is the number the RAM-only
// startup warning is built on. It is deliberately a projection from declared
// bandwidth — the manifest already treats that field the same way — so this
// pins the arithmetic and not an accuracy claim.
func TestProjectedWindowBytesSumsTheDeclaredLadder(t *testing.T) {
	cfg, err := Load(FromBytes("config.cue", []byte(`
channels: "ch-a": {
	window: "60s"
	inputs: hi: {
		address: {transport: "udp", host: "239.0.0.1", port: 5000}
		tracks: [
			{name: "v1080", kind: "video", bandwidth: 5000000, pid: 256},
			{name: "v540", kind: "video", bandwidth: 1000000, pid: 257},
			{name: "a-en", kind: "audio", bandwidth: 128000},
		]
	}
}
`)))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	// (5000000 + 1000000 + 128000) bits/s / 8 * 60s
	const want = (5000000 + 1000000 + 128000) / 8 * 60
	if got := cfg.Channels["ch-a"].ProjectedWindowBytes(); got != want {
		t.Errorf("ProjectedWindowBytes() = %d, want %d", got, want)
	}
}

// TestProjectedWindowBytesIsZeroWithNoDeclaredTracks: a channel nothing can be
// said about must say nothing, rather than say zero as if it needed no RAM —
// the warning above reads a zero as "below the threshold", so the two have to be
// the same answer only when they are the same fact.
func TestProjectedWindowBytesIsZeroWithNoDeclaredTracks(t *testing.T) {
	var empty ChannelConfig
	if got := empty.ProjectedWindowBytes(); got != 0 {
		t.Errorf("ProjectedWindowBytes() = %d for a channel with no tracks, want 0", got)
	}
}
