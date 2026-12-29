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

// tree is what walking a route tree needs of a handler: the routes and the
// middlewares, and nothing that matches or serves a request.
//
// It is declared here rather than taken as chi.Routes, which is this pair plus
// Match and Find. Asserting to the whole interface made every walkable handler
// carry the matching half too, whether or not anything called it:
// monitor.ControlPlane forwarded Match and Find for this assertion alone, and
// its own comment said so. Asking for what is used moves that cost off the
// production types (dev-242).
type tree interface {
	Routes() []chi.Route
	Middlewares() chi.Middlewares
}

// walkable hands chi.Walk the interface it declares while this package asks for
// the two methods it reads. Verified against chi v5.3.1: walk calls r.Routes()
// and r.Middlewares() and nothing else on the value it is given, and it
// recurses into chi's own sub-routers rather than back through this one.
//
// The two it does not call panic rather than answering. A chi that began
// matching inside a walk would otherwise get "no route, no match" from every
// handler this package walks, and a coverage test built on a silent wrong
// answer is the failure mode this package exists to prevent.
type walkable struct{ tree }

func (walkable) Match(*chi.Context, string, string) bool {
	panic("testroutes: chi.Walk called Match, which a route walk does not need and this package does not implement")
}

func (walkable) Find(*chi.Context, string, string) string {
	panic("testroutes: chi.Walk called Find, which a route walk does not need and this package does not implement")
}

// Of walks a built handler's route tree and returns every registered route, in
// a stable order.
//
// It takes an http.Handler rather than a tree because that is what a handler
// constructor returns: a caller should not have to widen its production
// signature to be walkable. A handler with no route tree is an error and not an
// empty list — "no routes" is indistinguishable from "nothing was checked", and
// a coverage test that silently checks nothing is worse than no coverage test.
func Of(handler http.Handler) ([]Route, error) {
	routes, ok := handler.(tree)
	if !ok {
		return nil, fmt.Errorf("testroutes: %T is not a chi router, so its routes cannot be walked", handler)
	}

	var found []Route
	err := chi.Walk(walkable{routes}, func(method, pattern string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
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
