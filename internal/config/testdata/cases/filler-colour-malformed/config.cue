// The fill is a six-digit RGB hex triple and nothing else. It is validated even
// though this channel shows bars: a colour that is a typo is a typo whether or
// not the channel is currently showing it, and an operator who switches pattern
// during an incident would otherwise discover the typo at the worst moment.
//
// The check is the loader's rather than a CUE regexp because the field carries a
// default, and a constraint on a defaulted field reports the typo twice — once
// as a conflict with the value the operator was replacing.
channels: news: filler: appearance: color: "0xff0000"
