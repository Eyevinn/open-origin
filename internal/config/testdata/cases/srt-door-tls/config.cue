// SRT carries its own encryption — AES with a pre-shared key negotiated in the
// handshake, from passphraseRef — and terminates no TLS. A tls block on that door
// would therefore be a setting the node accepts and ignores, which is the failure
// #ControlListener's own comment refuses for auth on the public origin.
//
// The field reaches the loader rather than being removed from the door's shape so
// that this is the message an operator gets, rather than CUE's "field not allowed"
// from inside a failed disjunction.
listeners: srt: {
	port: 6000
	tls: {mode: "static", cert: "/tls/cert.pem", keyRef: {file: "/tls/key.pem"}}
}
