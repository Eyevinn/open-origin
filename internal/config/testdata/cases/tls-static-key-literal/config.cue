// OPS-5 on the TLS private key, which is the trap #TLS was written around: a
// literal in a keyRef position is the operator having pasted the key into the
// document, so the rejection must name the rule and must not echo the value —
// this message is logged and returned over HTTP. Type keyRef as anything but
// #SecretRef and redactSecretRef no longer knows the position, CUE's own report
// runs instead, and the value it quotes is the PEM below.
//
// The acme branch's report of why it did not match — that mode is not "acme" —
// is not in the expectation: the loader reports a #TLS block against the branch
// its mode selects (dev-300, selectBranches).
listeners: public: tls: {
	mode: "static"
	cert: "/etc/open-origin/tls/origin.pem"
	keyRef: """
		-----BEGIN PRIVATE KEY-----
		MIIBVQIBADANBgkqhkiG9w0BAQEFAASCAT8wggE7AgEAAkEA0ntBcFfLlHMwqEUt
		-----END PRIVATE KEY-----
		"""
}
