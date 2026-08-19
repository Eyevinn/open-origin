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
