package config

import (
	"slices"
	"testing"

	"cuelang.org/go/cue"
	"cuelang.org/go/cue/cuecontext"
)

// The schema lives in two forms — CUE and Go — and that is a real drift risk.
// This file is what makes MON-7's "the whole config surface is under CUE" an
// enforceable invariant instead of a stated intention: a Go field with no CUE
// counterpart, or a CUE field nothing decodes, fails the build here rather than
// showing up as a silently ignored setting in production.
//
// The fixture below must exercise every field in the schema, including the
// optional postgres block, the optional control-auth tokenRef and both #TLS
// branches — a field inside a block no fixture opens is a field this test
// cannot see.

const roundTripFixture = `
listeners: {
	public: {
		host:              "10.0.0.1"
		port:              9001
		readHeaderTimeout: "3s"
		readTimeout:       "9s"
		writeTimeout:      "2s"
		idleTimeout:       "45s"
		tls: {
			mode: "static"
			cert: "/etc/open-origin/tls/cert.pem"
			keyRef: file: "/run/secrets/open-origin-tls-key"
		}
	}
	control: {
		// Not 127.0.0.1: since dev-44 that is the built-in, and
		// TestTheFixtureSetsEveryFieldItself requires every fixture value to
		// differ from the default it is supposed to be moving. The bearer
		// credential below is what makes a non-loopback bind a legal document
		// (MON-10).
		host:              "10.0.0.2"
		port:              9002
		readHeaderTimeout: "4s"
		readTimeout:       "8s"
		writeTimeout:      "8s"
		idleTimeout:       "60s"
		auth: {
			mode: "bearer"
			tokenRef: env: "OPEN_ORIGIN_CONTROL_TOKEN"
		}
		tls: {
			mode:          "acme"
			domains:       ["control.example.com"]
			email:         "ops@example.com"
			challenge:     "http-01"
			storage:       "/var/lib/open-origin/acme"
			directory:     "https://acme.example.com/directory"
			challengePort: 5002
			trustedRoots:  "/etc/open-origin/tls/acme-roots.pem"
		}
	}
	drainTimeout: "17s"
}
logging: {
	handler: "json"
	level:   "debug"
	utc:     false
}
node: {
	role:        "packager"
	maxChannels: 12
	maxUnits:    240
	restart: {
		base:      "2s"
		factor:    3.5
		cap:       "90s"
		stableFor: "7m"
		maxIn:     9
		window:    "20m"
	}
	segdir:      "/var/lib/open-origin/segments"
	segdirQuota: "50GiB"
	postgres: {
		dsn: file: "/run/secrets/open-origin-dsn"
		leaseTTL: "11s"
	}
	timingInvariants: true
}
readiness: {
	policy:         "strict"
	freshnessBound: "12s"
}
preview: {
	cadence:   "7s"
	deadline:  "3s"
	maxPixels: 2097152
}
prometheus: url: "http://prometheus.example.com:9090"
templates: {
	fast: heartbeatInterval: "2s"
}
channels: {
	"ch-a": {
		template:          "fast"
		heartbeatInterval: "3s"
		inputs: {
			hi: {
				address: {
					transport:    "rtp"
					host:         "239.0.0.7"
					port:         5001
					interface:    "en0"
					allowSources: ["10.0.0.1"]
				}
				tracks: [{
					name:      "v1080"
					kind:      "video"
					bandwidth: 5000000
					pid:       256
					codec:     "avc"
				}]
			}
		}
		segmentDuration: "4s"
		chunkDuration:   "1s"
		window:          "5m"
		hlsWindow:       "1m"
		startPolicy:     "degraded"
		periodPolicy:    "interval"
		anchorSource:    "arrival-time"
		filler: {
			lossTimeout: "9s"
			hysteresis:  "7s"
			maxDuration: "15m"
			appearance: {
				pattern: "color"
				color:   "#1a2b3c"
				overlay: false
			}
			gopPolicy: "splice"
		}
		schedule: xmltv: {
			file:    "/var/lib/open-origin/epg/ch-a.xml"
			channel: "ch-a.example.com"
			refresh: "5m"
		}
	}
}
`

func TestCUEAndGoDescribeTheSameFields(t *testing.T) {
	ctx, validated, decoded := decodeFixture(t)

	reencoded := ctx.Encode(decoded)
	if err := reencoded.Err(); err != nil {
		t.Fatalf("re-encoding the decoded snapshot: %v", err)
	}

	fromCUE := leafPaths(t, validated)
	fromGo := leafPaths(t, reencoded)

	for _, path := range fromCUE {
		if !slices.Contains(fromGo, path) {
			t.Errorf("%s is in the CUE schema but decodes into nothing:\n"+
				"add the field to the Go structs in config.go, or remove it from schema/", path)
		}
	}
	for _, path := range fromGo {
		if !slices.Contains(fromCUE, path) {
			t.Errorf("%s is a Go field with no CUE counterpart:\n"+
				"add the field to schema/, or remove it from config.go — no configuration exists outside the schema (MON-7)", path)
		}
	}
}

// TestTheReEncodedSnapshotStillValidates is the other half of the invariant: the
// paths can match while a value's *form* has drifted — a duration that decodes
// from "17s" but re-encodes as a nanosecond count would pass the path check and
// fail here.
func TestTheReEncodedSnapshotStillValidates(t *testing.T) {
	ctx, _, decoded := decodeFixture(t)

	schema, err := loadSchema(ctx)
	if err != nil {
		t.Fatalf("loading the schema: %v", err)
	}

	reencoded := ctx.Encode(decoded)
	if err := reencoded.Err(); err != nil {
		t.Fatalf("re-encoding the decoded snapshot: %v", err)
	}
	if err := schema.Unify(reencoded).Validate(cue.Concrete(true)); err != nil {
		t.Errorf("the decoded snapshot no longer unifies with the schema it came from:\n%v", err)
	}
}

// decodeFixture runs the loader's own pipeline over the fixture and returns the
// context, the validated CUE value, and the Go snapshot decoded from it.
func decodeFixture(t *testing.T) (*cue.Context, cue.Value, Config) {
	t.Helper()

	ctx := cuecontext.New()
	schema, err := loadSchema(ctx)
	if err != nil {
		t.Fatalf("loading the schema: %v", err)
	}
	layers, err := readLayers([]Source{FromBytes("roundtrip.cue", []byte(roundTripFixture))})
	if err != nil {
		t.Fatalf("reading layers: %v", err)
	}

	validated := schema.Unify(ctx.BuildFile(mergeLayers(layers)))
	if err := validated.Validate(cue.Concrete(true)); err != nil {
		t.Fatalf("the round-trip fixture does not validate:\n%v", err)
	}

	var decoded Config
	if err := validated.Decode(&decoded); err != nil {
		t.Fatalf("decoding the fixture: %v", err)
	}
	return ctx, validated, decoded
}

// leafPaths lists every concrete leaf of a value, dotted. Structs recurse;
// anything else is a leaf.
func leafPaths(t *testing.T, v cue.Value) []string {
	t.Helper()

	var out []string
	var walk func(prefix string, v cue.Value)
	walk = func(prefix string, v cue.Value) {
		if v.Kind() != cue.StructKind {
			out = append(out, prefix)
			return
		}
		fields, err := v.Fields()
		if err != nil {
			t.Fatalf("walking %s: %v", prefix, err)
		}
		for fields.Next() {
			name := fields.Selector().Unquoted()
			if name == "" {
				name = fields.Selector().String()
			}
			path := name
			if prefix != "" {
				path = prefix + "." + name
			}
			walk(path, fields.Value())
		}
	}
	walk("", v)

	slices.Sort(out)
	if len(out) == 0 {
		t.Fatal("no leaf paths: the walk found nothing to compare")
	}
	return out
}

// TestTheFixtureSetsEveryFieldItself keeps the fixture honest. Every value in it
// differs from the built-in default, so a field the fixture forgot to set shows
// up as a default-valued leaf rather than passing silently in both directions.
func TestTheFixtureSetsEveryFieldItself(t *testing.T) {
	ctx := cuecontext.New()

	builtin, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	defaultPaths := leafPaths(t, ctx.CompileBytes(builtin.Effective()))

	_, validated, _ := decodeFixture(t)
	for _, path := range defaultPaths {
		fixtureValue := validated.LookupPath(cue.ParsePath(path))
		builtinValue := ctx.CompileBytes(builtin.Effective()).LookupPath(cue.ParsePath(path))
		if fixtureValue.Equals(builtinValue) {
			t.Errorf("the round-trip fixture leaves %s at its built-in value; "+
				"set it to something else so the round trip actually moves it", path)
		}
	}
}
