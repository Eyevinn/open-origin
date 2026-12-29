package config

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const restartDoors = `listeners: {
	srt: {host: "127.0.0.1", port: 39601, passphraseRef: {env: "SRT_KEY"}}
	rtmp: {host: "127.0.0.1", port: 39602, streamKeyRef: {env: "RTMP_KEY"}}
	cmafIngest: {host: "127.0.0.1", port: 39603, limits: bytesPerSecond: 1000000}
}
`

func loadRestartDocument(t *testing.T, body string) *Config {
	t.Helper()
	cfg, err := Load(FromBytes("config.cue", []byte(body)))
	if err != nil {
		t.Fatalf("loading the fixture document: %v", err)
	}
	return cfg
}

// TestRestartRequiredNamesTheListenerFieldsOnlyARestartApplies is dev-494: the
// SRT door's passphrase and the CMAF-Ingest door's rate are read when the door
// binds, so changing them is named; drainTimeout and the RTMP door's fallback
// key are read again per generation, and a channel is not a listener, so
// changing those is not.
func TestRestartRequiredNamesTheListenerFieldsOnlyARestartApplies(t *testing.T) {
	bound := loadRestartDocument(t, restartDoors)
	next := loadRestartDocument(t, restartDoors+`
listeners: srt: passphraseRef: {env: "SRT_KEY_ROTATED"}
listeners: cmafIngest: limits: bytesPerSecond: 2000000
listeners: rtmp: streamKeyRef: {env: "RTMP_KEY_ROTATED"}
listeners: drainTimeout: "45s"
channels: news: {heartbeatInterval: "1h", window: "60s"}
`)

	want := []string{"listeners.srt.passphraseRef", "listeners.cmafIngest.limits.bytesPerSecond"}
	if got := RestartRequired(bound, next); !slices.Equal(got, want) {
		t.Errorf("RestartRequired = %q, want %q", got, want)
	}
	if got := RestartRequired(bound, bound); len(got) != 0 {
		t.Errorf("an unchanged document names %q", got)
	}
}

// TestRestartRequiredNamesADoorDeclaredOrRemovedWhole: a door that did not bind
// at startup does not bind on a reload either, and one that did stays bound.
func TestRestartRequiredNamesADoorDeclaredOrRemovedWhole(t *testing.T) {
	without := loadRestartDocument(t, "")
	with := loadRestartDocument(t, restartDoors)

	want := []string{"listeners.srt", "listeners.rtmp", "listeners.cmafIngest"}
	if got := RestartRequired(without, with); !slices.Equal(got, want) {
		t.Errorf("declaring the doors: RestartRequired = %q, want %q", got, want)
	}
	if got := RestartRequired(with, without); !slices.Equal(got, want) {
		t.Errorf("removing the doors: RestartRequired = %q, want %q", got, want)
	}
}

// TestRestartRequiredNamesTheLoggingAndNodeFieldsOnlyARestartApplies is dev-532:
// the logger's handler and time zone are chosen when serve builds it and the
// spill tier is opened once, so changing those is named; the level, admission,
// the restart policy and the inert postgres block are read again per
// generation, so changing those is not.
func TestRestartRequiredNamesTheLoggingAndNodeFieldsOnlyARestartApplies(t *testing.T) {
	bound := loadRestartDocument(t, "")
	next := loadRestartDocument(t, `
logging: {handler: "json", level: "debug", utc: false}
node: {
	role: "view", maxChannels: 3, maxUnits: 40
	restart: maxIn: 2
	segdir: "/var/lib/open-origin", segdirQuota: "1GiB"
	postgres: dsn: {env: "PG_DSN"}
}
`)

	want := []string{"logging.handler", "logging.utc", "node.segdir", "node.segdirQuota"}
	if got := RestartRequired(bound, next); !slices.Equal(got, want) {
		t.Errorf("RestartRequired = %q, want %q", got, want)
	}
}

// TestEveryReloadedFieldIsAField keeps the exceptions honest: a renamed field
// would otherwise leave its exception naming nothing, and the new name would be
// reported as startup-only while the node in fact re-reads it.
func TestEveryReloadedFieldIsAField(t *testing.T) {
	var paths []string
	var walk func(path string, typ reflect.Type)
	walk = func(path string, typ reflect.Type) {
		paths = append(paths, path)
		if typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
		if typ.Kind() != reflect.Struct || typ == reflect.TypeFor[SecretRef]() {
			return
		}
		for i := range typ.NumField() {
			field := typ.Field(i)
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if field.Anonymous && name == "" {
				walk(path, field.Type)
				continue
			}
			walk(path+"."+name, field.Type)
		}
	}
	// The sections RestartRequired walks: every exported one but the readLive ones.
	for i := range reflect.TypeFor[Config]().NumField() {
		field := reflect.TypeFor[Config]().Field(i)
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if field.IsExported() && readLive[name] == "" {
			walk(name, field.Type)
		}
	}

	for path := range reloadedFields {
		if !slices.Contains(paths, path) {
			t.Errorf("reloadedFields names %s, which is not a field RestartRequired walks", path)
		}
	}
}

// TestRestartRequiredDoesNotReportTheSectionsReadLive pins the three sections
// the node re-reads per generation or per request: a change under any is not a
// restart, so deleting one from readLive turns this red.
func TestRestartRequiredDoesNotReportTheSectionsReadLive(t *testing.T) {
	bound, next := &Config{}, &Config{}
	next.Readiness.FreshnessBound = Duration(7)
	next.Preview.MaxPixels = 7
	next.Prometheus = &PrometheusConfig{URL: "http://prometheus:9090"}
	if got := RestartRequired(bound, next); len(got) != 0 {
		t.Errorf("a readiness, preview or prometheus change is named %v; all three are read live", got)
	}
}

// TestRestartRequiredWalksEverySectionButTheLiveOnes is dev-773: the walk is over
// the sections of Config and not over three named ones, so a section added
// tomorrow is reported as taking effect on restart until somebody names it in
// readLive with its reader. Each walked section's first leaf is changed in turn
// and must be named; each readLive name must be a section, with a reader.
func TestRestartRequiredWalksEverySectionButTheLiveOnes(t *testing.T) {
	sections := map[string]bool{}
	for i := range reflect.TypeFor[Config]().NumField() {
		field := reflect.TypeFor[Config]().Field(i)
		if !field.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		sections[name] = true
		if readLive[name] != "" {
			continue
		}
		bound, next := &Config{}, &Config{}
		changed, err := flipFirstLeaf(name, reflect.ValueOf(next).Elem().Field(i))
		if err != nil {
			t.Errorf("section %s: %v; extend flipFirstLeaf, do not name the section in readLive", name, err)
			continue
		}
		if !changed {
			// Every leaf is in reloadedFields. Skipped, and not a reason to name the
			// section in readLive: a restart-only field added later must be reported.
			continue
		}
		if got := RestartRequired(bound, next); len(got) == 0 || !strings.HasPrefix(got[0], name) {
			t.Errorf("a change under section %s is named %v: RestartRequired does not walk it;\n"+
				"it is walked unless readLive names it with the reader that re-reads it", name, got)
		}
	}
	for name, reader := range readLive {
		if !sections[name] || reader == "" {
			t.Errorf("readLive names %q (reader %q), which is not a section of Config with a reader", name, reader)
		}
	}
}

// flipFirstLeaf changes the first leaf under v that reloadedFields does not
// name. It reports false when every leaf under v is named there, and an error
// for a kind it cannot change: extend this function for it, never name the
// section in readLive to get past it.
func flipFirstLeaf(path string, v reflect.Value) (bool, error) {
	if reloadedFields[path] {
		return false, nil
	}
	switch v.Kind() {
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		return flipFirstLeaf(path, v.Elem())
	case reflect.Struct:
		for i := range v.NumField() {
			if !v.Type().Field(i).IsExported() {
				continue
			}
			name, _, _ := strings.Cut(v.Type().Field(i).Tag.Get("json"), ",")
			if changed, err := flipFirstLeaf(path+"."+name, v.Field(i)); changed || err != nil {
				return changed, err
			}
		}
		return false, nil
	case reflect.String:
		v.SetString("changed")
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(7)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(7)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(7)
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Slice:
		v.Set(reflect.Append(v, reflect.Zero(v.Type().Elem())))
	case reflect.Map:
		v.Set(reflect.MakeMap(v.Type()))
		v.SetMapIndex(reflect.Zero(v.Type().Key()), reflect.Zero(v.Type().Elem()))
	default:
		return false, fmt.Errorf("%s is a %s, which flipFirstLeaf cannot change", path, v.Type())
	}
	return true, nil
}
