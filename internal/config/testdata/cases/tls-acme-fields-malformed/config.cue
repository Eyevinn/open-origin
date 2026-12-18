// The acme branch's own field constraints, one listener each so that each is
// the only thing wrong with its block. An empty domains list is an order for
// nothing; an email with no @ is not a contact; challenge is HTTP-01 only; and
// a relative storage resolves against wherever the process was started.
listeners: {
	public: tls: {mode: "acme", domains: []}
	control: tls: {mode: "acme", email: "ops.example.com"}
	rtmp: {port: 1935, tls: {mode: "acme", challenge: "tls-alpn-01"}}
	cmafIngest: {port: 9000, tls: {mode: "acme", storage: "var/lib/open-origin/acme"}}
}
