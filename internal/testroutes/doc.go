// Package testroutes owns one question asked of a chi router: which routes did
// it actually end up with? It walks a built handler's own route tree and
// returns the registered method/pattern pairs, so a test can assert a property
// over *every* route rather than over a list somebody remembered to extend.
//
// It exists because the list is the bug. A hand-written set of paths in a test
// says what its author knew when they wrote it; a route added next month is
// absent from it and the test stays green. The failure mode MON-10's auth guard
// has — a new control route registered outside the guarded group — is exactly
// that shape, and so is every "all of them do X" claim after it. Two tests that
// walk the tree differently would disagree about what "registered" means, which
// is the bug the walk exists to catch, so there is one walk and it lives here.
//
// It does not own what the property is. It reports routes; the caller decides
// what must be true of each one, which is why this package has no knowledge of
// authentication, of /healthz, or of any exemption.
//
// It also does not own how much of a router a handler has to be. What it asks
// for is the two methods a walk reads — Routes and Middlewares — declared here
// as its own interface rather than taken as chi.Routes, which is that pair plus
// the matching half. A handler is walkable by having a route tree, not by
// implementing everything a chi router implements, and the difference is two
// forwarding methods that monitor.ControlPlane no longer carries (dev-242).
//
// Governed by: MON-10, SEC-1.
//
// Vocabulary (CONTEXT.md): a "route" here is an HTTP method and the pattern it
// was registered under — a control-plane term with no relation to a media
// Configuration or Interval.
package testroutes
