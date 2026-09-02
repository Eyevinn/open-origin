// Zero hysteresis is legal and means no debounce: the fill ends on the first
// real unit. Negative is not the same request. time.ParseDuration accepts "-1s"
// happily, and a debounce that is already satisfied before the recovery happens
// is the flapping GEN-7 asks for hysteresis to prevent, reinstated by one line
// of configuration in the one shape no signal would show.
channels: news: filler: hysteresis: "-1s"
