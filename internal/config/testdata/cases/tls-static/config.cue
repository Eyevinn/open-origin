// MON-8 (b) on the delivery origin: a certificate path and a key the document
// points at rather than carries. The effective rendering beside this file is
// what the case is for — keyRef comes back out as the reference the operator
// wrote, so an operator reading GET /api/config can see where the key comes
// from without the process ever having to redact one (OPS-5).
listeners: public: tls: {
	mode:   "static"
	cert:   "/etc/open-origin/tls/origin.pem"
	keyRef: file: "/run/secrets/open-origin-origin-key"
}
