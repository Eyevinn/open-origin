package config

import (
	"reflect"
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
			Name:      "v1080",
			Kind:      "video",
			Bandwidth: 5_000_000,
			PID:       &pid,
			Codec:     "avc",
		}},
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
		"tracks[0].pid":        func(i *Input) { i.Tracks[0].PID = &otherPID },
		"tracks[0].codec":      func(i *Input) { i.Tracks[0].Codec = "hevc" },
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
