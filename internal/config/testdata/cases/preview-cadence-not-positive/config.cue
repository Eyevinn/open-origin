// A zero cadence makes every request for /preview.jpg a decode, which is the
// abuse case rather than a fast refresh: the endpoint is on the control listener,
// but the decode it drives runs over attacker-controlled bitstream bytes, and its
// cost has to be a function of the channel count and not of the request rate
// (MON-4). CUE cannot compare duration strings, so the bound is asserted on the
// parsed value and the error names the field the operator wrote.
preview: cadence: "0s"
