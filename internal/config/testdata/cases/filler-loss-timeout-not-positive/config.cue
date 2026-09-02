// A zero loss timeout declares every track lost on the tick it is first
// evaluated, so the channel goes to slate before its first segment and never
// comes back — the input is "late" by any positive amount. The default is twice
// the grid and is derived from it; writing a number here replaces the whole
// derivation, which is where a zero gets in.
channels: news: filler: lossTimeout: "0s"
