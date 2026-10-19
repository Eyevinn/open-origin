// The three contribution doors, declared with a port each and nothing else: the
// four timeouts default inside #IngestDoor rather than in defaults.cue, because
// defaults.cue cannot default a field inside a block that may be absent.
//
// Every limiter bound defaults to zero, and zero means "no limit" rather than
// "refuse everything" — declaring a door must not be a way to break it. What
// keeps that honest is that the refusals are counted, so an operator can see what
// a bound would have refused before they set it.
//
// Each door carries its own host and port. Giving a contribution door the
// delivery port is not structurally impossible: the loader refuses it
// (checkListenerPorts, SEC-1).
listeners: {
	srt: {port: 6000, passphraseRef: {env: "SRT_PASSPHRASE"}}
	rtmp: {
		port: 1935
		limits: {connections: 8, attemptsPerMinute: 30, bytesPerSecond: 12000000}
	}
	cmafIngest: {
		host: "10.0.0.3"
		port: 9000
		auth: {mode: "bearer", credentialRef: {file: "/run/secrets/cmaf-token"}}
	}
}
