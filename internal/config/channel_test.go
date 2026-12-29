package config

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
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
		case reflect.Bool:
			distinct.SetBool(true)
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
		case reflect.Pointer:
			// Schedule is the only pointer, named for Filler's reason.
			distinct.Set(reflect.ValueOf(distinctSchedule()))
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
		case reflect.Bool:
			distinct.SetBool(true)
		case reflect.Map:
			distinct.Set(reflect.ValueOf(map[string]Input{"hi": distinctInput()}))
		case reflect.Struct:
			distinct.Set(reflect.ValueOf(distinctFiller()))
		case reflect.Pointer:
			distinct.Set(reflect.ValueOf(distinctSchedule()))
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

// inputLeaves is every leaf of an Input under the name the hash test varies it
// by: its document name, under "address." for an Address field and under
// "tracks[0]." for a Track field. It is read off the structs, so it cannot
// fall behind them.
func inputLeaves() []string {
	jsonName := func(f reflect.StructField) string {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		return name
	}
	var leaves []string
	for _, field := range reflect.VisibleFields(reflect.TypeFor[Input]()) {
		var nested reflect.Type
		prefix := jsonName(field) + "."
		switch field.Type {
		case reflect.TypeFor[Address]():
			nested = field.Type
		case reflect.TypeFor[[]Track]():
			nested, prefix = field.Type.Elem(), jsonName(field)+"[0]."
		default:
			leaves = append(leaves, jsonName(field))
			continue
		}
		for _, leaf := range reflect.VisibleFields(nested) {
			leaves = append(leaves, prefix+jsonName(leaf))
		}
	}
	return leaves
}

// testPassphraseEnv is the variable distinctInput's passphraseRef names.
const testPassphraseEnv = "OPEN_ORIGIN_TEST_HASH_PASSPHRASE"

// distinctInput is a fully-populated input: every optional field set, so a leaf
// the hash forgot is a leaf this test can see.
func distinctInput() Input {
	pid := 256
	return Input{
		// Away from the default, active, like every other leaf here.
		Role: InputStandby,
		Address: Address{
			Transport:    "rtp",
			Host:         "239.0.0.7",
			Port:         5002,
			Interface:    "en0",
			AllowSources: []string{"10.0.0.1"},
			// The contribution transports' leaves (dev-449), each away from its default.
			// The transport is still rtp, which no loader would accept beside them;
			// the hash is not the loader, and every leaf has to be visible to it at
			// once.
			Mode:          "caller",
			Latency:       Duration(250 * time.Millisecond),
			StreamID:      "ladder/hi",
			PassphraseRef: &SecretRef{Env: testPassphraseEnv},
			App:           "ladder",
			StreamKeyRef:  &SecretRef{File: "/run/secrets/ladder-key"},
			Republish:     "replace",
			Path:          "/ingest/ladder",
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

// fillerLeaves is every leaf of a Filler under the name the hash test varies it
// by: its document name, under "appearance." for a FillerAppearance field. It is
// read off the structs, as inputLeaves is, so it cannot fall behind them (dev-773).
func fillerLeaves() []string {
	jsonName := func(f reflect.StructField) string {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		return name
	}
	var leaves []string
	for _, field := range reflect.VisibleFields(reflect.TypeFor[Filler]()) {
		if field.Type != reflect.TypeFor[FillerAppearance]() {
			leaves = append(leaves, jsonName(field))
			continue
		}
		for _, leaf := range reflect.VisibleFields(field.Type) {
			leaves = append(leaves, jsonName(field)+"."+jsonName(leaf))
		}
	}
	return leaves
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

	// A leaf added to Filler or FillerAppearance is one this test has to be taught
	// to vary, or this fails naming it, as the input map below is held.
	for _, leaf := range fillerLeaves() {
		if _, ok := variations[leaf]; !ok {
			t.Errorf("filler.%s has no variation here, so nothing proves Hash folds it in;\n"+
				"add one, and fold the leaf into Hash if it then fails", leaf)
		}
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

		// The contribution transports' leaves (dev-449). A reference is varied as a
		// reference: another name, the other kind under the same name, and none.
		"address.mode":                  func(i *Input) { i.Address.Mode = "listener" },
		"address.latency":               func(i *Input) { i.Address.Latency = Duration(400 * time.Millisecond) },
		"address.streamid":              func(i *Input) { i.Address.StreamID = "ladder/lo" },
		"address.passphraseRef":         func(i *Input) { i.Address.PassphraseRef = &SecretRef{Env: "OTHER"} },
		"address.passphraseRef kind":    func(i *Input) { i.Address.PassphraseRef = &SecretRef{File: testPassphraseEnv} },
		"address.passphraseRef removed": func(i *Input) { i.Address.PassphraseRef = nil },
		"address.app":                   func(i *Input) { i.Address.App = "ladder2" },
		"address.streamKeyRef":          func(i *Input) { i.Address.StreamKeyRef = &SecretRef{File: "/run/other"} },
		"address.streamKeyRef removed":  func(i *Input) { i.Address.StreamKeyRef = nil },
		"address.republish":             func(i *Input) { i.Address.Republish = "refuse" },
		"address.path":                  func(i *Input) { i.Address.Path = "/ingest/other" },

		// The hls-pull leaves (ING-15).
		"address.url":          func(i *Input) { i.Address.URL = "https://origin.example/master.m3u8" },
		"address.maxBandwidth": func(i *Input) { i.Address.MaxBandwidth = 3_000_000 },
		"address.allowHosts":   func(i *Input) { i.Address.AllowHosts = []string{"cdn.example"} },
		"tracks[0].rendition":  func(i *Input) { i.Tracks[0].Rendition = "1080" },

		// The declared reference video (dev-1664): setting it is a new
		// Configuration, so reconcile has to see it.
		"tracks[0].reference": func(i *Input) { i.Tracks[0].Reference = true },

		// The input's own leaf beside its address and tracks (dev-617): an active
		// turned standby is a different channel.
		"role": func(i *Input) { i.Role = InputActive },
	}

	// The list above is written by hand, so it is held against the structs it
	// lists (dev-617): every field of Input, of its Address and of its Track has a
	// variation under its document name, or this fails naming the one without.
	// A field added to any of them is a field this test has to be taught to
	// vary, and then the loop below proves Hash folds it in.
	for _, leaf := range inputLeaves() {
		if _, ok := variations[leaf]; !ok {
			t.Errorf("%s has no variation here, so nothing proves Hash folds it in;\n"+
				"add one, and fold the leaf into Hash if it then fails", leaf)
		}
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
			// And the restart half, which is the plan's other comparison: an
			// input leaf is captured when the branch is built, so an edit that
			// moved Hash and not RestartHash would be planned as an update and
			// never reach the running input (dev-449).
			if mutated.RestartHash() == baseline.RestartHash() {
				t.Errorf("changing %s did not move RestartHash;\n"+
					"reconcile would plan it as an update and the running input would keep the old value", leaf)
			}
		})
	}

	// The input's own name is a leaf too: renaming an input is a different channel.
	renamed := ChannelConfig{Inputs: map[string]Input{"lo": distinctInput()}}
	if renamed.Hash() == reference {
		t.Error("renaming an input did not change the hash")
	}
}

// TestTheConfigHashFoldsASecretsReferenceAndNotItsValue is OPS-5's side of
// dev-449. The hash is in /api/config and the ETag, so a hash over a resolved
// secret would hand every reader of either a digest of the key. The reference
// is what an operator edits; a value rotated behind it is picked up by the
// per-generation resolve, not by a restart.
func TestTheConfigHashFoldsASecretsReferenceAndNotItsValue(t *testing.T) {
	channel := ChannelConfig{Inputs: map[string]Input{"hi": distinctInput()}}

	t.Setenv(testPassphraseEnv, "the-first-secret")
	first := channel.Hash()
	t.Setenv(testPassphraseEnv, "a-rotated-secret")
	if rotated := channel.Hash(); rotated != first {
		t.Errorf("rotating the secret behind an unchanged reference moved the hash from %s to %s; "+
			"the hash is folding in the value, which /api/config and the ETag would then carry", first, rotated)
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

// TestTemplatesDoNotNestTemplates keeps the one-layer rule honest: a template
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

// TestPeriodPolicyIsAVocabularyTheEffectiveDocumentShows (dev-1063): periodPolicy
// is "configuration" unless written, "interval" when written, and any other
// value is refused by the schema. The effective document /api/config serves
// states the value in force either way, and the field is live.
func TestPeriodPolicyIsAVocabularyTheEffectiveDocumentShows(t *testing.T) {
	for _, tc := range []struct{ name, doc, want string }{
		{"unwritten", `channels: c: {}`, api.PeriodPerConfiguration},
		{"interval", `channels: c: periodPolicy: "interval"`, api.PeriodPerInterval},
		{"from a template", "templates: t: periodPolicy: \"interval\"\nchannels: c: template: \"t\"\n",
			api.PeriodPerInterval},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load(FromBytes("config.cue", []byte(tc.doc)))
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got := cfg.Channels["c"].PeriodPolicy; got != tc.want {
				t.Errorf("PeriodPolicy = %q, want %q", got, tc.want)
			}
			shown := `"periodPolicy":"` + tc.want + `"`
			if !strings.Contains(string(cfg.EffectiveJSON()), shown) {
				t.Errorf("the effective document does not show %s:\n%s", shown, cfg.EffectiveJSON())
			}
		})
	}

	_, err := Load(FromBytes("config.cue", []byte(`channels: c: periodPolicy: "programme"`)))
	if err == nil || !strings.Contains(err.Error(), "periodPolicy") {
		t.Errorf("periodPolicy \"programme\" loaded (err %v); the schema must refuse it by name", err)
	}

	if !slices.Contains(LiveFields(), "periodPolicy") {
		t.Errorf("LiveFields() = %v: periodPolicy applies from the next Interval with no restart", LiveFields())
	}
}

// distinctSchedule is a #Schedule with every leaf set, so a leaf the hash
// leaves out is one TestTheConfigHashCoversEveryScheduleLeaf can see.
func distinctSchedule() *Schedule {
	return &Schedule{XMLTV: XMLTVSchedule{
		File:    "/var/lib/open-origin/epg/svt1.xml",
		Channel: "svt1.svt.se",
		Refresh: Duration(5 * time.Minute),
	}}
}

// TestTheConfigHashCoversEveryScheduleLeaf is the leaf guard for schedule: a
// hash that folded the file and not the XMLTV channel id would let an operator
// point the channel at another feed's programmes with nothing reread.
func TestTheConfigHashCoversEveryScheduleLeaf(t *testing.T) {
	reference := ChannelConfig{Schedule: distinctSchedule()}.Hash()
	variations := map[string]func(*XMLTVSchedule){
		"file":    func(x *XMLTVSchedule) { x.File = "/var/lib/open-origin/epg/svt2.xml" },
		"channel": func(x *XMLTVSchedule) { x.Channel = "svt2.svt.se" },
		"refresh": func(x *XMLTVSchedule) { x.Refresh = Duration(time.Minute) },
	}
	if got, want := reflect.TypeFor[XMLTVSchedule]().NumField(), len(variations); got != want {
		t.Fatalf("XMLTVSchedule has %d fields and %d variations here: teach this test the new one", got, want)
	}
	for leaf, vary := range variations {
		schedule := distinctSchedule()
		vary(&schedule.XMLTV)
		if (ChannelConfig{Schedule: schedule}).Hash() == reference {
			t.Errorf("changing schedule.xmltv.%s did not change the hash", leaf)
		}
	}
}

// TestAScheduleEditIsAnUpdateAndNotARestart (dev-1423): adding a schedule, moving
// any of its leaves, and removing it each move Hash, so reconcile sees the
// edit and hands the channel the new configuration, and none moves
// RestartHash, so the channel is not restarted for it.
func TestAScheduleEditIsAnUpdateAndNotARestart(t *testing.T) {
	moved := distinctSchedule()
	moved.XMLTV.File = "/var/lib/open-origin/epg/svt2.xml"
	edits := []struct {
		name          string
		before, after *Schedule
	}{
		{"added", nil, distinctSchedule()},
		{"moved", distinctSchedule(), moved},
		{"removed", distinctSchedule(), nil},
	}
	for _, edit := range edits {
		before := ChannelConfig{SegmentDuration: Duration(2 * time.Second), Schedule: edit.before}
		after := before
		after.Schedule = edit.after
		if after.Hash() == before.Hash() {
			t.Errorf("a schedule %s did not move Hash, so reconcile would call it unchanged", edit.name)
		}
		if after.RestartHash() != before.RestartHash() {
			t.Errorf("a schedule %s moved RestartHash, so reconcile would restart the channel", edit.name)
		}
	}
	if !slices.Contains(LiveFields(), "schedule") {
		t.Errorf("LiveFields() = %v: a schedule edit applies with no restart", LiveFields())
	}
}

// A channel's schedule.xmltv loads with its three leaves, and each one is
// required: left out, the refusal names it. A relative file, a refresh that is
// not positive and a block naming no source are refused too (dev-1292).
func TestAScheduleLoadsAndEachOfItsLeavesIsRequired(t *testing.T) {
	leaves := []string{`file: "/var/lib/open-origin/epg/svt1.xml"`, `channel: "svt1.svt.se"`, `refresh: "5m"`}
	document := func(fields []string) string {
		return "channels: svt1: schedule: xmltv: {" + strings.Join(fields, ", ") + "}"
	}

	cfg, err := Load(FromBytes("config.cue", []byte(document(leaves)+"\n")))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got, want := cfg.Channels["svt1"].Schedule, distinctSchedule(); !reflect.DeepEqual(got, want) {
		t.Fatalf("schedule = %+v, want %+v", got, want)
	}

	for i, leaf := range []string{"file", "channel", "refresh"} {
		t.Run("without "+leaf, func(t *testing.T) {
			kept := slices.Delete(slices.Clone(leaves), i, i+1)
			refusals := fieldErrors(t, document(kept))
			if _, ok := refusals["channels.svt1.schedule.xmltv."+leaf]; !ok {
				t.Errorf("refusals = %v, want one naming channels.svt1.schedule.xmltv.%s", refusals, leaf)
			}
		})
	}

	for name, tc := range map[string]struct{ document, path string }{
		"a relative file": {document([]string{`file: "epg/svt1.xml"`, leaves[1], leaves[2]}), "channels.svt1.schedule.xmltv.file"},
		"a zero refresh":  {document([]string{leaves[0], leaves[1], `refresh: "0s"`}), "channels.svt1.schedule.xmltv.refresh"},
		"an empty block":  {"channels: svt1: schedule: {}", "channels.svt1.schedule.xmltv.file"},
	} {
		t.Run(name, func(t *testing.T) {
			refusals := fieldErrors(t, tc.document)
			if _, ok := refusals[tc.path]; !ok {
				t.Errorf("refusals = %v, want one naming %s", refusals, tc.path)
			}
		})
	}
}

// A channel that declares no schedule decodes none: the hourly default is
// internal/schedule's, not a value the loader writes.
func TestAChannelWithoutAScheduleDecodesNone(t *testing.T) {
	cfg, err := Load(FromBytes("config.cue", []byte("channels: news: {}\n")))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.Channels["news"].Schedule; got != nil {
		t.Errorf("schedule = %+v, want none", got)
	}
}
