package api

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/token"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testgolden"
)

// codecEpoch is every fixture's instant. It is deliberately not midnight and not
// UTC-aligned-by-accident: a marshaler that dropped the time zone or truncated
// to seconds would still pass against a rounder value.
var codecEpoch = time.Date(2026, time.August, 14, 11, 22, 33, 456789000, time.UTC)

// sampleEvents is one fully populated value per sealed variant, keyed by its Go
// type name. Every field is set to a distinguishable value, because a field the
// codec silently drops is invisible in a round trip against a zero value.
//
// The AST check below requires this table to name every sealed type, so a new
// event cannot be added without a fixture — which is the same discipline the
// codec table itself is under.
var sampleEvents = map[string]TimelineEvent{
	"ConfigurationOpened": ConfigurationOpened{
		ConfigID: 7,
		Grid: GridConfig{
			SegmentDuration:   480000,
			Timescale:         240000,
			FrameRate:         Rational{Num: 30000, Den: 1001},
			AvailabilityStart: codecEpoch.Add(-72 * time.Hour),
		},
		Tracks: []TrackID{"v0", "a0"},
		Inits: []InitRef{{
			Track:     "v0",
			Version:   2,
			ParamSets: ParamSets{Codec: CodecAVC, Records: [][]byte{{0x67, 0x64}, {0x68, 0xeb}}},
			Bandwidth: 3_500_000,
		}},
		Classification: ClassificationPolicy{JudgeFrames: 1, DriftTolerance: 150 * time.Millisecond, Debounce: 3},
		Opened:         codecEpoch,
	},
	"IntervalOpened": IntervalOpened{
		ConfigID:   7,
		IntervalID: 12,
		Anchor:     TimingAnchor{PTS: 8_100_900, At: codecEpoch.Add(time.Second)},
		Opened:     codecEpoch.Add(time.Second),
	},
	"IntervalClosed": IntervalClosed{
		ConfigID:   7,
		IntervalID: 12,
		Reason:     IntervalAnchorBroken,
		Closed:     codecEpoch.Add(2 * time.Second),
	},
	"IntervalDriftMeasured": IntervalDriftMeasured{
		ConfigID:   7,
		IntervalID: 12,
		Drift:      -415_800,
		Measured:   codecEpoch.Add(3 * time.Second),
	},
	"FillerOpened": FillerOpened{
		ConfigID: 7,
		From:     codecEpoch.Add(2 * time.Second),
		Tracks:   []TrackID{"a0", "v0"},
	},
	"FillerClosed": FillerClosed{
		ConfigID: 7,
		Tracks:   []TrackID{"a0"},
		To:       codecEpoch.Add(9 * time.Second),
	},
	"ProgrammeEntry": ProgrammeEntry{
		ProgrammeID: "prog-8814",
		From:        codecEpoch.Add(time.Hour),
		To:          codecEpoch.Add(2 * time.Hour),
		Title:       "Kvällsnytt",
	},
	"StateChange": StateChange{
		ChannelID: "ch-a",
		State:     "running",
		Reason:    "restart 2 after a stage panicked",
		Changed:   codecEpoch.Add(30 * time.Second),
	},
	"SegmentsMissing": SegmentsMissing{
		ConfigID: 7,
		Track:    "v0",
		From:     480000,
		To:       960000,
		Detected: codecEpoch.Add(40 * time.Second),
	},
	"SegmentConcealed": SegmentConcealed{
		ConfigID:  7,
		Track:     "v0",
		Position:  914,
		Policy:    ConcealSplice,
		Shortfall: 1_366_666_666 * time.Nanosecond,
		Concealed: codecEpoch.Add(50 * time.Second),
	},
	"PDTOffsetChanged": PDTOffsetChanged{
		ConfigID: 7,
		Track:    "a1",
		Position: 916,
		Step:     -6400 * time.Millisecond,
		Changed:  codecEpoch.Add(55 * time.Second),
	},
	"PDTMissing": PDTMissing{
		ConfigID: 7,
		Track:    "v1",
		Detected: codecEpoch.Add(60 * time.Second),
	},
	"SpliceCue": SpliceCue{
		Splice:    codecEpoch.Add(70 * time.Second),
		Section:   []byte{0xFC, 0x30, 0x11, 0x00},
		Announced: codecEpoch.Add(65 * time.Second),
	},
}

func TestEveryTimelineEventRoundTrips(t *testing.T) {
	for _, name := range sortedSampleNames() {
		t.Run(name, func(t *testing.T) {
			original := sampleEvents[name]

			eventType, payload, err := MarshalEvent(original)
			if err != nil {
				t.Fatalf("MarshalEvent: %v", err)
			}
			if eventType != original.Type() {
				t.Errorf("marshaled type = %q, want %q", eventType, original.Type())
			}

			decoded, err := UnmarshalEvent(eventType, payload)
			if err != nil {
				t.Fatalf("UnmarshalEvent: %v", err)
			}
			if !reflect.DeepEqual(decoded, original) {
				t.Errorf("the round trip did not preserve the event\n got: %#v\nwant: %#v", decoded, original)
			}
			if !decoded.At().Equal(original.At()) {
				t.Errorf("At = %v, want %v", decoded.At(), original.At())
			}
		})
	}
}

// TestTheWireFormatIsStable pins the payloads themselves. A round trip proves
// the codec agrees with itself; this proves it still agrees with the rows an
// earlier build wrote, which is the property an external adapter depends on.
func TestTheWireFormatIsStable(t *testing.T) {
	var wire bytes.Buffer
	for _, name := range sortedSampleNames() {
		eventType, payload, err := MarshalEvent(sampleEvents[name])
		if err != nil {
			t.Fatalf("MarshalEvent(%s): %v", name, err)
		}
		_, _ = fmt.Fprintf(&wire, "%s\t%s\t%s\n", KindOf(eventType), eventType, payload)
	}
	testgolden.Assert(t, "events", wire.Bytes())
}

// TestInstantsAreNormalizedToUTC: two nodes writing the same occurrence must
// produce the same bytes (HA-4), so the location a process happens to run in
// must not reach the wire.
//
// It runs over every fixture and not over one variant, and that is the whole
// improvement. The normalizers are hand-written per variant on purpose (see
// spec's comment above), which is exactly the kind of code a new variant
// forgets — and until this walked the table, dropping the .UTC() from any
// variant but IntervalOpened changed nothing any test in this package could
// see, nested instants included.
//
// Every instant in the fixture is moved two hours east and the payload must come
// back byte-identical to the one the UTC fixture produces. The offset check is
// there for the failure message; the byte comparison is the property.
func TestInstantsAreNormalizedToUTC(t *testing.T) {
	stockholm := time.FixedZone("CEST", 2*60*60)
	for _, name := range sortedSampleNames() {
		t.Run(name, func(t *testing.T) {
			utc := sampleEvents[name]
			local, ok := inZone(reflect.ValueOf(utc), stockholm).Interface().(TimelineEvent)
			if !ok {
				t.Fatalf("the localized %s is no longer a timeline event", name)
			}

			_, payload, err := MarshalEvent(local)
			if err != nil {
				t.Fatalf("MarshalEvent: %v", err)
			}
			if strings.Contains(string(payload), "+02:00") {
				t.Errorf("the payload carries a local offset: %s", payload)
			}
			_, want, err := MarshalEvent(utc)
			if err != nil {
				t.Fatalf("MarshalEvent(the UTC fixture): %v", err)
			}
			if !bytes.Equal(payload, want) {
				t.Errorf("a writer in another zone produced different bytes\n got: %s\nwant: %s",
					payload, want)
			}
		})
	}
}

// inZone returns v with every instant in it, at any depth, read in loc.
//
// It is reflective because the property is: an instant a variant forgot to
// normalize is by definition one no hand-written helper here would have thought
// to move either. Structs and slices are walked so that ConfigurationOpened's
// grid and IntervalOpened's anchor are reached, and so that a variant that later
// carries a slice of them is reached without this being rewritten.
func inZone(v reflect.Value, loc *time.Location) reflect.Value {
	out := reflect.New(v.Type()).Elem()
	out.Set(v)

	switch {
	case v.Type() == reflect.TypeOf(time.Time{}):
		instant, ok := v.Interface().(time.Time)
		if ok {
			out.Set(reflect.ValueOf(instant.In(loc)))
		}
	case v.Kind() == reflect.Struct:
		for i := range v.NumField() {
			if out.Field(i).CanSet() {
				out.Field(i).Set(inZone(v.Field(i), loc))
			}
		}
	case v.Kind() == reflect.Slice && !v.IsNil():
		for i := range v.Len() {
			out.Index(i).Set(inZone(v.Index(i), loc))
		}
	}
	return out
}

// TestTheCodecCoversEverySealedVariant is the exhaustiveness gate. It walks this
// package's AST for the types implementing the sealed marker method, so adding
// an event without a codec entry — or without a fixture above — fails here
// rather than at the first backend that meets the new row.
func TestTheCodecCoversEverySealedVariant(t *testing.T) {
	sealed := sealedEventTypes(t)
	if len(sealed) == 0 {
		t.Fatal("found no timeline event variants; the AST walk is broken, not the codec")
	}

	for _, name := range sealed {
		sample, hasSample := sampleEvents[name]
		if !hasSample {
			t.Errorf("%s implements TimelineEvent but has no fixture in sampleEvents;\n"+
				"  add one so the round-trip test actually covers it", name)
			continue
		}
		if _, registered := eventTable[sample.Type()]; !registered {
			t.Errorf("%s reports event type %q, which is not in the codec table;\n"+
				"  every sealed variant needs an entry, or MarshalEvent fails on it at runtime",
				name, sample.Type())
		}
	}

	for name := range sampleEvents {
		if !slices.Contains(sealed, name) {
			t.Errorf("sampleEvents names %s, which is not a timeline event variant", name)
		}
	}

	if got, want := len(EventTypes()), len(eventTable); got != want {
		t.Errorf("EventTypes lists %d types, the codec table has %d; the two must agree", got, want)
	}
	for _, eventType := range EventTypes() {
		if _, registered := eventTable[eventType]; !registered {
			t.Errorf("EventTypes lists %q, which the codec table does not know", eventType)
		}
		if KindOf(eventType) == "" {
			t.Errorf("%q has no event kind", eventType)
		}
	}
}

func TestAnUnknownEventTypeIsAnError(t *testing.T) {
	if _, err := UnmarshalEvent("interval.reopened", []byte(`{}`)); err == nil {
		t.Error("UnmarshalEvent accepted a type outside the sealed taxonomy")
	}
	if got := KindOf("interval.reopened"); got != "" {
		t.Errorf("KindOf an unknown type = %q, want the empty kind", got)
	}
	if _, _, err := MarshalEvent(nil); err == nil {
		t.Error("MarshalEvent accepted a nil event")
	}
}

// TestAFillerRowWrittenBeforeItNamedTracksStillDecodes is the other half of
// Tracks being an additive field (dev-566): a filler.opened row an earlier build
// wrote, byte for byte as TestTheWireFormatIsStable pinned it then, decodes with
// no tracks, which a reader takes as every track of the Configuration.
func TestAFillerRowWrittenBeforeItNamedTracksStillDecodes(t *testing.T) {
	decoded, err := UnmarshalEvent(EventFillerOpened,
		[]byte(`{"configID":7,"from":"2026-08-14T11:22:35.456789Z"}`))
	if err != nil {
		t.Fatalf("UnmarshalEvent: %v", err)
	}
	want := FillerOpened{ConfigID: 7, From: codecEpoch.Add(2 * time.Second)}
	if !reflect.DeepEqual(decoded, want) {
		t.Errorf("a pre-Tracks row decoded as %#v, want %#v", decoded, want)
	}
}

// TestAFillerCloseWrittenBeforeItNamedTracksStillDecodes is the other half of
// FillerClosed's Tracks being an additive field (dev-664): a filler.closed row an
// earlier build wrote, byte for byte as TestTheWireFormatIsStable pinned it
// then, decodes with no tracks, which a reader takes as the whole span closing.
func TestAFillerCloseWrittenBeforeItNamedTracksStillDecodes(t *testing.T) {
	decoded, err := UnmarshalEvent(EventFillerClosed,
		[]byte(`{"configID":7,"to":"2026-08-14T11:22:42.456789Z"}`))
	if err != nil {
		t.Fatalf("UnmarshalEvent: %v", err)
	}
	want := FillerClosed{ConfigID: 7, To: codecEpoch.Add(9 * time.Second)}
	if !reflect.DeepEqual(decoded, want) {
		t.Errorf("a pre-Tracks row decoded as %#v, want %#v", decoded, want)
	}
}

func TestMalformedPayloadsAreReported(t *testing.T) {
	if _, err := UnmarshalEvent(EventIntervalOpened, []byte(`{"configID":`)); err == nil {
		t.Error("UnmarshalEvent accepted a truncated payload")
	}
}

// sealedEventTypes reports the names of the types in this package that implement
// the unexported marker method, which is the definition of the sealed set.
func sealedEventTypes(t *testing.T) []string {
	t.Helper()

	fset := token.NewFileSet()
	files, err := parsePackage(fset, ".")
	if err != nil {
		t.Fatalf("parsing pkg/api: %v", err)
	}

	var names []string
	for _, file := range files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name.Name != "isTimelineEvent" || fn.Recv == nil || len(fn.Recv.List) != 1 {
				continue
			}
			if ident, isIdent := fn.Recv.List[0].Type.(*ast.Ident); isIdent {
				names = append(names, ident.Name)
			}
		}
	}
	sort.Strings(names)
	return names
}

func sortedSampleNames() []string {
	names := make([]string, 0, len(sampleEvents))
	for name := range sampleEvents {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// TestAConfigurationsReferenceVideoIsOnTheWireOnlyWhenDeclared is dev-1664 for the
// codec: a row stating a reference carries it and decodes with it, and a row
// that states none writes the bytes it wrote before the field existed, so every
// row on disk and every golden stay as they were.
func TestAConfigurationsReferenceVideoIsOnTheWireOnlyWhenDeclared(t *testing.T) {
	for _, reference := range []TrackID{"v540", ""} {
		row := ConfigurationOpened{ConfigID: 2, Tracks: []TrackID{"v1080", "v540"}, Opened: codecEpoch,
			ReferenceVideo: reference}
		eventType, payload, err := MarshalEvent(row)
		if err != nil {
			t.Fatalf("MarshalEvent: %v", err)
		}
		if got, want := bytes.Contains(payload, []byte(`"referenceVideo"`)), reference != ""; got != want {
			t.Errorf("reference %q: the payload names referenceVideo %t, want %t: %s", reference, got, want, payload)
		}
		decoded, err := UnmarshalEvent(eventType, payload)
		if err != nil {
			t.Fatalf("UnmarshalEvent: %v", err)
		}
		if got := decoded.(ConfigurationOpened).ReferenceVideo; got != reference {
			t.Errorf("the row decoded reference %q, want %q", got, reference)
		}
	}
}
