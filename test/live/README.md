# Live verification

The committed templates describe topology; the Go harness owns ports, processes,
scratch directories, evidence, and cleanup. Run them only through
`make live RUN=TestName`. The enforced startup order is feed evidence first,
then the origin. Readiness is established from ffmpeg progress, process output,
metrics, and HTTP responses rather than fixed sleeps.

`make live-diagnose` is not a green product gate. It preserves the raw evidence
for the known every-position-marked observation so a changed signature cannot be
mistaken for a pass. Reports default to `/tmp/open-origin-live`.

`rtp.cue.tmpl` pairs with `TestRTPFeedReordersAndAccountsForLoss`. It uses RTP PT=33 and requires
feeder-side loss/reorder evidence, ingest loss accounting, continued media production, a fetchable
position, and zero channel restarts; it is not a UDP smoke test with only the configuration spelling
changed.
