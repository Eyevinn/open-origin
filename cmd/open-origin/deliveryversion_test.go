package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Eyevinn/open-origin/internal/channel"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timing"
)

func TestDeliveryVersionNamesTheVersionAndTheCommitsDay(t *testing.T) {
	for name, c := range map[string]struct{ version, date, want string }{
		"a tagged build":          {"v0.3.0", "2027-01-01T09:30:00Z", "v0.3.0, date: 2027-01-01"},
		"a commit time in a zone": {"v0.3.0", "2027-01-01T00:30:00+01:00", "v0.3.0, date: 2026-12-31"},
		"a build with no VCS":     {"dev", "unknown", "dev"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := deliveryVersion(c.version, c.date); got != c.want {
				t.Errorf("deliveryVersion(%q, %q) = %q, want %q", c.version, c.date, got, c.want)
			}
		})
	}
}

// The origin is built by newOrigin, serve's own wiring, so that this fails when
// the root hands it another version than the one `open-origin version` prints.
func TestTheNodesDeliveryAnswersNameItsBuild(t *testing.T) {
	stampBuild(t)
	origin, err := newOrigin(store.NewMemory(store.Options{}), fillerSpanOn(t),
		timing.NewScriptedClock(spanEpoch), loadNode(t), channel.NewSlates(nil),
		nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("newOrigin: %v", err)
	}

	recorder := httptest.NewRecorder()
	origin.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/nothing-here", nil))

	if got, want := recorder.Header().Get("Open-Origin"), "v0.0.0-test, date: 2026-08-14"; got != want {
		t.Errorf("Open-Origin = %q, want %q", got, want)
	}
}
