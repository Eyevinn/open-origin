package config

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

func TestChannelsAreLoadedAndTemplated(t *testing.T) {
	cfg, err := Load(FromBytes("config.cue", []byte(`
templates: fast: heartbeatInterval: "2s"
channels: {
	news: template:                     "fast"
	sports: {template: "fast", heartbeatInterval: "500ms"}
	weather: {}
}
`)))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	want := map[api.ChannelID]time.Duration{
		"news":    2 * time.Second,
		"sports":  500 * time.Millisecond,
		"weather": 5 * time.Second,
	}
	for id, interval := range want {
		channel, ok := cfg.Channels[id]
		if !ok {
			t.Errorf("channel %q was not loaded", id)
			continue
		}
		if got := channel.HeartbeatInterval.Duration(); got != interval {
			t.Errorf("%s heartbeat interval = %v, want %v", id, got, interval)
		}
	}
	if got, want := len(cfg.Channels), 3; got != want {
		t.Errorf("loaded %d channels, want %d", got, want)
	}
}

func TestChannelIDsAreStablyOrdered(t *testing.T) {
	cfg, err := Load(FromBytes("config.cue", []byte(
		"channels: {zulu: {}, alpha: {}, mike: {}}\n")))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	got := cfg.ChannelIDs()
	want := []api.ChannelID{"alpha", "mike", "zulu"}
	if len(got) != len(want) {
		t.Fatalf("ChannelIDs() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ChannelIDs() = %v, want %v", got, want)
		}
	}
}

// TestTheConfigHashCoversEveryField is the guard on Hash's one real failure
// mode. Hash folds its fields in by hand, so a field added to ChannelConfig and
// forgotten here would make reconcile treat that field's change as no change —
// an operator edit that quietly does nothing. Walking the struct reflectively
// means the omission fails the build instead.
func TestTheConfigHashCoversEveryField(t *testing.T) {
	baseline := ChannelConfig{}
	zero := baseline.Hash()

	value := reflect.ValueOf(&baseline).Elem()
	for i := range value.NumField() {
		field := value.Type().Field(i)

		mutated := ChannelConfig{}
		distinct := reflect.ValueOf(&mutated).Elem().Field(i)
		switch field.Type.Kind() {
		case reflect.String:
			distinct.SetString("changed")
		case reflect.Int64:
			distinct.SetInt(int64(7 * time.Second))
		case reflect.Map:
			// A composite field needs a value that differs in every leaf, not just
			// in its length: a hash that folded in the input names and not the
			// addresses under them would pass a length check and still let an
			// operator move a channel to a new multicast group with nothing
			// happening.
			distinct.Set(reflect.ValueOf(map[string]Input{"hi": distinctInput()}))
		case reflect.Struct:
			// The same argument, for the other composite field. Filler is the
			// only struct in ChannelConfig, so the type is named rather than
			// walked; a second one would fail here and be added beside it.
			distinct.Set(reflect.ValueOf(distinctFiller()))
		default:
			t.Fatalf("ChannelConfig.%s is a %s, which this test does not know how to vary;\n"+
				"teach it, then confirm Hash folds the field in", field.Name, field.Type)
		}

		if mutated.Hash() == zero {
			t.Errorf("changing ChannelConfig.%s did not change the hash;\n"+
				"fold the field into Hash, or reconcile will treat an edit to it as no edit",
				field.Name)
		}
	}
}

// TestRestartHashCoversEveryFieldButTheLiveOnes is the guard on the *other*
// hash, and it is the more dangerous of the two. A field omitted from Hash makes
// an edit do nothing; a field omitted from RestartHash makes an edit do nothing
// *while reporting success*, because reconcile calls it an update and hands the
// channel a snapshot whose pipeline already captured the old value.
//
// So the assertion is symmetric with the one above and inverted for the live
// set: every field must move RestartHash, except exactly the fields LiveFields
// names, which must not.
func TestRestartHashCoversEveryFieldButTheLiveOnes(t *testing.T) {
	live := map[string]bool{}
	for _, name := range LiveFields() {
		live[name] = true
	}

	baseline := ChannelConfig{}
	zero := baseline.RestartHash()

	value := reflect.ValueOf(&baseline).Elem()
	for i := range value.NumField() {
		field := value.Type().Field(i)
		jsonName := strings.Split(field.Tag.Get("json"), ",")[0]

		mutated := ChannelConfig{}
		distinct := reflect.ValueOf(&mutated).Elem().Field(i)
		switch field.Type.Kind() {
		case reflect.String:
			distinct.SetString("changed")
		case reflect.Int64:
			distinct.SetInt(int64(7 * time.Second))
		case reflect.Map:
			distinct.Set(reflect.ValueOf(map[string]Input{"hi": distinctInput()}))
		case reflect.Struct:
			distinct.Set(reflect.ValueOf(distinctFiller()))
		default:
			t.Fatalf("ChannelConfig.%s is a %s, which this test does not know how to vary;\n"+
				"teach it, then confirm RestartHash's treatment of the field is deliberate",
				field.Name, field.Type)
		}

		moved := mutated.RestartHash() != zero
		switch {
		case live[jsonName] && moved:
			t.Errorf("ChannelConfig.%s is named in LiveFields but still moves RestartHash;\n"+
				"a live field must not force a restart", field.Name)
		case !live[jsonName] && !moved:
			t.Errorf("changing ChannelConfig.%s did not move RestartHash;\n"+
				"fold it in, or reconcile will call an edit to it an update and the running "+
				"pipeline will keep the old value while reporting the new hash", field.Name)
		}
	}
}

// TestALiveFieldChangeIsAnUpdateAndNotARestart states the pair of comparisons
// reconcile actually makes, so the two hashes' relationship is pinned in this
// package rather than only inferable from internal/hub's plan.
func TestALiveFieldChangeIsAnUpdateAndNotARestart(t *testing.T) {
	before := ChannelConfig{
		SegmentDuration: Duration(2 * time.Second),
		Window:          Duration(60 * time.Second),
	}
	windowOnly := before
	windowOnly.Window = Duration(30 * time.Minute)

	if windowOnly.Hash() == before.Hash() {
		t.Error("a window change did not move Hash, so reconcile would call it unchanged")
	}
	if windowOnly.RestartHash() != before.RestartHash() {
		t.Error("a window change moved RestartHash, so reconcile would restart the channel")
	}

	andTheGrid := windowOnly
	andTheGrid.SegmentDuration = Duration(4 * time.Second)
	if andTheGrid.RestartHash() == before.RestartHash() {
		t.Error("a segmentDuration change did not move RestartHash; the grid needs a rebuild")
	}
}

// distinctInput is a fully-populated input: every optional field set, so a leaf
// the hash forgot is a leaf this test can see.
func distinctInput() Input {
	pid := 256
	return Input{
		Address: Address{
			Transport:    "rtp",
			Host:         "239.0.0.7",
			Port:         5002,
			Interface:    "en0",
			AllowSources: []string{"10.0.0.1"},
		},
		Tracks: []Track{{
			Name:       "v1080",
			Kind:       "video",
			Bandwidth:  5_000_000,
			Language:   "sv",
			PID:        &pid,
			Codec:      "avc",
			Resolution: "1920x1080",
		}},
	}
}

// distinctFiller is a filler policy with every field away from its schema
// default, so a leaf the hash forgot is a leaf the test below can see.
func distinctFiller() Filler {
	return Filler{
		LossTimeout: Duration(9 * time.Second),
		Hysteresis:  Duration(7 * time.Second),
		MaxDuration: Duration(15 * time.Minute),
		Appearance:  FillerAppearance{Pattern: "color", Color: "#1a2b3c", Overlay: false},
		GOPPolicy:   "splice",
	}
}

// TestTheConfigHashCoversEveryFillerLeaf is TestTheConfigHashCoversEveryInputLeaf
// for the other composite field, and it exists for the same reason: varying the
// struct reflectively proves it is folded in at all, and nothing more. A hash
// that folded in lossTimeout and not gopPolicy would let an operator switch the
// GEN-8 policy with the packager keeping the old one, on a reconcile that
// reported success.
func TestTheConfigHashCoversEveryFillerLeaf(t *testing.T) {
	baseline := ChannelConfig{Filler: distinctFiller()}
	reference := baseline.Hash()

	variations := map[string]func(*Filler){
		"lossTimeout":        func(f *Filler) { f.LossTimeout = Duration(11 * time.Second) },
		"hysteresis":         func(f *Filler) { f.Hysteresis = Duration(2 * time.Second) },
		"maxDuration":        func(f *Filler) { f.MaxDuration = 0 },
		"appearance.pattern": func(f *Filler) { f.Appearance.Pattern = "bars" },
		"appearance.color":   func(f *Filler) { f.Appearance.Color = "#000000" },
		"appearance.overlay": func(f *Filler) { f.Appearance.Overlay = true },
		"gopPolicy":          func(f *Filler) { f.GOPPolicy = "pad" },
	}

	for leaf, vary := range variations {
		t.Run(leaf, func(t *testing.T) {
			filler := distinctFiller()
			vary(&filler)

			mutated := ChannelConfig{Filler: filler}
			if mutated.Hash() == reference {
				t.Errorf("changing filler.%s did not change the hash;\n"+
					"fold the leaf into Hash, or reconcile will treat an edit to it as no edit", leaf)
			}
		})
	}
}

// TestTheConfigHashCoversEveryInputLeaf is the composite half of the guard above.
// Walking ChannelConfig's fields reflectively proves the map is folded in at all;
// this proves each leaf under it is, by varying one leaf at a time against a
// fully-populated baseline.
func TestTheConfigHashCoversEveryInputLeaf(t *testing.T) {
	baseline := ChannelConfig{Inputs: map[string]Input{"hi": distinctInput()}}
	reference := baseline.Hash()

	otherPID := 257
	variations := map[string]func(*Input){
		"address.transport":    func(i *Input) { i.Address.Transport = "udp" },
		"address.host":         func(i *Input) { i.Address.Host = "239.0.0.8" },
		"address.port":         func(i *Input) { i.Address.Port = 5003 },
		"address.interface":    func(i *Input) { i.Address.Interface = "en1" },
		"address.allowSources": func(i *Input) { i.Address.AllowSources = []string{"10.0.0.2"} },
		"tracks[0].name":       func(i *Input) { i.Tracks[0].Name = "v720" },
		"tracks[0].kind":       func(i *Input) { i.Tracks[0].Kind = "audio" },
		"tracks[0].bandwidth":  func(i *Input) { i.Tracks[0].Bandwidth = 1_200_000 },
		"tracks[0].language":   func(i *Input) { i.Tracks[0].Language = "en-GB" },
		"tracks[0].pid":        func(i *Input) { i.Tracks[0].PID = &otherPID },
		"tracks[0].codec":      func(i *Input) { i.Tracks[0].Codec = "hevc" },
		"tracks[0].resolution": func(i *Input) { i.Tracks[0].Resolution = "1280x720" },
		"tracks[0].channels":   func(i *Input) { i.Tracks[0].Channels = 2 },
		"an added track":       func(i *Input) { i.Tracks = append(i.Tracks, Track{Name: "a", Kind: "audio", Bandwidth: 1}) },
	}

	for leaf, vary := range variations {
		t.Run(leaf, func(t *testing.T) {
			input := distinctInput()
			input.Tracks = append([]Track{}, input.Tracks...)
			vary(&input)

			mutated := ChannelConfig{Inputs: map[string]Input{"hi": input}}
			if mutated.Hash() == reference {
				t.Errorf("changing %s did not change the hash;\n"+
					"fold the leaf into Hash, or reconcile will treat an edit to it as no edit", leaf)
			}
		})
	}

	// The input's own name is a leaf too: renaming an input is a different channel.
	renamed := ChannelConfig{Inputs: map[string]Input{"lo": distinctInput()}}
	if renamed.Hash() == reference {
		t.Error("renaming an input did not change the hash")
	}
}

func TestTheConfigHashIsStableAcrossCalls(t *testing.T) {
	channel := ChannelConfig{Template: "fast", HeartbeatInterval: Duration(2 * time.Second)}

	first := channel.Hash()
	if second := channel.Hash(); first != second {
		t.Errorf("Hash() = %q then %q; a hash that moves restarts every channel on every reapply",
			first, second)
	}
	if got, want := len(first), configHashLength; got != want {
		t.Errorf("Hash() is %d characters, want %d", got, want)
	}
}

// TestTemplatesDoNotNestTemplates keeps M0's one-layer rule honest: a template
// that names a template would need a cycle check nobody has written.
func TestTemplatesDoNotNestTemplates(t *testing.T) {
	_, err := Load(FromBytes("config.cue", []byte(`
templates: {
	base: heartbeatInterval: "2s"
	derived: template:       "base"
}
`)))
	if err == nil {
		t.Fatal("a template naming a template was accepted")
	}
}
