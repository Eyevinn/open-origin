// language is an RFC 5646 tag and the check is deliberately syntactic: this build
// carries no IANA registry, so "zz" is accepted and only what is provably not a
// tag is refused. "en_US" is the common mistake — the POSIX locale spelling,
// which uses an underscore where a language tag uses a hyphen — and "english" is
// the other one, a language name rather than its subtag. Both reach a client as
// a LANGUAGE a player silently ignores, so they are worth refusing here.
channels: news: inputs: main: {
	address: {transport: "udp", host: "127.0.0.1", port: 5000}
	tracks: [
		{name: "v720", kind: "video", bandwidth: 4_000_000},
		{name: "a-main", kind: "audio", bandwidth: 128_000, language: "en_US"},
		{name: "a-alt", kind: "audio", bandwidth: 128_000, language: "english", pid: 258},
	]
}
