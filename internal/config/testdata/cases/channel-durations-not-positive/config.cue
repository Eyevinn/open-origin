// A channel's window and chunkDuration at zero: a live window of nothing and a
// chunk of nothing. The template is bounded too, though no channel names it: it
// validated as a #ChannelTemplate, and accepting a zero in it now would move
// the failure to the day the first channel does.
templates: slow: heartbeatInterval: "0s"
channels: news: {
	window:        "0s"
	chunkDuration: "0s"
}
