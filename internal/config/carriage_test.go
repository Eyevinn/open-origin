package config

import "testing"

// TestAChannelThatSaysNothingAboutCarriageIsOutOfBand is the default half of
// PKG-1's codec-choice policy, asserted where it is decided rather than where
// it is read. Every channel written before the field existed asked for nothing
// and must keep getting avc1/hvc1 — the whole of this task's byte-identity
// claim rests on this one default.
func TestAChannelThatSaysNothingAboutCarriageIsOutOfBand(t *testing.T) {
	cfg, err := Load(FromBytes("config.cue", []byte(minimalChannel)))
	if err != nil {
		t.Fatalf("loading a channel that says nothing about carriage: %v", err)
	}
	channel, held := cfg.Channels["news"]
	if !held {
		t.Fatalf("the document declared no channel news; got %v", cfg.ChannelIDs())
	}
	if got, want := channel.Carriage, CarriageOutOfBand; got != want {
		t.Errorf("carriage = %q, want the default %q", got, want)
	}
}

// TestCarriageIsDeclarable is the other branch, and it is what stream B's
// inband lane declares.
func TestCarriageIsDeclarable(t *testing.T) {
	document := minimalChannel + "channels: news: carriage: \"inband\"\n"

	cfg, err := Load(FromBytes("config.cue", []byte(document)))
	if err != nil {
		t.Fatalf("loading a channel that declares inband carriage: %v", err)
	}
	if got, want := cfg.Channels["news"].Carriage, CarriageInband; got != want {
		t.Errorf("carriage = %q, want %q", got, want)
	}
}

// TestAThirdCarriageIsRefused: the vocabulary is closed in the schema, so a
// typo is a load error rather than a channel silently on the other path.
func TestAThirdCarriageIsRefused(t *testing.T) {
	document := minimalChannel + "channels: news: carriage: \"in-band\"\n"

	if _, err := Load(FromBytes("config.cue", []byte(document))); err == nil {
		t.Fatal("a misspelt carriage loaded; the schema's disjunction should have refused it")
	}
}

// TestChangingCarriageIsRestartWorthy pins the digest side. Carriage decides
// which sample entry the init carries, so an operator who edits it must get
// the channel rebuilt rather than an unchanged init and a changed intention.
// It is the restart hash and not only Hash, because nothing resolves carriage
// from config.Store per use — it is read once, when the Configuration's inits
// are described.
func TestChangingCarriageIsRestartWorthy(t *testing.T) {
	out := ChannelConfig{Carriage: CarriageOutOfBand}
	in := ChannelConfig{Carriage: CarriageInband}

	if out.Hash() == in.Hash() {
		t.Error("two carriages hash the same; reconcile would treat the edit as no edit")
	}
	if out.RestartHash() == in.RestartHash() {
		t.Error("two carriages restart-hash the same; the channel would keep its old inits")
	}
}

// minimalChannel is the smallest document that is a channel: everything else
// the schema defaults, which is what makes each test above vary exactly one
// line.
const minimalChannel = `
channels: news: inputs: main: {
	address: {transport: "udp", host: "239.0.0.1", port: 5000}
	tracks: [{name: "v1080", kind: "video", bandwidth: 5_000_000}]
}
`
