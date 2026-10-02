package config

import (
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

// TestRestartRequiredNamesTheListenerFieldsOnlyARestartApplies is #494: the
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

// TestRestartRequiredNamesTheLoggingAndNodeFieldsOnlyARestartApplies is #532:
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
	segdir: "/var/lib/fluxpackr", segdirQuota: "1GiB"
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
	walk("listeners", reflect.TypeFor[ListenersConfig]())
	walk("logging", reflect.TypeFor[LoggingConfig]())
	walk("node", reflect.TypeFor[NodeConfig]())

	for path := range reloadedFields {
		if !slices.Contains(paths, path) {
			t.Errorf("reloadedFields names %s, which is not a field RestartRequired walks", path)
		}
	}
}
