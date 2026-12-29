// A mistake inside a tls block is reported at the field that is wrong, in
// either mode (dev-300). #TLS is a disjunction discriminated on mode, and CUE's own
// report of a failed one adds the other branch's complaint that mode is not its
// own. The loader reports each block against the branch its mode selects.
//
// A static block with a domain in it is half an ACME configuration, which is
// what the discrimination exists to refuse; an ACME block's domains is a list.
listeners: {
	public: tls: {
		mode:    "static"
		cert:    "/etc/open-origin/tls/origin.pem"
		keyRef:  file: "/run/secrets/origin-key"
		domains: ["origin.example.com"]
	}
	control: tls: {
		mode:    "acme"
		domains: "control.example.com"
		email:   "ops@example.com"
		storage: "/var/lib/open-origin/acme"
	}
}
