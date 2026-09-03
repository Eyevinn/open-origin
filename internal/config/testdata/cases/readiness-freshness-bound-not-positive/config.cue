// Every policy reads the bound, so a zero is not "no bound" — it is a bound no
// track can ever be inside, and a node that can never report itself ready. CUE
// cannot compare duration strings, so it is asserted on the parsed value and the
// error names the field the operator wrote.
readiness: freshnessBound: "0s"
