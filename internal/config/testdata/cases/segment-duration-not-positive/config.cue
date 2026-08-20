// The grid's d divides into every piece of segment arithmetic there is, so a zero
// is a division by zero deep in internal/timing. CUE cannot compare duration
// strings, so the bound is asserted on the parsed value — and the error has to
// name the field the operator wrote, not the hidden assertion that caught it.
channels: news: segmentDuration: "0s"
