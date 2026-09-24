// The other half of tls-static-without-key: a key with no certificate is a
// listener that cannot complete a handshake, found at bind after the node has
// been declared started — so it is refused here, in checkTLS.
listeners: public: tls: {
	mode: "static"
	keyRef: file: "/run/secrets/origin-key"
}
