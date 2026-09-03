package testroutes

import (
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"
)

// Route is one registered method/pattern pair.
type Route struct {
	Method string

	// Pattern is chi's own spelling, parameters and all: "/api/streams/{id}".
	// Target turns it into something a request can be made against.
	Pattern string
}

// String renders the pair the way a test failure should name it.
func (r Route) String() string { return r.Method + " " + r.Pattern }

// parameter matches one chi path parameter, including a regexp-constrained one
// ("{id:[0-9]+}").
var parameter = regexp.MustCompile(`\{[^}]*\}`)

// Target is a request path for this route: the pattern with every parameter
// filled in. The filler is deliberately dull — a route that behaves differently
// for one parameter value than another is not something a route-coverage test
// can or should reason about, and a guard that let a request through because of
// what was in its path would be a worse bug than the one being tested for.
//
// A wildcard route ("/*") loses its star rather than gaining a segment, so the
// request lands on the route's own prefix.
func (r Route) Target() string {
	target := strings.ReplaceAll(r.Pattern, "/*", "/")
	target = parameter.ReplaceAllString(target, "x")
	if target == "" {
		return "/"
	}
	return target
}

// Of walks a built handler's route tree and returns every registered route, in
// a stable order.
//
// It takes an http.Handler rather than a chi.Routes because that is what a
// handler constructor returns: a caller should not have to widen its production
// signature to be walkable. A handler that is not a chi router is an error and
// not an empty list — "no routes" is indistinguishable from "nothing was
// checked", and a coverage test that silently checks nothing is worse than no
// coverage test.
func Of(handler http.Handler) ([]Route, error) {
	routes, ok := handler.(chi.Routes)
	if !ok {
		return nil, fmt.Errorf("testroutes: %T is not a chi router, so its routes cannot be walked", handler)
	}

	var found []Route
	err := chi.Walk(routes, func(method, pattern string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		found = append(found, Route{Method: method, Pattern: pattern})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("testroutes: walking the route tree: %w", err)
	}
	if len(found) == 0 {
		return nil, fmt.Errorf("testroutes: the route tree is empty; a walk over nothing proves nothing")
	}

	slices.SortFunc(found, func(a, b Route) int { return strings.Compare(a.String(), b.String()) })
	return found, nil
}
