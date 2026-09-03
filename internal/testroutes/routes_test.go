package testroutes

import (
	"net/http"
	"slices"
	"testing"

	"github.com/go-chi/chi/v5"
)

// The walk is a test harness, so its own failure mode is silence: a walk that
// returned nothing, or that missed the nested routes, would let every coverage
// test built on it pass while checking nothing. That is what these assert.

func TestOfFindsEveryRouteIncludingNestedAndWildcardOnes(t *testing.T) {
	router := chi.NewRouter()
	router.Get("/healthz", nothing)
	router.Handle("/metrics", nothing)
	router.Route("/api", func(api chi.Router) {
		api.Get("/config", nothing)
		api.Post("/config/validate", nothing)
		api.Get("/streams/{id}", nothing)
	})
	router.Get("/ui/*", nothing)

	routes, err := Of(router)
	if err != nil {
		t.Fatalf("Of: %v", err)
	}

	patterns := make([]string, 0, len(routes))
	for _, route := range routes {
		patterns = append(patterns, route.Pattern)
	}
	for _, want := range []string{
		"/healthz", "/metrics", "/api/config", "/api/config/validate", "/api/streams/{id}", "/ui/*",
	} {
		if !slices.Contains(patterns, want) {
			t.Errorf("the walk missed %s; it found %v", want, patterns)
		}
	}
}

func TestTargetIsSomethingARequestCanBeMadeAgainst(t *testing.T) {
	targets := map[string]string{
		"/healthz":            "/healthz",
		"/api/streams/{id}":   "/api/streams/x",
		"/api/{a}/thing/{b}":  "/api/x/thing/x",
		"/segments/{n:[0-9]}": "/segments/x",
		"/ui/*":               "/ui/",
	}
	for pattern, want := range targets {
		if got := (Route{Pattern: pattern}).Target(); got != want {
			t.Errorf("Route{%q}.Target() = %q, want %q", pattern, got, want)
		}
	}
}

// TestOfRefusesToSaySomethingItCannotKnow: "no routes" and "nothing was
// walked" must not look alike to a caller, because a coverage test that
// silently checks nothing is worse than no coverage test at all.
func TestOfRefusesToSaySomethingItCannotKnow(t *testing.T) {
	if routes, err := Of(nothing); err == nil {
		t.Errorf("Of on a plain http.Handler returned %v, want an error", routes)
	}
	if routes, err := Of(chi.NewRouter()); err == nil {
		t.Errorf("Of on a router with no routes returned %v, want an error", routes)
	}
}

var nothing = http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
