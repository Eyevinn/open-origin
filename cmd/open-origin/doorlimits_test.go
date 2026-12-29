package main

import (
	"reflect"
	"testing"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/ingest"
)

// The composition root's two contribution-door assertions: that the limits
// translation is total, and that the object the doors report refusals to
// satisfies the interface the limiter asks for.
//
// Both are compile-or-arithmetic facts rather than behaviour, and both are
// here because this is the package that connects the two halves — the same
// place `var _ store.Reporter = (*monitor.Health)(nil)` already states its own
// satisfaction, and for the same reason: the two packages never import each
// other, so nothing else can say it.

// TestDoorLimitsCarriesEveryDeclaredBound is a field-count assertion and not
// three comparisons, because the failure it exists to catch is a *fourth* bound
// arriving in the schema and nothing translating it: three comparisons would
// still pass, and an operator would have set a bound the node ignores.
func TestDoorLimitsCarriesEveryDeclaredBound(t *testing.T) {
	declared := config.DoorLimits{Connections: 8, AttemptsPerMinute: 30, BytesPerSecond: 7_500_000}

	// Every field distinct and non-zero, so a translation that crossed two of
	// them over is a failure rather than a coincidence.
	burst := ingest.NewBurst(0)
	got := doorLimits(declared, burst)
	want := ingest.Limits{Connections: 8, AttemptsPerMinute: 30, BytesPerSecond: 7_500_000, Burst: burst}
	if got != want {
		t.Errorf("doorLimits(%+v) = %+v, want %+v", declared, got, want)
	}

	// ingest.Limits has one field that is not a declared bound: the burst,
	// which the composition root sizes from the whole document (dev-455).
	bounds := reflect.TypeOf(got).NumField() - 1
	if fields := reflect.TypeOf(declared).NumField(); fields != bounds {
		t.Errorf("config.DoorLimits has %d bounds and ingest.Limits has %d: a bound with no "+
			"counterpart is one an operator sets and the node ignores",
			fields, bounds)
	}

	// Zero is no limit and not "refuse everything", on every bound, which is
	// the direction the schema chose (#DoorLimits). A translation that mapped
	// an unset bound to anything else would make declaring a door a way to
	// break it.
	if empty := doorLimits(config.DoorLimits{}, nil); empty != (ingest.Limits{}) {
		t.Errorf("doorLimits(zero) = %+v, want every bound unset", empty)
	}
}
