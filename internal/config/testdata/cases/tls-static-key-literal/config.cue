// OPS-5 on the TLS private key, which is the trap #TLS was written around: a
// literal in a keyRef position is the operator having pasted the key into the
// document, so the rejection must name the rule and must not echo the value —
// this message is logged and returned over HTTP. Narrow keyRef to the {file}
// branch and isSecretRef stops recognising the failure, the generic "invalid
// value %s (must be one of: ...)" branch runs instead, and the value it
// interpolates is the PEM below.
//
// The acme branch's report of why it did not match — that mode is not "acme" —
// is not in the expectation: the loader reports a #TLS block against the branch
// its mode selects (#300, selectBranches).
listeners: public: tls: {
	mode: "static"
	cert: "/etc/fluxpackr/tls/origin.pem"
	keyRef: """
		-----BEGIN PRIVATE KEY-----
		MIIBVQIBADANBgkqhkiG9w0BAQEFAASCAT8wggE7AgEAAkEA0ntBcFfLlHMwqEUt
		-----END PRIVATE KEY-----
		"""
}
