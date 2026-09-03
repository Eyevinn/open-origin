// Package ui owns the HTML encoding of the node's read-only operator view: the
// embedded templates, the one embedded stylesheet, and the handful of formatting
// rules that turn a snapshot's instants and rates into something a person reads
// at three in the morning.
//
// It does not own the snapshot. internal/monitor builds one value, marshals it
// for /api/streams and hands the same value to Render, so the page and the body
// are two encodings of one thing and a field that appears on one and not the
// other is a template that fails to execute rather than a surface that has
// quietly drifted (MON-3, AD-6).
//
// It does not own time either, and this is the rule most easily broken here: no
// function in this package reads a clock. Every relative age is computed from
// the snapshot's own instant, handed in as the second argument to ago, so two
// fields of one page cannot disagree about when the page was read (NFR-5).
//
// It owns no route, no handler and no mutation. MON-3's config-editing half was
// deferred to MON-9 in M3, where ADR-0011's transactional CUE-validated path
// lives; there is no form here, no method but GET on the routes that reach it,
// and internal/monitor's own route walk is what holds that line rather than a
// review habit.
//
// Governed by: MON-3, MON-5, MON-14, SEC-1, NFR-5; ADR-0011.
//
// Vocabulary (CONTEXT.md): "Configuration" here is always the media one and
// reaches this package only as a config hash; the operator-authored document is
// a ChannelConfig and this package never renders one. "Filler span" is what a
// filled segment count is counting — never "gap". "Programme" is the EIT
// present/following readout as /api/streams spells it.
package ui
