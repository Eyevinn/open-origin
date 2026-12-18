// Package schedule owns a channel's planned schedule: reading it from the
// source the channel's ChannelConfig names, and answering which Programme is on
// now and which is next, and which entries it plans (Entries). A source is an XMLTV file, re-read when
// its modification time changes (polled every PollInterval) and kept at its last
// good read when a read fails or does not parse, which logs one WARN line per
// file stamp (decision, user, 2026-10-26); a channel that names none has a
// generated hourly schedule, one Programme per UTC hour titled "<channel> HH:00",
// holding the current hour and the next. It also owns the ProgrammeID
// derivation, "<channel>/<From as RFC 3339 UTC>".
//
// It does not own the clock or the timeline. Every question takes the instant it
// is asked at and answers from the last good read, touching no file; the file is
// read only by Schedule.Run, a poll loop on the clock its channel hands it, which
// internal/channel starts and stops with the channel, so a slow or hung read
// only ages the readout and never blocks the media path (#1402). A channel
// runs it through Followed, which keeps it to the source the live
// configuration names and swaps to a new one with no restart (#1423). One
// instance per channel is held in the node's Schedules table, so the producer
// and internal/monitor read one poll loop's last good read and agree on it
// (Observed). Appending the Programme on air to the timeline, once and fenced,
// is the producer's (internal/output's writer, with the read-back of the rows a
// channel's log already holds in internal/channel; cmd/open-origin builds the
// Schedules table), and serving now/next and the schedule's age is
// internal/monitor's. It reads no in-band programme data: the TS EIT readout is
// internal/demux's and is not a schedule source (DEMUX-12 as amended for epic
// #1291). Nor does it fetch: a feed in another form (SVT's GraphQL) is
// converted to XMLTV outside the node.
//
// Governed by: DEMUX-12, MON-5, ARC-5.
//
// Vocabulary (CONTEXT.md): "Programme" — the schedule entry, spelt so; never
// "show" or "asset", and never "program", which is MPEG's multiplex. The
// operator's declaration is a "ChannelConfig", never a "Configuration".
package schedule
