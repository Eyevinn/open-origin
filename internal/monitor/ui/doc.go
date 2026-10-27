// Package ui owns the HTML encoding of the node's operator view: the embedded
// templates, the one embedded stylesheet, and the handful of formatting rules
// that turn a snapshot's instants and rates into something a person reads at
// three in the morning.
//
// It does not own the snapshot. internal/monitor builds one value, marshals it
// for /api/streams and hands Render a struct carrying that same value, so the
// page and the body are two encodings of one thing and a field that appears on
// one and not the other is a template that fails to execute rather than a
// surface that has quietly drifted (MON-3, AD-6).
//
// "Carrying" and not "is": the struct has the page's own fields beside the
// snapshot — the preview decoder's verdict, the event history, the template a
// channel names, the edit form — and every one of them is a second read that the
// body does not make and does not have to agree with. The rule the two surfaces
// really share is about the snapshot field and nothing else.
//
// It does not own time either, and this is the rule most easily broken here: no
// function in this package reads a clock. Every relative age is computed from
// the snapshot's own instant, handed in as the second argument to ago, so two
// fields of one page cannot disagree about when the page was read (NFR-5).
//
// It owns no route, no handler and no transaction. MON-3's config-editing half
// arrived in M3 (#144) and this package renders its form — the textarea, the
// hidden precondition and the delete's own form element — while every decision
// about what a save does belongs to internal/monitor and, under it, to MON-9's
// one transaction. The form's action attributes name routes registered there,
// and internal/monitor's route walk is what holds the line that they are the
// only two non-GET routes this page has.
//
// The edit view is also why the shell branches on more than <main>: the page
// reloads itself on a timer (Refresh), and a view that reloaded itself would
// lose everything typed into it every five seconds. page.html states the
// conditional and the two reading views keep the refresh they have always had.
//
// Governed by: MON-3, MON-5, MON-14, SEC-1, NFR-5; ADR-0011.
//
// Vocabulary (CONTEXT.md): "Configuration" here is always the media one and
// reaches this package only as a config hash; the operator-authored document is
// a ChannelConfig, and the one place this package renders one is the edit form's
// textarea, which carries the operator's own CUE and never the effective
// rendering. "Filler span" is what a
// filled segment count is counting — never "gap". "Programme" is the channel's
// planned schedule's now/next as /api/streams spells it, never its inputs' EIT.
package ui
