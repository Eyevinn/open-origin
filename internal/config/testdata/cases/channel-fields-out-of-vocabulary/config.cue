// Three channel fields a typo turns into another meaning. startPolicy is strict
// or degraded; switchBack is manual or preferred; frameRate is an integer or an
// exact ratio — "29.97" is neither, and the rate a grid counts in has to be
// exact.
channels: news: {
	startPolicy: "lenient"
	switchBack:  "automatic"
	frameRate:   "29.97"
}
