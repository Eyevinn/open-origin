// mode, cert and keyRef are one decision written as three fields, and a
// certificate with no key is a listener that cannot complete a handshake. The
// rule is in checkListeners rather than in CUE because a required `keyRef` in
// the static branch fails concreteness validation as "incomplete value", which
// names the field and then explains nothing.
listeners: control: tls: {
	mode: "static"
	cert: "/etc/open-origin/tls/control.pem"
}
